package main

import (
	"context"
	"slices"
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

// TestTheDefaultNamespaceKeepsItsEgressPolicy verifies that the controller
// creates the policy without a project, excludes new nodes, and restores the
// policy after deletion.
func TestTheDefaultNamespaceKeepsItsEgressPolicy(t *testing.T) {
	cfg := apiservertest.Start(t)
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	c, err := crclient.New(cfg, crclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: controllerLeaseNamespace}}); err != nil {
		t.Fatal(err)
	}
	addNode := func(name, podCIDR, ip string) {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{PodCIDR: podCIDR, PodCIDRs: []string{podCIDR}}}
		if err := c.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
		node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: ip}}
		if err := c.Status().Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	policy := networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kipper-workload-egress"}}
	blocks := func(cidr string) func() bool {
		return func() bool {
			var np networkingv1.NetworkPolicy
			if c.Get(ctx, crclient.ObjectKeyFromObject(&policy), &np) != nil {
				return false
			}
			for _, rule := range np.Spec.Egress {
				for _, peer := range rule.To {
					if peer.IPBlock != nil && slices.Contains(peer.IPBlock.Except, cidr) {
						return true
					}
				}
			}
			return false
		}
	}

	addNode("first", "10.42.0.0/24", "203.0.113.9")
	m := newConsoleAPIManager(t, cfg, scheme, "console-api", controllerLeaseTiming, nil)
	if err := (&controllers.DefaultNamespaceReconciler{Client: m.mgr.GetClient()}).SetupWithManager(m.mgr); err != nil {
		t.Fatal(err)
	}
	m.start(t)
	defer m.stop()
	eventually(t, "the policy for the first node", blocks("203.0.113.9/32"))

	addNode("second", "10.42.1.0/24", "203.0.113.10")
	eventually(t, "the exclusion of the second node", blocks("203.0.113.10/32"))

	if err := c.Delete(ctx, &policy); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the return of the deleted policy", blocks("203.0.113.10/32"))
}
