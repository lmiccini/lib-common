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

package functional

import (
	"context"

	. "github.com/onsi/ginkgo/v2" // nolint:revive
	. "github.com/onsi/gomega"    // nolint:revive

	"github.com/google/uuid"
	"github.com/openstack-k8s-operators/lib-common/modules/common/ensure"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// desiredService returns the desired Service state for the SSA tests: an
// under-specified spec (no targetPort, no protocol, no sessionAffinity, no
// clusterIP) exactly like an operator's desired object would look.
func desiredService(namespace string, annotations map[string]string, port int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ssa-svc",
			Namespace:   namespace,
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Ports: []corev1.ServicePort{
				{
					Name: "ssa-svc",
					Port: port,
				},
			},
			Selector: map[string]string{"internal": "true"},
		},
	}
}

var _ = Describe("ensure package (Server-Side Apply)", func() {
	var namespace string

	BeforeEach(func() {
		namespace = uuid.New().String()
		th.CreateNamespace(namespace)
		DeferCleanup(th.DeleteNamespace, namespace)
	})

	applyDesired := func(desired *corev1.Service) (controllerutil.OperationResult, *corev1.Service) {
		obj := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      desired.Name,
				Namespace: desired.Namespace,
			},
		}
		op, err := ensure.CreateOrApply(th.Ctx, cClient, obj, func() error {
			obj.Annotations = desired.Annotations
			obj.Spec = desired.Spec
			return nil
		}, ensure.Options{FieldManager: "lib-common-ensure-test"})
		Expect(err).NotTo(HaveOccurred())
		return op, obj
	}

	It("creates the object and lets the API server default it", func() {
		op, obj := applyDesired(desiredService(namespace, map[string]string{"anno": "a"}, 80))

		Expect(op).To(Equal(controllerutil.OperationResultCreated))
		Expect(obj.Spec.ClusterIP).NotTo(BeEmpty())
		Expect(obj.Spec.SessionAffinity).To(Equal(corev1.ServiceAffinityNone))
		Expect(obj.Spec.IPFamilyPolicy).To(Equal(ptr.To(corev1.IPFamilyPolicySingleStack)))
		Expect(obj.Spec.Ports[0].TargetPort.IntValue()).To(Equal(80))
		Expect(obj.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
	})

	It("reports no change when the desired state is reapplied", func() {
		_, created := applyDesired(desiredService(namespace, map[string]string{"anno": "a"}, 80))
		rvBefore := created.ResourceVersion
		clusterIP := created.Spec.ClusterIP

		op, obj := applyDesired(desiredService(namespace, map[string]string{"anno": "a"}, 80))

		// A no-op apply does not write: same resourceVersion and no
		// spurious Updated, even though the desired spec omits every
		// server-defaulted field.
		Expect(op).To(Equal(controllerutil.OperationResultNone))
		Expect(obj.ResourceVersion).To(Equal(rvBefore))
		// Server defaults survive repeated under-specified applies.
		Expect(obj.Spec.ClusterIP).To(Equal(clusterIP))
		Expect(obj.Spec.SessionAffinity).To(Equal(corev1.ServiceAffinityNone))
		Expect(obj.Spec.Ports[0].TargetPort.IntValue()).To(Equal(80))
		Expect(obj.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
	})

	It("applies explicit changes and follows a port change", func() {
		applyDesired(desiredService(namespace, nil, 80))

		op, obj := applyDesired(desiredService(namespace, nil, 8080))

		Expect(op).To(Equal(controllerutil.OperationResultUpdated))
		Expect(obj.Spec.Ports).To(HaveLen(1))
		Expect(obj.Spec.Ports[0].Port).To(Equal(int32(8080)))
		// targetPort follows the new port, matching create behavior
		Expect(obj.Spec.Ports[0].TargetPort.IntValue()).To(Equal(8080))
		Expect(obj.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
	})

	It("prunes fields removed from the desired state", func() {
		// The desired state owns an annotation key and an explicit
		// publishNotReadyAddresses value.
		withExtra := desiredService(namespace, map[string]string{"anno": "a", "temp": "x"}, 80)
		withExtra.Spec.PublishNotReadyAddresses = true
		applyDesired(withExtra)

		withoutExtra := desiredService(namespace, map[string]string{"anno": "a"}, 80)
		op, obj := applyDesired(withoutExtra)

		// Fields this manager previously applied but no longer sends
		// are removed. This is the removal semantic Update-based
		// CreateOrPatch cannot express.
		Expect(op).To(Equal(controllerutil.OperationResultUpdated))
		Expect(obj.Annotations).NotTo(HaveKey("temp"))
		Expect(obj.Annotations).To(HaveKeyWithValue("anno", "a"))
		Expect(obj.Spec.PublishNotReadyAddresses).To(BeFalse())
	})

	It("preserves fields owned by other managers", func() {
		applyDesired(desiredService(namespace, nil, 80))

		// Another writer (a human with kubectl, another controller)
		// sets fields our desired state does not mention.
		other := &corev1.Service{}
		Expect(cClient.Get(th.Ctx, types.NamespacedName{Namespace: namespace, Name: "ssa-svc"}, other)).To(Succeed())
		other.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
		other.Labels = map[string]string{"other-manager": "set"}
		Expect(cClient.Update(th.Ctx, other)).To(Succeed())

		op, obj := applyDesired(desiredService(namespace, nil, 80))

		// Our apply is a no-op for those fields: they are preserved
		// and the apply reports no change.
		Expect(op).To(Equal(controllerutil.OperationResultNone))
		Expect(obj.Spec.SessionAffinity).To(Equal(corev1.ServiceAffinityClientIP))
		Expect(obj.Labels).To(HaveKeyWithValue("other-manager", "set"))
	})

	It("takes over objects created by Update-based reconciliation", func() {
		// Simulate a pre-SSA object: created with client.Create, whose
		// fields are owned by the Update-style manager.
		pre := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "ssa-svc", Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeClusterIP,
				Selector: map[string]string{"internal": "false"},
				Ports: []corev1.ServicePort{
					{Name: "ssa-svc", Port: 80, Protocol: corev1.ProtocolTCP},
				},
			},
		}
		Expect(cClient.Create(th.Ctx, pre)).To(Succeed())

		// The first apply takes ownership (ForceOwnership) and
		// converges the object without conflicts.
		op, obj := applyDesired(desiredService(namespace, nil, 80))

		Expect(op).To(Equal(controllerutil.OperationResultUpdated))
		Expect(obj.Spec.Selector).To(Equal(map[string]string{"internal": "true"}))
		// A second apply is a clean no-op: ownership migration is
		// one-time.
		op, obj = applyDesired(desiredService(namespace, nil, 80))
		Expect(op).To(Equal(controllerutil.OperationResultNone))
		Expect(obj.Spec.Selector).To(Equal(map[string]string{"internal": "true"}))
	})

	It("reports ownership conflicts when force is disabled", func() {
		applyDesired(desiredService(namespace, nil, 80))

		// A second manager applies a different selector without
		// taking ownership.
		contender := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "ssa-svc", Namespace: namespace},
		}
		_, err := ensure.CreateOrApply(th.Ctx, cClient, contender, func() error {
			contender.Spec.Selector = map[string]string{"internal": "contender"}
			return nil
		}, ensure.Options{
			FieldManager:   "contender-manager",
			ForceOwnership: ptr.To(false),
		})
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected an apply conflict, got: %v", err)

		// With force the contender wins, and the original manager's
		// next apply (forced) takes the field back.
		_, err = ensure.CreateOrApply(th.Ctx, cClient, contender, func() error {
			contender.Spec.Selector = map[string]string{"internal": "contender"}
			return nil
		}, ensure.Options{FieldManager: "contender-manager"})
		Expect(err).NotTo(HaveOccurred())

		op, obj := applyDesired(desiredService(namespace, nil, 80))
		Expect(op).To(Equal(controllerutil.OperationResultUpdated))
		Expect(obj.Spec.Selector).To(Equal(map[string]string{"internal": "true"}))
	})

	It("keeps pod-level defaults across Deployment reapplies", func() {
		desired := func() *appsv1.Deployment {
			return &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "ssa-deploy", Namespace: namespace},
				Spec: appsv1.DeploymentSpec{
					Replicas: ptr.To(int32(1)),
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ssa"}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ssa"}},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "main", Image: "nginx:1.27.0"},
							},
						},
					},
				},
			}
		}

		obj := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "ssa-deploy", Namespace: namespace},
		}
		op, err := ensure.CreateOrApply(th.Ctx, cClient, obj, func() error {
			obj.Spec = desired().Spec
			return nil
		}, ensure.Options{FieldManager: "lib-common-ensure-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(op).To(Equal(controllerutil.OperationResultCreated))

		c := obj.Spec.Template.Spec.Containers[0]
		Expect(c.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
		Expect(c.TerminationMessagePath).To(Equal("/dev/termination-log"))
		Expect(c.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageReadFile))
		Expect(obj.Spec.Template.Spec.DNSPolicy).To(Equal(corev1.DNSClusterFirst))
		Expect(obj.Spec.Template.Spec.SchedulerName).To(Equal("default-scheduler"))
		rvBefore := obj.ResourceVersion

		// Reconcile with the identical under-specified template: no
		// write, and every default survives - without any
		// client-side merge helpers.
		op, err = ensure.CreateOrApply(th.Ctx, cClient, obj, func() error {
			obj.Spec = desired().Spec
			return nil
		}, ensure.Options{FieldManager: "lib-common-ensure-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(op).To(Equal(controllerutil.OperationResultNone))
		Expect(obj.ResourceVersion).To(Equal(rvBefore))
		Expect(obj.Spec.Template.Spec.Containers[0].TerminationMessagePath).To(Equal("/dev/termination-log"))
	})
})

// ensureKeyValidation exercises the MutateFn key guard and the FieldManager
// requirement without needing a real API server.
var _ = Describe("ensure package input validation", func() {
	It("rejects an empty field manager", func() {
		obj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
		}
		_, err := ensure.CreateOrApply(context.Background(), cClient, obj, func() error { return nil }, ensure.Options{})
		Expect(err).To(MatchError("ensure: FieldManager must be set"))
	})

	It("rejects a MutateFn that changes the object key", func() {
		obj := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "default"},
		}
		_, err := ensure.CreateOrApply(context.Background(), cClient, obj, func() error {
			obj.Name = "different"
			return nil
		}, ensure.Options{FieldManager: "test"})
		Expect(err).To(HaveOccurred())
	})
})
