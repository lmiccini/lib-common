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

// Package ensure provides a Server-Side Apply (SSA) based alternative to
// controllerutil.CreateOrPatch that solves the API server-side defaulting
// problems at their root.
//
// controllerutil.CreateOrPatch decides whether to write by diffing the stored
// object against the object produced by the mutate function in memory. When
// the desired state omits fields the API server defaults (container
// TerminationMessagePath, Service targetPort, sessionAffinity, ...), that
// comparison reports a change on every reconcile: spurious
// OperationResultUpdated results, log noise, and a write round-trip per
// reconcile. Hand-written merge helpers (preserve the live value, normalize
// to the default) scale poorly: every defaulted field needs bespoke code
// per kind, and removed overrides are indistinguishable from omitted ones.
//
// With Server-Side Apply the API server performs the merge. The caller sends
// only the fields it wants to own; the server keeps every field it does not
// send that another field manager (or the defaulting logic) owns, and prunes
// fields this manager previously applied but no longer sends. A no-op apply
// does not write: resourceVersion is unchanged and the helper reports
// OperationResultNone. Server defaults survive without any client-side
// normalization, and removing a field from the desired state actually
// removes it (pruning), which no Update-based approach can express.
//
// # Contract differences vs controllerutil.CreateOrPatch
//
//   - The mutate function must produce the DESIRED object, not a merge with
//     the live state. It always runs against a fresh object carrying only
//     name and namespace, exactly like the create path of
//     controllerutil.CreateOrPatch. Reading the live object to decide what
//     to send defeats the ownership model: any live field copied into the
//     desired object would be claimed and then owned (and pruned when later
//     omitted).
//   - Fields the mutate function omits are either preserved (owned by
//     another manager or defaulted by the server) or pruned (previously
//     applied by this manager). Labels and annotations follow the same
//     per-key ownership rule.
//   - The status subresource is not patched; a status set by the mutate
//     function is ignored for kinds with a status subresource.
//   - The object is applied with the given field manager and, by default,
//     force ownership: on the first reconcile after migrating an object
//     from Update-based reconciliation, fields owned by the previous
//     "Update" manager are taken over. This is a one-time managedFields
//     change that bumps resourceVersion even when the spec is unchanged.
//   - The result is detected by comparing the pre-apply live state with
//     the post-apply merged state, ignoring status and the bookkeeping
//     fields the API server maintains (resourceVersion, managedFields,
//     TypeMeta). Both sides are server-computed, so there is no
//     client/server defaulting mismatch: a no-op apply reports
//     OperationResultNone, an ownership-only apply (migrating an
//     Update-reconciled object) also reports None, and a concurrent
//     writer's change can at worst cause a one-off spurious Updated.
//     This also works against the fake client (controller-runtime >=
//     v0.23), which implements apply merges but bumps resourceVersion
//     on every apply and does not track managedFields.
package ensure

import (
	"context"
	"errors"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// Options configures CreateOrApply.
type Options struct {
	// FieldManager is the SSA field manager name that owns the applied
	// fields. Each operator (or lib-common helper) must use a distinct,
	// stable name, e.g. "openstackservice-operator".
	FieldManager string
	// ForceOwnership takes over fields owned by other managers when the
	// applied object sets them. This is what allows migrating objects
	// previously reconciled with Update-based helpers. Defaults to true.
	ForceOwnership *bool
}

// CreateOrApply creates the object that obj points to via Server-Side Apply,
// or applies the desired state if it already exists.
//
// obj must be a non-nil pointer to a client.Object with Name and Namespace
// set; f is called with obj carrying only that identity and must set the
// complete desired state. See the package comment for the full contract.
func CreateOrApply(
	ctx context.Context,
	c client.Client,
	obj client.Object,
	f controllerutil.MutateFn,
	opts Options,
) (controllerutil.OperationResult, error) {
	key := client.ObjectKeyFromObject(obj)

	if opts.FieldManager == "" {
		return controllerutil.OperationResultNone, errors.New("ensure: FieldManager must be set")
	}

	// Probe for existence only: the pre-apply live state doubles as the
	// no-op detector. obj itself is left fresh for the mutate function.
	live := obj.DeepCopyObject().(client.Object)
	err := c.Get(ctx, key, live)
	notFound := apierrors.IsNotFound(err)
	if err != nil && !notFound {
		return controllerutil.OperationResultNone, err
	}
	before, err := toComparable(live)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}

	if f != nil {
		if err := mutate(f, key, obj); err != nil {
			return controllerutil.OperationResultNone, err
		}
	}

	// The apply payload must not carry bookkeeping fields. A caller
	// reusing an object populated by a previous apply response (or a
	// Get) would otherwise send managedFields and a stale
	// resourceVersion, which the API server rejects.
	obj.SetManagedFields(nil)
	obj.SetResourceVersion("")

	// Server-Side Apply payloads carry the object's GVK.
	gvk, err := apiutil.GVKForObject(obj, c.Scheme())
	if err != nil {
		return controllerutil.OperationResultNone, err
	}
	obj.GetObjectKind().SetGroupVersionKind(gvk)

	patchOpts := []client.PatchOption{client.FieldOwner(opts.FieldManager)}
	if opts.ForceOwnership == nil || *opts.ForceOwnership {
		patchOpts = append(patchOpts, client.ForceOwnership)
	}
	if err := c.Patch(ctx, obj, client.Apply, patchOpts...); err != nil {
		return controllerutil.OperationResultNone, err
	}
	// obj now holds the post-merge object returned by the API server,
	// including every field other managers or defaulting own.

	if notFound {
		return controllerutil.OperationResultCreated, nil
	}
	after, err := toComparable(obj)
	if err != nil {
		return controllerutil.OperationResultNone, err
	}
	if reflect.DeepEqual(before, after) {
		return controllerutil.OperationResultNone, nil
	}
	return controllerutil.OperationResultUpdated, nil
}

// toComparable converts obj into a canonical representation for state
// comparison: unstructured data without status and without the metadata
// fields the API server maintains (resourceVersion, managedFields), plus
// TypeMeta, which is present on apply responses but not on Get results for
// typed clients. The conversion runs on a deep copy so the input object is
// never mutated.
func toComparable(obj client.Object) (map[string]interface{}, error) {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj.DeepCopyObject())
	if err != nil {
		return nil, err
	}
	unstructured.RemoveNestedField(u, "status")
	unstructured.RemoveNestedField(u, "apiVersion")
	unstructured.RemoveNestedField(u, "kind")
	unstructured.RemoveNestedField(u, "metadata", "resourceVersion")
	unstructured.RemoveNestedField(u, "metadata", "managedFields")
	return u, nil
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
