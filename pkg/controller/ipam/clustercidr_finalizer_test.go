/*
Copyright 2025 The Kubernetes Authors.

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

package ipam

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8stesting "k8s.io/client-go/testing"

	v1 "sigs.k8s.io/node-ipam-controller/pkg/apis/clustercidr/v1"
	clustercidrfake "sigs.k8s.io/node-ipam-controller/pkg/client/clientset/versioned/fake"
)

// clusterCIDRWithEmptyValues returns a ClusterCIDR whose node selector carries
// an explicit empty values list, the way a manifest with `values: []` does.
func clusterCIDRWithEmptyValues(name string) *v1.ClusterCIDR {
	return &v1.ClusterCIDR{
		ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "1"},
		Spec: v1.ClusterCIDRSpec{
			PerNodeHostBits: 8,
			IPv4:            "10.150.0.0/16",
			NodeSelector: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "repro",
						Operator: corev1.NodeSelectorOpExists,
						Values:   []string{},
					}},
				}},
			},
		},
	}
}

// rejectNodeSelectorChanges emulates the ClusterCIDR API, which rejects any
// update that changes the node selector. The typed client drops an explicit
// empty values list, so an update of the whole object always changes it.
// It returns a counter of the updates that reached the API.
func rejectNodeSelectorChanges(client *clustercidrfake.Clientset) *int {
	updates := 0
	client.PrependReactor("update", "clustercidrs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updates++
		updated, ok := action.(k8stesting.UpdateAction).GetObject().(*v1.ClusterCIDR)
		if !ok {
			return false, nil, nil
		}
		// The API server sees the JSON the typed client puts on the wire, where
		// an explicit empty values list is dropped by omitempty, so the node
		// selector it receives is not the one it stored.
		body, err := json.Marshal(updated)
		if err != nil {
			return true, nil, err
		}
		var wire struct {
			Spec struct {
				NodeSelector struct {
					NodeSelectorTerms []struct {
						MatchExpressions []map[string]any `json:"matchExpressions"`
					} `json:"nodeSelectorTerms"`
				} `json:"nodeSelector"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			return true, nil, err
		}
		hasValues := len(wire.Spec.NodeSelector.NodeSelectorTerms) > 0 &&
			len(wire.Spec.NodeSelector.NodeSelectorTerms[0].MatchExpressions) > 0
		if hasValues {
			_, hasValues = wire.Spec.NodeSelector.NodeSelectorTerms[0].MatchExpressions[0]["values"]
		}
		if !hasValues {
			return true, nil, apierrors.NewInvalid(
				schema.GroupKind{Group: "networking.x-k8s.io", Kind: "ClusterCIDR"},
				updated.Name,
				field.ErrorList{field.Invalid(field.NewPath("spec", "nodeSelector"),
					updated.Spec.NodeSelector, "NodeSelector cannot be changed.")},
			)
		}
		return false, nil, nil
	})
	return &updates
}

// TestCreateClusterCIDRKeepsEmptyValuesNodeSelector asserts that adding the
// finalizer does not update the ClusterCIDR spec, which the API rejects once
// the typed client has dropped an explicit empty values list.
func TestCreateClusterCIDRKeepsEmptyValuesNodeSelector(t *testing.T) {
	ctx := context.Background()
	clusterCIDR := clusterCIDRWithEmptyValues("repro-empty-values")
	client := clustercidrfake.NewSimpleClientset(clusterCIDR)
	updates := rejectNodeSelectorChanges(client)

	r := &multiCIDRRangeAllocator{
		networkClient: client.NetworkingV1().ClusterCIDRs(),
		lock:          &sync.Mutex{},
	}
	require.NoError(t, r.createClusterCIDR(ctx, clusterCIDR, false, map[string]*clusterCIDREntry{}))

	stored, err := client.NetworkingV1().ClusterCIDRs().Get(ctx, clusterCIDR.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Contains(t, stored.Finalizers, clusterCIDRFinalizer)
	assert.Zero(t, *updates, "the finalizer must be written with a metadata-only patch, not an update of the whole object")
}

// TestReconcileDeleteRemovesFinalizerWithEmptyValuesNodeSelector asserts the
// same for the finalizer removal on delete.
func TestReconcileDeleteRemovesFinalizerWithEmptyValuesNodeSelector(t *testing.T) {
	ctx := context.Background()
	clusterCIDR := clusterCIDRWithEmptyValues("repro-empty-values")
	clusterCIDR.Finalizers = []string{clusterCIDRFinalizer}
	client := clustercidrfake.NewSimpleClientset(clusterCIDR)
	updates := rejectNodeSelectorChanges(client)

	r := &multiCIDRRangeAllocator{
		networkClient: client.NetworkingV1().ClusterCIDRs(),
		lock:          &sync.Mutex{},
	}
	require.NoError(t, r.reconcileDelete(ctx, clusterCIDR))

	stored, err := client.NetworkingV1().ClusterCIDRs().Get(ctx, clusterCIDR.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, stored.Finalizers, clusterCIDRFinalizer)
	assert.Zero(t, *updates, "the finalizer must be removed with a metadata-only patch, not an update of the whole object")
}
