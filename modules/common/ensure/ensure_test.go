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
	"testing"

	. "github.com/onsi/gomega" // nolint:revive

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestCreateOrApplyRequiresFieldManager(t *testing.T) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	obj := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
	}

	_, err := CreateOrApply(context.Background(), c, obj, func() error { return nil }, Options{})
	g.Expect(err).To(MatchError("ensure: FieldManager must be set"))
}

func TestCreateOrApplyRejectsMutatedKey(t *testing.T) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	obj := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
	}

	_, err := CreateOrApply(context.Background(), c, obj, func() error {
		obj.Name = "different"
		return nil
	}, Options{FieldManager: "test"})
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("MutateFn cannot mutate"))
}

// TestCreateOrApplyFakeClient documents that Server-Side Apply works
// against the fake client since controller-runtime v0.23: the fake
// tracker implements apply semantics including field-manager ownership.
// Operator unit tests can therefore exercise the SSA path directly.
func TestCreateOrApplyFakeClient(t *testing.T) {
	g := NewWithT(t)
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	ctx := context.Background()

	obj := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
	}
	desired := func() error {
		obj.Data = map[string]string{"key": "value"}
		return nil
	}

	op, err := CreateOrApply(ctx, c, obj, desired, Options{FieldManager: "test-manager"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultCreated))
	g.Expect(obj.Data).To(HaveKeyWithValue("key", "value"))

	// Re-applying the identical desired state reports no change, even
	// though the fake tracker bumps resourceVersion on every apply: the
	// result is detected by comparing the pre- and post-apply states.
	// NOTE: the fake client does not track managedFields, so ownership
	// and conflict behavior must be covered by envtest tests.
	op, err = CreateOrApply(ctx, c, obj, desired, Options{FieldManager: "test-manager"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultNone))

	// A changed desired state is applied and reported as updated.
	op, err = CreateOrApply(ctx, c, obj, func() error {
		obj.Data = map[string]string{"key": "changed"}
		return nil
	}, Options{FieldManager: "test-manager"})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(op).To(Equal(controllerutil.OperationResultUpdated))

	stored := &corev1.ConfigMap{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: "cm", Namespace: "default"}, stored)).To(Succeed())
	g.Expect(stored.Data).To(HaveKeyWithValue("key", "changed"))
}
