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
	. "github.com/onsi/ginkgo/v2" //revive:disable:dot-imports
	. "github.com/onsi/gomega"    //revive:disable:dot-imports

	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/openstack-k8s-operators/lib-common/modules/common/deployment"
)

func getExampleDeployment(namespace string, initOrder ...string) *appsv1.Deployment {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-deployment",
			Namespace: namespace,
			Labels:    map[string]string{"app": "test-deployment"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test-deployment"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "test-deployment"}},
				Spec: corev1.PodSpec{
					// Under-specified on purpose: the server defaults
					// these fields and Server-Side Apply must keep the
					// defaults across reconciles.
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx:1.27.0"},
					},
				},
			},
		},
	}
	for _, name := range initOrder {
		dep.Spec.Template.Spec.InitContainers = append(
			dep.Spec.Template.Spec.InitContainers,
			corev1.Container{Name: name, Image: "busybox:1.36"},
		)
	}
	return dep
}

var _ = Describe("deployment package with Server-Side Apply", func() {
	var namespace string

	BeforeEach(func() {
		namespace = uuid.New().String()
		th.CreateNamespace(namespace)
		DeferCleanup(th.DeleteNamespace, namespace)
	})

	It("preserves pod defaults without churn and applies a desired init container reorder", func() {
		key := types.NamespacedName{Namespace: namespace, Name: "test-deployment"}

		_, err := deployment.NewDeployment(
			getExampleDeployment(namespace, "init-a", "init-b"), timeout,
		).CreateOrPatch(ctx, h)
		Expect(err).ShouldNot(HaveOccurred())

		created := &appsv1.Deployment{}
		Expect(cClient.Get(ctx, key, created)).To(Succeed())
		Expect(created.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
		Expect(created.Spec.Template.Spec.Containers[0].TerminationMessagePath).To(Equal("/dev/termination-log"))
		Expect(created.Spec.Template.Spec.DNSPolicy).To(Equal(corev1.DNSClusterFirst))
		Expect(created.Spec.Template.Spec.InitContainers).To(HaveLen(2))
		Expect(created.Spec.Template.Spec.InitContainers[0].Name).To(Equal("init-a"))

		// Reconciling the identical under-specified desired state
		// performs no write: pod-level server defaults survive.
		_, err = deployment.NewDeployment(
			getExampleDeployment(namespace, "init-a", "init-b"), timeout,
		).CreateOrPatch(ctx, h)
		Expect(err).ShouldNot(HaveOccurred())
		reconciled := &appsv1.Deployment{}
		Expect(cClient.Get(ctx, key, reconciled)).To(Succeed())
		Expect(reconciled.ResourceVersion).To(Equal(created.ResourceVersion))
		Expect(reconciled.Spec.Template.Spec.Containers[0].TerminationMessagePath).To(Equal("/dev/termination-log"))

		// A reordered init container list is applied: init containers
		// run in list order, so the desired order must be honored.
		_, err = deployment.NewDeployment(
			getExampleDeployment(namespace, "init-b", "init-a"), timeout,
		).CreateOrPatch(ctx, h)
		Expect(err).ShouldNot(HaveOccurred())
		reordered := &appsv1.Deployment{}
		Expect(cClient.Get(ctx, key, reordered)).To(Succeed())
		Expect(reordered.ResourceVersion).NotTo(Equal(reconciled.ResourceVersion))
		Expect(reordered.Spec.Template.Spec.InitContainers).To(HaveLen(2))
		Expect(reordered.Spec.Template.Spec.InitContainers[0].Name).To(Equal("init-b"))
		Expect(reordered.Spec.Template.Spec.InitContainers[1].Name).To(Equal("init-a"))
		// Server defaults survive the reorder.
		Expect(reordered.Spec.Template.Spec.InitContainers[0].TerminationMessagePath).To(Equal("/dev/termination-log"))
	})
})
