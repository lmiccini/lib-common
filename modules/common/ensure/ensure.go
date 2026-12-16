/*
Copyright 2026 Red Hat

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package ensure provides a variant of controllerutil.CreateOrPatch that
// suppresses spurious updates caused by API server-side defaulting.
//
// controllerutil.CreateOrPatch decides whether to write by comparing the
// stored object with the object produced by the mutate function in memory.
// When the mutate function replaces the object spec with a desired spec that
// omits fields the API server defaults on write (e.g. container
// TerminationMessagePath, Service targetPort, probe PeriodSeconds), that
// comparison reports a change on every reconcile even though applying the
// patch would be a no-op. The result is a misleading OperationResultUpdated
// and "operation: updated" log noise on every reconcile, plus a wasted PATCH
// round-trip that is processed (and runs admission) on the API server. On a
// modern API server the identical-result patch is a storage no-op, but any
// code reacting to the "updated" result still fires spuriously.
//
// ensure.CreateOrPatch keeps the same contract as
// controllerutil.CreateOrPatch but, when the in-memory comparison reports a
// change for an object that already exists, it asks the API server what the
// result of the patch would be via a dry-run patch. If the dry-run result
// matches the stored object (ignoring the bookkeeping fields the API server
// maintains), the change was not real: no write is issued and
// OperationResultNone is returned.
//
// The extra API round-trip only happens when the naive comparison fires,
// and it never persists anything, so reconciles that produce no diff cost
// nothing extra.
//
// NOTE: unlike controllerutil.CreateOrPatch, this function does not patch
// the status subresource separately; mutate functions are expected not to
// modify the status of the reconciled object.
package ensure

import (
	"context"
	"errors"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// CreateOrPatch creates or patches the object that obj points to, using the
// mutate function f to set the desired state.
//
// obj must be a non-nil pointer to a client.Object with Name and Namespace
// set. When the object exists, it is first fetched into obj so that f can
// base its decisions on the current state, then f is called, and the object
// is patched only if it changed. When the object does not exist, f is called
// on the (mostly empty) obj and the object is created.
//
// When the in-memory comparison reports a change for an existing object, the
// change is confirmed against the API server with a dry-run patch. If the
// dry-run result equals the stored state after server-side defaulting, no
// write is issued and OperationResultNone is returned. Errors from the
// dry-run confirmation are not fatal: the real patch is still attempted, so
// genuine validation errors surface through it.
func CreateOrPatch(
	ctx context.Context,
	c client.Client,
	obj client.Object,
	f controllerutil.MutateFn,
) (controllerutil.OperationResult, error) {
	key := client.ObjectKeyFromObject(obj)

	if err := c.Get(ctx, key, obj); err != nil {
		if !apierrors.IsNotFound(err) {
			return controllerutil.OperationResultNone, err
		}

		// Object doesn't exist: create it, exactly like
		// controllerutil.CreateOrPatch does.
		if f != nil {
			if err := mutate(f, key, obj); err != nil {
				return controllerutil.OperationResultNone, err
			}
		}
		if err := c.Create(ctx, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}
		return controllerutil.OperationResultCreated, nil
	}

	// Keep a copy of the live (server-defaulted) object: it is the base
	// for the patches below and the reference state for the dry-run
	// comparison.
	live := obj.DeepCopyObject().(client.Object)

	before, err := toComparable(live)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}

	if f != nil {
		if err := mutate(f, key, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}
	}

	after, err := toComparable(obj)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}

	if reflect.DeepEqual(before, after) {
		return controllerutil.OperationResultNone, nil
	}

	// The naive comparison reports a change. Ask the API server what the
	// object would look like after the patch: if that is identical to the
	// stored state, the change was an artifact of client/server defaulting
	// mismatch and no write is needed.
	confirm := obj.DeepCopyObject().(client.Object)
	if err := c.Patch(ctx, confirm, client.MergeFrom(live), client.DryRunAll); err == nil {
		confirmed, err := toComparable(confirm)
		if err == nil && reflect.DeepEqual(before, confirmed) {
			// No write happened: report the stored state back through
			// obj, as controllerutil.CreateOrPatch does when nothing
			// changed.
			restore(live, obj)
			return controllerutil.OperationResultNone, nil
		}
	}
	// A dry-run error, a comparison error, or a real change: fall through
	// and issue the real patch, which surfaces genuine errors.

	if err := c.Patch(ctx, obj, client.MergeFrom(live)); err != nil {
		return controllerutil.OperationResultNone, err
	}
	return controllerutil.OperationResultUpdated, nil
}

// errMutatedKey is returned when a mutate function changes the name or
// namespace of the object being reconciled.
var errMutatedKey = errors.New("MutateFn cannot mutate object name and/or object namespace")

// mutate runs the mutate function and asserts it did not change the object
// name or namespace, mirroring controllerutil's wrapper.
func mutate(f controllerutil.MutateFn, key client.ObjectKey, obj client.Object) error {
	if err := f(); err != nil {
		return err
	}
	if newKey := client.ObjectKeyFromObject(obj); key != newKey {
		return errMutatedKey
	}
	return nil
}

// toComparable converts obj into a canonical representation for equality
// checks: unstructured data without status and without the metadata fields
// the API server maintains (resourceVersion, managedFields, generation) and
// without the TypeMeta, which typed clients do not populate on Get but which
// is present in API server responses. Removing those allows a dry-run patch
// response to be compared with the stored object it was computed against.
func toComparable(obj runtime.Object) (map[string]interface{}, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	unstructured.RemoveNestedField(u, "status")
	unstructured.RemoveNestedField(u, "apiVersion")
	unstructured.RemoveNestedField(u, "kind")
	unstructured.RemoveNestedField(u, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(u, "metadata", "managedFields")
	unstructured.RemoveNestedField(u, "metadata", "generation")
	return u, nil
}

// restore copies src back into dst on a best-effort basis, so that callers
// holding dst see the state that is actually stored after a suppressed
// (spurious) update.
func restore(src, dst client.Object) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(src)
	if err != nil {
		return
	}
	//nolint:errcheck
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(u, dst)
}
