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
	. "github.com/onsi/ginkgo/v2" // nolint:revive
	. "github.com/onsi/gomega"    // nolint:revive

	"github.com/openstack-k8s-operators/lib-common/modules/common/ensure"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("ensure", func() {
	var namespace string

	BeforeEach(func() {
		// NOTE: We need to create a unique namespace for each test run as
		// namespaces cannot be deleted in a locally running envtest. See
		// https://book.kubebuilder.io/reference/envtest.html#namespace-usage-limitation
		namespace = uuid.New().String()
		th.CreateNamespace(namespace)
		DeferCleanup(th.DeleteNamespace, namespace)
	})

	// desiredServiceSpec returns the service spec an operator would build:
	// it omits targetPort, which the API server defaults from port on every
	// write. This is the classic pattern that makes controllerutil.
	// CreateOrPatch report spurious updates on every reconcile.
	desiredServiceSpec := func(port int32) corev1.ServiceSpec {
		return corev1.ServiceSpec{
			Selector: map[string]string{"app": "mariadb"},
			Ports: []corev1.ServicePort{{
				Name:     "database",
				Port:     port,
				Protocol: corev1.ProtocolTCP,
			}},
		}
	}

	assertStoredService := func(name string) (*corev1.Service, types.NamespacedName) {
		key := types.NamespacedName{Name: name, Namespace: namespace}
		service := &corev1.Service{}
		Expect(cClient.Get(ctx, key, service)).To(Succeed())
		return service, key
	}

	Describe("CreateOrPatch", func() {
		It("creates the object when it does not exist", func() {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "create", Namespace: namespace},
			}
			op, err := ensure.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultCreated))

			stored, _ := assertStoredService("create")
			// The API server defaulted targetPort and clusterIP on create.
			Expect(stored.Spec.Ports[0].TargetPort.IntValue()).To(Equal(3306))
			Expect(stored.Spec.ClusterIP).NotTo(BeEmpty())
		})

		It("suppresses spurious updates caused by server-side defaulting", func() {
			// Create the service with the desired spec.
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "spurious", Namespace: namespace},
			}
			op, err := ensure.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultCreated))

			stored, _ := assertStoredService("spurious")
			rvAfterCreate := stored.ResourceVersion
			Expect(stored.Spec.Ports[0].TargetPort.IntValue()).To(Equal(3306))

			// Reconcile again with the exact same desired spec. The
			// in-memory comparison reports a change (targetPort is
			// missing from the desired spec), but the dry-run
			// confirmation proves it is a no-op.
			svc = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "spurious", Namespace: namespace},
			}
			op, err = ensure.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultNone))

			stored, _ = assertStoredService("spurious")
			Expect(stored.ResourceVersion).To(Equal(rvAfterCreate))
			// obj reports the stored state, including server defaults.
			Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(3306))
		})

		It("contrasts with controllerutil.CreateOrPatch, which spurious-updates", func() {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "control", Namespace: namespace},
			}
			op, err := controllerutil.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultCreated))

			stored, _ := assertStoredService("control")
			rvAfterCreate := stored.ResourceVersion

			// Same reconcile, same desired spec: controller-runtime
			// reports OperationResultUpdated because the desired spec
			// omits the defaulted targetPort. This is the spurious
			// "operation: updated" log noise ensure.CreateOrPatch
			// suppresses.
			svc = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "control", Namespace: namespace},
			}
			op, err = controllerutil.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultUpdated))

			// Note that a modern API server re-defaults the patch to a
			// no-op, so the resourceVersion is not bumped: the cost of the
			// spurious update is the misleading result (and the wasted
			// PATCH round-trip through admission), not an etcd write.
			stored, _ = assertStoredService("control")
			Expect(stored.ResourceVersion).To(Equal(rvAfterCreate))
		})

		It("reports updated when a real change is made", func() {
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "real-change", Namespace: namespace},
			}
			op, err := ensure.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultCreated))

			svc = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "real-change", Namespace: namespace},
			}
			op, err = ensure.CreateOrPatch(ctx, cClient, svc, func() error {
				svc.Spec = desiredServiceSpec(3307)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultUpdated))

			stored, _ := assertStoredService("real-change")
			Expect(stored.Spec.Ports[0].Port).To(Equal(int32(3307)))
			// The API server re-defaulted targetPort to the new port.
			Expect(stored.Spec.Ports[0].TargetPort.IntValue()).To(Equal(3307))
		})

		It("works with an uncached client as well", func() {
			// The lib-common wrappers are handed helper clients, which
			// are usually non-cached; make sure the same flow works
			// with a client built without a cache.
			c, err := client.New(cfg, client.Options{Scheme: cClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())

			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "uncached", Namespace: namespace},
			}
			op, err := ensure.CreateOrPatch(ctx, c, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultCreated))

			svc = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "uncached", Namespace: namespace},
			}
			op, err = ensure.CreateOrPatch(ctx, c, svc, func() error {
				svc.Spec = desiredServiceSpec(3306)
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(op).To(Equal(controllerutil.OperationResultNone))
		})
	})
})
