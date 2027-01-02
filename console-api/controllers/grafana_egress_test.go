package controllers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

func controlPlaneNode(name, ip string, podCIDRs ...string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"node-role.kubernetes.io/control-plane": "true"}},
		Spec:       corev1.NodeSpec{PodCIDRs: podCIDRs},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
	}
}

func monitoringNS() *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platform.MonitoringNamespace}}
}

func reconcileGrafanaEgress(t *testing.T, c client.Client) (*networkingv1.NetworkPolicy, error) {
	t.Helper()
	r := &GrafanaEgressReconciler{Client: c}
	_, rerr := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: platform.MonitoringNamespace}})
	var np networkingv1.NetworkPolicy
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: platform.MonitoringNamespace, Name: grafanaEgressPolicyName}, &np))
	for i, rule := range np.Spec.Egress {
		require.NotEmpty(t, rule.To, "rule %d has no destination filter and allows all destinations", i)
	}
	return &np, rerr
}

// podPorts groups destination ports by namespace and app label.
func podPorts(np *networkingv1.NetworkPolicy) map[string][]int32 {
	out := map[string][]int32{}
	for _, rule := range np.Spec.Egress {
		for _, to := range rule.To {
			if to.PodSelector == nil {
				continue
			}
			key := "any namespace"
			if to.NamespaceSelector != nil {
				key = to.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]
			}
			for _, label := range []string{"app.kubernetes.io/name", "k8s-app"} {
				if v := to.PodSelector.MatchLabels[label]; v != "" {
					key += "/" + v
				}
			}
			for _, p := range rule.Ports {
				out[key] = append(out[key], p.Port.IntVal)
			}
		}
	}
	return out
}

func ipRules(np *networkingv1.NetworkPolicy) map[string]networkingv1.NetworkPolicyEgressRule {
	out := map[string]networkingv1.NetworkPolicyEgressRule{}
	for _, rule := range np.Spec.Egress {
		for _, to := range rule.To {
			if to.IPBlock != nil {
				out[to.IPBlock.CIDR] = rule
			}
		}
	}
	return out
}

func TestGrafanaEgress_ReachesOnlyItsDataSourcesInsideTheCluster(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(monitoringNS(),
		controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24"),
		nodeWithIP("worker", string(corev1.NodeInternalIP), "203.0.113.11"),
	).Build()

	np, err := reconcileGrafanaEgress(t, c)
	require.NoError(t, err)

	assert.Equal(t, platform.GrafanaPodLabels(), np.Spec.PodSelector.MatchLabels)
	assert.Equal(t, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, np.Spec.PolicyTypes)
	assert.Equal(t, map[string][]int32{
		"kube-system/kube-dns":  {53, 53},
		"monitoring/prometheus": {9090},
		"monitoring/loki":       {3100},
	}, podPorts(np))

	require.Len(t, np.Spec.Egress, 5, "DNS, both data sources, the Kubernetes API and the internet")
	for _, rule := range np.Spec.Egress[1:3] {
		require.Len(t, rule.Ports, 1)
		assert.Equal(t, corev1.ProtocolTCP, *rule.Ports[0].Protocol)
	}

	rules := ipRules(np)
	require.Len(t, rules, 2, "the Kubernetes API and the internet")
	api := rules["203.0.113.10/32"]
	require.Len(t, api.Ports, 1, "other ports on the server stay closed")
	assert.Equal(t, int32(6443), api.Ports[0].Port.IntVal)
	assert.Equal(t, corev1.ProtocolTCP, *api.Ports[0].Protocol)

	internet := rules["0.0.0.0/0"]
	require.Len(t, internet.To, 1)
	for _, blocked := range []string{"10.0.0.0/8", "169.254.0.0/16", "203.0.113.10/32", "203.0.113.11/32"} {
		assert.Contains(t, internet.To[0].IPBlock.Except, blocked)
	}
}

