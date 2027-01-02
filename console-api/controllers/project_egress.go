package controllers

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/podnet"
)

const workloadEgressPolicyName = "kipper-workload-egress"

// egressRefreshInterval sets the fallback refresh period for missed node events.
const egressRefreshInterval = 30 * time.Minute

// egressExceptCIDRs returns sorted exclusions for public IPv4 egress.
// Workload and build policies both use podnet to check that every node reports
// IPv4-only pod CIDRs. A node can have its own IPv6 address and still qualify.
// On error, callers must omit the public egress rule.
func egressExceptCIDRs(ctx context.Context, reader client.Reader) (excepts []string, publicEgressOK bool, err error) {
	var nodes corev1.NodeList
	if err := reader.List(ctx, &nodes); err != nil {
		return nil, false, fmt.Errorf("listing nodes for egress policy: %w", err)
	}
	return nodeEgressExcepts(nodes.Items)
}

// nodeEgressExcepts returns sorted IPv4 exclusions from a single node list.
// On error, callers must omit the public egress rule.
func nodeEgressExcepts(nodes []corev1.Node) (excepts []string, publicEgressOK bool, err error) {
	inputs := make([]podnet.Node, 0, len(nodes))
	for i := range nodes {
		n := podnet.Node{Name: nodes[i].Name, PodCIDRs: nodes[i].Spec.PodCIDRs}
		for _, addr := range nodes[i].Status.Addresses {
			if addr.Type == corev1.NodeInternalIP || addr.Type == corev1.NodeExternalIP {
				n.Addresses = append(n.Addresses, addr.Address)
			}
		}
		inputs = append(inputs, n)
	}
	excepts, err = podnet.EgressExcepts(inputs)
	if err != nil {
		return nil, false, err
	}
	sort.Strings(excepts)
	return excepts, true, nil
}

// reconcileEgressPolicy creates or updates the namespace's default-deny egress
// policy. It leaves ingress unrestricted for Traefik, KEDA, and Prometheus.
//
// If listing nodes or validating pod CIDRs fails, the function still tries
// to apply a policy allowing only cluster DNS and traffic within the namespace.
// Policy errors take precedence. Otherwise, the original error triggers a retry.
func reconcileEgressPolicy(ctx context.Context, c client.Client, ns string) error {
	excepts, publicEgressOK, listErr := egressExceptCIDRs(ctx, c)

	egress := []networkingv1.NetworkPolicyEgressRule{
		dnsEgressRule(),
		// A pod selector alone lets apps reach bound services in this namespace.
		{
			To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
		},
	}
	if listErr == nil && publicEgressOK {
		egress = append(egress, publicEgressRule(excepts))
	}

	desired := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workloadEgressPolicyName,
			Namespace: ns,
			Labels:    map[string]string{kipperLabel: kipperValue},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      egress,
		},
	}

	var existing networkingv1.NetworkPolicy
	err := c.Get(ctx, types.NamespacedName{Name: workloadEgressPolicyName, Namespace: ns}, &existing)
	switch {
	case errors.IsNotFound(err):
		if cerr := c.Create(ctx, desired); cerr != nil {
			return cerr
		}
	case err != nil:
		return err
	default:
		existing.Spec = desired.Spec
		existing.Labels = desired.Labels
		if uerr := c.Update(ctx, &existing); uerr != nil {
			return uerr
		}
	}
	return listErr
}

// dnsEgressRule allows DNS queries to CoreDNS. It matches the pods because the
// DNS service IP can fall within an excluded private range.
func dnsEgressRule() networkingv1.NetworkPolicyEgressRule {
	udp := corev1.ProtocolUDP
	tcp := corev1.ProtocolTCP
	port53 := intstr.FromInt32(53)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
		}},
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &udp, Port: &port53},
			{Protocol: &tcp, Port: &port53},
		},
	}
}

// publicEgressRule allows IPv4 traffic on any port outside the supplied CIDRs.
// Callers exclude internal ranges, cloud metadata, pod networks, and node IPs.
// A public API load balancer outside those ranges remains reachable unless
// a node reports its address as an InternalIP or ExternalIP.
func publicEgressRule(excepts []string) networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: excepts},
		}},
	}
}

// enqueueProjectsForNode queues all projects to refresh their node IP exclusions.
// New bare-metal nodes can have public IPs outside the excluded private ranges.
func (r *ProjectReconciler) enqueueProjectsForNode(ctx context.Context, _ client.Object) []reconcile.Request {
	var projects kipperv1.ProjectList
	if err := r.List(ctx, &projects); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(projects.Items))
	for i := range projects.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: projects.Items[i].Name}})
	}
	return reqs
}
