package main

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getkipper/kipper/console-api/controllers"
	"github.com/getkipper/kipper/console-api/internal/apiservertest"
)

func TestGrafanaKeepsItsEgressPolicy(t *testing.T) {
	// Monitoring can start after the controller. The policy must then track
	// new control plane nodes and be recreated if deleted.
	cfg := apiservertest.Start(t)
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	c, err := crclient.New(cfg, crclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	create := func(obj crclient.Object) {
		t.Helper()
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	addServer := func(name, podCIDR, ip string) {
		t.Helper()
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"node-role.kubernetes.io/control-plane": "true"}},
			Spec:       corev1.NodeSpec{PodCIDR: podCIDR, PodCIDRs: []string{podCIDR}},
		}
		create(node)
		node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: ip}}
		if err := c.Status().Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	policy := networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "grafana-egress"}}
	reaches := func(cidr string) func() bool {
		return func() bool {
			var np networkingv1.NetworkPolicy
			if c.Get(ctx, crclient.ObjectKeyFromObject(&policy), &np) != nil {
				return false
			}
			for _, rule := range np.Spec.Egress {
				for _, peer := range rule.To {
					if peer.IPBlock != nil && peer.IPBlock.CIDR == cidr {
						return true
					}
				}
			}
			return false
		}
	}

	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controllerLeaseNamespace}})
	addServer("first", "10.42.0.0/24", "203.0.113.9")
	m := newConsoleAPIManager(t, cfg, scheme, "console-api", controllerLeaseTiming, nil)
	if err := (&controllers.GrafanaEgressReconciler{Client: m.mgr.GetClient()}).SetupWithManager(m.mgr); err != nil {
		t.Fatal(err)
	}
	m.start(t)
	defer m.stop()

	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}})
	eventually(t, "the policy for the first server", reaches("203.0.113.9/32"))

	addServer("second", "10.42.1.0/24", "203.0.113.10")
	eventually(t, "access to the second server's API", reaches("203.0.113.10/32"))

	if err := c.Delete(ctx, &policy); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the return of the deleted policy", reaches("203.0.113.10/32"))
}
