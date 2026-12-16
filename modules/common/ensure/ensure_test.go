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

package ensure

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	. "github.com/onsi/gomega" // nolint:revive

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// errTestDryRunUnsupported simulates a server that rejects dry-run requests.
var errTestDryRunUnsupported = errors.New("dry-run not supported")

// errTestMutate simulates a mutate function failure.
var errTestMutate = errors.New("mutate failed")

// patchCounter counts the dry-run and real patch calls issued through the
// test client.
type patchCounter struct {
	dryRunPatches int
	realPatches   int
}

// dryRunCapableClient returns a fake client whose Patch honors DryRunAll,
// which the plain controller-runtime fake client does not: a dry-run patch
// is applied to a copy of the stored object and returned through obj
// without persisting anything. It also emulates the API server defaulting
// of Service spec.ports[].targetPort (an unset or zero value is defaulted
// from the service port), which a real API server applies on every write.
func fakeClient(s *runtime.Scheme, initial client.Object) *fake.ClientBuilder {
	builder := fake.NewClientBuilder().WithScheme(s)
	if initial != nil {
		builder = builder.WithObjects(initial)
	}
	return builder
}

func dryRunCapableClient(g *WithT, scheme *runtime.Scheme, initial client.Object, counter *patchCounter) client.Client {
	builder := fakeClient(scheme, initial)
	return builder.
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				dryRun := false
				for _, o := range opts {
					if o == client.DryRunAll {
						dryRun = true
					}
				}
				if !dryRun {
					counter.realPatches++
					return c.Patch(ctx, obj, patch, opts...)
				}
				counter.dryRunPatches++

				// Emulate the API server: fetch the stored object, apply
				// the merge patch to a copy, re-default fields, and
				// return the result through obj without persisting.
				gvk, err := apiutil.GVKForObject(obj, scheme)
				g.Expect(err).NotTo(HaveOccurred())
				stored := &unstructured.Unstructured{}
				stored.SetGroupVersionKind(gvk)
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), stored)).To(Succeed())

				data, err := patch.Data(obj)
				g.Expect(err).NotTo(HaveOccurred())
				patchMap := map[string]interface{}{}
				g.Expect(json.Unmarshal(data, &patchMap)).To(Succeed())

				result := stored.DeepCopy().Object
				applyMergePatch(result, patchMap)
				emulateServicePortDefaulting(result)

				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(result, obj)).To(Succeed())
				return nil
			},
		}).
		Build()
}

// applyMergePatch applies a JSON merge patch onto dst in place.
func applyMergePatch(dst, patch map[string]interface{}) {
	for k, v := range patch {
		if v == nil {
			delete(dst, k)
			continue
		}
		if vMap, ok := v.(map[string]interface{}); ok {
			if dstMap, ok := dst[k].(map[string]interface{}); ok {
				applyMergePatch(dstMap, vMap)
				continue
			}
		}
		dst[k] = v
	}
}

// emulateServicePortDefaulting mirrors SetDefaults_ServicePort: a targetPort
// that is unset or zero is defaulted from port.
func emulateServicePortDefaulting(u map[string]interface{}) {
	ports, found, err := unstructured.NestedSlice(u, "spec", "ports")
	if err != nil || !found {
		return
	}
	for i, p := range ports {
		pm, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		tp, found, _ := unstructured.NestedFieldNoCopy(pm, "targetPort")
		if !found || tp == int64(0) || tp == float64(0) {
			switch port := pm["port"].(type) {
			case float64:
				pm["targetPort"] = int64(port)
			case int64:
				pm["targetPort"] = port
			}
		}
		ports[i] = pm
	}
	//nolint:errcheck
	_ = unstructured.SetNestedSlice(u, ports, "spec", "ports")
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func storedService(g *WithT, c client.Client, key types.NamespacedName) *corev1.Service {
	svc := &corev1.Service{}
	g.Expect(c.Get(context.Background(), key, svc)).To(Succeed())
	return svc
}

// desiredSpec omits targetPort, the field the (emulated) API server defaults.
// This is the classic source of spurious updates with
// controllerutil.CreateOrPatch.
func desiredSpec(selectorApp string) corev1.ServiceSpec {
	return corev1.ServiceSpec{
		Selector: map[string]string{"app": selectorApp},
		Ports: []corev1.ServicePort{{
			Name:     "database",
			Port:     3306,
			Protocol: corev1.ProtocolTCP,
		}},
	}
}

func TestCreateWhenNotFound(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	c := dryRunCapableClient(g, scheme, nil, &patchCounter{})

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		svc.Spec = desiredSpec("test")
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultCreated))

	stored := storedService(g, c, types.NamespacedName{Name: "test", Namespace: "default"})
	g.Expect(stored.Spec.Selector).To(Equal(map[string]string{"app": "test"}))
}

