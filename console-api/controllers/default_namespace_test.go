package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDefaultNamespace_GetsTheProjectEgressPolicy(t *testing.T) {
	ctx := context.Background()
	node := nodeWithIP("worker-1", "ExternalIP", "203.0.113.9")
	c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(namespaceObj("default"), node).Build()
	r := &DefaultNamespaceReconciler{Client: c}

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
	require.NoError(t, err)
	assert.Equal(t, egressRefreshInterval, res.RequeueAfter)

	// Apps without a project need the same isolation as project workloads.
	require.NoError(t, reconcileEgressPolicy(ctx, c, "project-test"))
	var got, want networkingv1.NetworkPolicy
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: workloadEgressPolicyName, Namespace: "default"}, &got))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: workloadEgressPolicyName, Namespace: "project-test"}, &want))
	assert.Equal(t, want.Spec, got.Spec)
	assert.Equal(t, want.Labels, got.Labels)
}

func TestDefaultNamespace_ANodeChangeRefreshesThePolicy(t *testing.T) {
	assert.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Name: "default"}}},
		enqueueDefaultNamespace(context.Background(), nodeWithIP("n1", "InternalIP", "10.0.0.5")))
}