func TestGrafanaEgress_KeepsDataSourcesWhenThePodNetworkIsUnknown(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(monitoringNS(), controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24", "fd00::/64")).Build()

	np, err := reconcileGrafanaEgress(t, c)

	require.Error(t, err, "the error must trigger a retry")
	assert.Contains(t, podPorts(np), "monitoring/prometheus")
	assert.Contains(t, podPorts(np), "monitoring/loki")
	assert.Contains(t, ipRules(np), "203.0.113.10/32")
	assert.NotContains(t, ipRules(np), "0.0.0.0/0")
}

func TestGrafanaEgress_ClosesAddressRulesWhenNodesCannotBeRead(t *testing.T) {
	unreadable := false
	c := crfake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(monitoringNS(), controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.NodeList); ok && unreadable {
					return errors.New("nodes unavailable")
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
	_, err := reconcileGrafanaEgress(t, c)
	require.NoError(t, err)

	unreadable = true
	np, err := reconcileGrafanaEgress(t, c)

	require.Error(t, err)
	assert.Len(t, np.Spec.Egress, 3, "DNS and both data sources")
	assert.Empty(t, ipRules(np))
}

func TestGrafanaEgress_OpensNoAPIPortWithoutAControlPlaneNode(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(monitoringNS(), nodeWithIP("worker", string(corev1.NodeInternalIP), "203.0.113.11")).Build()

	np, err := reconcileGrafanaEgress(t, c)

	require.NoError(t, err)
	assert.Len(t, np.Spec.Egress, 4, "DNS, both data sources and the internet")
}

func TestGrafanaEgress_FollowsANewControlPlaneNode(t *testing.T) {
	c := crfake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(monitoringNS(), controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24")).Build()
	_, err := reconcileGrafanaEgress(t, c)
	require.NoError(t, err)

	require.NoError(t, c.Create(context.Background(), controlPlaneNode("cp2", "203.0.113.12", "10.42.1.0/24")))
	np, err := reconcileGrafanaEgress(t, c)

	require.NoError(t, err)
	assert.Contains(t, ipRules(np), "203.0.113.12/32")
	assert.Contains(t, ipRules(np)["0.0.0.0/0"].To[0].IPBlock.Except, "203.0.113.12/32")
}

func TestGrafanaEgress_LeavesADeletedNamespaceAlone(t *testing.T) {
	terminating := monitoringNS()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"example.com/wait"}
	for name, objs := range map[string][]client.Object{
		"missing":     {controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24")},
		"terminating": {controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24"), terminating},
	} {
		t.Run(name, func(t *testing.T) {
			c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(objs...).Build()

			res, err := (&GrafanaEgressReconciler{Client: c}).Reconcile(context.Background(),
				ctrl.Request{NamespacedName: types.NamespacedName{Name: platform.MonitoringNamespace}})

			require.NoError(t, err)
			assert.Zero(t, res.RequeueAfter)
			var policies networkingv1.NetworkPolicyList
			require.NoError(t, c.List(context.Background(), &policies))
			assert.Empty(t, policies.Items)
		})
	}
}

func TestGrafanaEgress_BuildsBothNodeRulesFromOneRead(t *testing.T) {
	// A node added between separate reads could appear in the API rule
	// while the public rule still allows traffic to all its ports.
	c := crfake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(monitoringNS(), controlPlaneNode("cp", "203.0.113.10", "10.42.0.0/24")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := cl.List(ctx, list, opts...); err != nil {
					return err
				}
				if _, ok := list.(*corev1.NodeList); ok {
					return client.IgnoreAlreadyExists(cl.Create(ctx, controlPlaneNode("cp2", "203.0.113.12", "10.42.1.0/24")))
				}
				return nil
			},
		}).Build()

	np, err := reconcileGrafanaEgress(t, c)

	require.NoError(t, err)
	assert.NotContains(t, ipRules(np), "203.0.113.12/32", "the node joined after the controller listed nodes for the public rule")
}
