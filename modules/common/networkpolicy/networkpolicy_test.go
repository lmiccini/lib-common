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

package networkpolicy

import (
	"testing"
	"time"

	. "github.com/onsi/gomega" // nolint:revive
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const testTimeout = 5 * time.Second

// portWithoutProtocol returns a NetworkPolicyPort with a port number but no
// protocol, so tests can exercise the defaulting performed by the package.
func portWithoutProtocol(port int32) networkingv1.NetworkPolicyPort {
	return networkingv1.NetworkPolicyPort{Port: ptr.To(intstr.FromInt32(port))}
}

// The normalizeSpec/normalizePorts/normalizePolicyTypes unit tests were
// removed together with the functions they covered: Server-Side Apply
// preserves the API server's own protocol and policyTypes defaults, so the
// client-side normalization is no longer needed. The end-to-end behavior
// is covered by the envtest functional suite.

func TestNewNetworkPolicy(t *testing.T) {
	g := NewWithT(t)

	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "namespace",
		},
	}

	wrapped := NewNetworkPolicy(np, testTimeout)

	g.Expect(wrapped).NotTo(BeNil())
	// The wrapper retains the object and timeout it was given.
	g.Expect(wrapped.networkPolicy).To(BeIdenticalTo(np))
	g.Expect(wrapped.timeout).To(Equal(testTimeout))
}