func TestNoChangeReturnsNoneWithoutPatch(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	counter := &patchCounter{}
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	existing.Spec.Ports[0].TargetPort = intstr3306()
	c := dryRunCapableClient(g, scheme, existing, counter)

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		svc.Spec = desiredSpec("test")
		svc.Spec.Ports[0].TargetPort = intstr3306()
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	// The mutated object matches the stored one: no patch at all, not even
	// a dry-run confirmation.
	g.Expect(op).To(Equal(controllerutil.OperationResultNone))
	g.Expect(counter.dryRunPatches).To(Equal(0))
	g.Expect(counter.realPatches).To(Equal(0))
}

func TestSpuriousChangeIsSuppressed(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	counter := &patchCounter{}
	// The stored service carries the server-defaulted targetPort.
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	existing.Spec.Ports[0].TargetPort = intstr3306()
	c := dryRunCapableClient(g, scheme, existing, counter)

	rvBefore := storedService(g, c, types.NamespacedName{Name: "test", Namespace: "default"}).ResourceVersion

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		// The desired spec omits targetPort, so the naive comparison
		// reports a change even though the patch is a no-op after
		// server-side defaulting.
		svc.Spec = desiredSpec("test")
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultNone))
	// One dry-run confirmation was issued, no real write.
	g.Expect(counter.dryRunPatches).To(Equal(1))
	g.Expect(counter.realPatches).To(Equal(0))

	after := storedService(g, c, types.NamespacedName{Name: "test", Namespace: "default"})
	g.Expect(after.ResourceVersion).To(Equal(rvBefore))
	// obj reports the stored state, including defaulted fields.
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(3306))
}

func TestRealChangeIsPatched(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	counter := &patchCounter{}
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	existing.Spec.Ports[0].TargetPort = intstr3306()
	c := dryRunCapableClient(g, scheme, existing, counter)

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		svc.Spec = desiredSpec("prod")
		svc.Spec.Ports[0].TargetPort = intstr3306()
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultUpdated))
	g.Expect(counter.dryRunPatches).To(Equal(1))
	g.Expect(counter.realPatches).To(Equal(1))

	stored := storedService(g, c, types.NamespacedName{Name: "test", Namespace: "default"})
	g.Expect(stored.Spec.Selector).To(Equal(map[string]string{"app": "prod"}))
}

func TestDryRunErrorFallsBackToRealPatch(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	counter := &patchCounter{}
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				for _, o := range opts {
					if o == client.DryRunAll {
						counter.dryRunPatches++
						// Simulate a server that rejects dry-run
						// requests; the real patch must still be
						// attempted.
						return errTestDryRunUnsupported
					}
				}
				counter.realPatches++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		svc.Spec = desiredSpec("prod")
		return nil
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultUpdated))
	g.Expect(counter.dryRunPatches).To(Equal(1))
	g.Expect(counter.realPatches).To(Equal(1))
}

func TestMutateErrorIsPropagated(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	counter := &patchCounter{}
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	c := dryRunCapableClient(g, scheme, existing, counter)

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		return errTestMutate
	})
	g.Expect(err).To(MatchError(errTestMutate))
	g.Expect(op).To(Equal(controllerutil.OperationResultNone))
	g.Expect(counter.realPatches).To(Equal(0))
}

func TestMutateKeyChangeIsRejected(t *testing.T) {
	g := NewWithT(t)
	scheme := testScheme(t)
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
		Spec:       desiredSpec("test"),
	}
	c := dryRunCapableClient(g, scheme, existing, &patchCounter{})

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"}}
	op, err := CreateOrPatch(context.Background(), c, svc, func() error {
		svc.Name = "renamed"
		return nil
	})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("name and/or object namespace"))
	g.Expect(op).To(Equal(controllerutil.OperationResultNone))
}

func intstr3306() intstr.IntOrString {
	return intstr.FromInt32(3306)
}
