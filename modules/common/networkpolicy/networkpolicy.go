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

// Package networkpolicy provides utilities for managing Kubernetes NetworkPolicy resources
package networkpolicy

import (
	"context"
	"fmt"
	"time"

	"github.com/openstack-k8s-operators/lib-common/modules/common/ensure"
	"github.com/openstack-k8s-operators/lib-common/modules/common/helper"
	"github.com/openstack-k8s-operators/lib-common/modules/common/util"

	networkingv1 "k8s.io/api/networking/v1"
	k8s_errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// NewNetworkPolicy returns an initialized NetworkPolicy.
func NewNetworkPolicy(networkPolicy *networkingv1.NetworkPolicy, timeout time.Duration) *NetworkPolicy {
	return &NetworkPolicy{networkPolicy: networkPolicy, timeout: timeout}
}

// CreateOrPatch creates or patches the wrapped NetworkPolicy, requeueing
// after the configured timeout if the API returns NotFound.
func (n *NetworkPolicy) CreateOrPatch(
	ctx context.Context,
	h *helper.Helper,
) (ctrl.Result, error) {
	networkPolicy := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      n.networkPolicy.Name,
			Namespace: n.networkPolicy.Namespace,
		},
	}

	// Server-Side Apply the desired state, see the Deployment helper for
	// the rationale. The client-side normalizeSpec this helper carried is
	// no longer needed: the API server defaults protocol and policyTypes,
	// and Server-Side Apply preserves those defaults without churning.
	op, err := ensure.CreateOrApply(ctx, h.GetClient(), networkPolicy, func() error {
		networkPolicy.Labels = util.MergeStringMaps(n.networkPolicy.Labels)
		networkPolicy.Annotations = util.MergeStringMaps(n.networkPolicy.Annotations)
		networkPolicy.Spec = *n.networkPolicy.Spec.DeepCopy()

		return controllerutil.SetControllerReference(h.GetBeforeObject(), networkPolicy, h.GetScheme())
	}, ensure.Options{FieldManager: h.GetFieldManager()})
	if err != nil {
		if k8s_errors.IsNotFound(err) {
			h.GetLogger().Info(fmt.Sprintf("NetworkPolicy %s not found, reconcile in %s", networkPolicy.Name, n.timeout))
			return ctrl.Result{RequeueAfter: n.timeout}, nil
		}
		return ctrl.Result{}, err
	}
	if op != controllerutil.OperationResultNone {
		h.GetLogger().Info(fmt.Sprintf("NetworkPolicy %s - %s", networkPolicy.Name, op))
	}

	return ctrl.Result{}, nil
}

// Delete - delete a NetworkPolicy.
func (n *NetworkPolicy) Delete(
	ctx context.Context,
	h *helper.Helper,
) error {
	err := h.GetClient().Delete(ctx, n.networkPolicy)
	if err != nil && !k8s_errors.IsNotFound(err) {
		return fmt.Errorf("error deleting NetworkPolicy %s: %w", n.networkPolicy.Name, err)
	}
	return nil
}
