package controllers

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/podnet"
)

const (
	grafanaEgressPolicyName = "grafana-egress"
	controlPlaneNodeLabel   = "node-role.kubernetes.io/control-plane"

	prometheusPort    = 9090
	lokiPort          = 3100
	kubernetesAPIPort = 6443
)

// GrafanaEgressReconciler limits Grafana's outbound connections to Prometheus,
// Loki, cluster DNS, the Kubernetes API, and the public internet.
type GrafanaEgressReconciler struct {
	client.Client
}

// Reconcile creates or updates the Grafana egress policy and schedules a refresh.
// It skips missing or terminating namespaces. If listing nodes or validating pod
// CIDRs fails, it still tries to apply the policy without public egress.
// Policy errors take precedence. Otherwise, the node error triggers a retry.
func (r *GrafanaEgressReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ns corev1.Namespace
	if err := r.Get(ctx, req.NamespacedName, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Use the same node list for both rules so the public rule excludes
	// every control plane address allowed by the API rule.
	var nodes corev1.NodeList
	var excepts []string
	var publicEgressOK bool
	nodesErr := r.List(ctx, &nodes)
	if nodesErr == nil {
		excepts, publicEgressOK, nodesErr = nodeEgressExcepts(nodes.Items)
	}

	egress := []networkingv1.NetworkPolicyEgressRule{
		dnsEgressRule(),
		monitoringEgressRule("prometheus", prometheusPort),
		monitoringEgressRule("loki", lokiPort),
	}
	// The dashboard and data source sidecars watch the Kubernetes API.
	// Match control plane addresses for clusters that translate the Service
	// IP to a node IP before enforcing the policy.
	if apiServers := controlPlaneCIDRs(nodes.Items); len(apiServers) > 0 {
		rule := networkingv1.NetworkPolicyEgressRule{Ports: tcpPorts(kubernetesAPIPort)}
		for _, cidr := range apiServers {
			rule.To = append(rule.To, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
		egress = append(egress, rule)
	}
	if nodesErr == nil && publicEgressOK {
		egress = append(egress, publicEgressRule(excepts))
	}

	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: req.Name, Name: grafanaEgressPolicyName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		metav1.SetMetaDataLabel(&np.ObjectMeta, kipperLabel, kipperValue)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: platform.GrafanaPodLabels()},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      egress,
		}
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("grafana egress policy: %w", err)
	}
	if nodesErr != nil {
		return ctrl.Result{}, nodesErr
	}
	return ctrl.Result{RequeueAfter: egressRefreshInterval}, nil
}

// SetupWithManager registers watches on the monitoring namespace, its Grafana
// egress policy, and all nodes. Each event queues the monitoring namespace.
func (r *GrafanaEgressReconciler) SetupWithManager(mgr ctrl.Manager) error {
	isMonitoring := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == platform.MonitoringNamespace
	})
	isItsPolicy := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == platform.MonitoringNamespace && obj.GetName() == grafanaEgressPolicyName
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("grafana-egress").
		For(&corev1.Namespace{}, builder.WithPredicates(isMonitoring)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(enqueueMonitoring)).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(enqueueMonitoring), builder.WithPredicates(isItsPolicy)).
		Complete(r)
}

// enqueueMonitoring maps node and policy events to a single namespace request.
func enqueueMonitoring(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: platform.MonitoringNamespace}}}
}

// controlPlaneCIDRs returns the internal and external IPv4 addresses of nodes
// labeled for the control plane as lexicographically sorted /32 CIDRs.
func controlPlaneCIDRs(nodes []corev1.Node) []string {
	var cidrs []string
	for i := range nodes {
		if _, ok := nodes[i].Labels[controlPlaneNodeLabel]; !ok {
			continue
		}
		for _, addr := range nodes[i].Status.Addresses {
			if (addr.Type == corev1.NodeInternalIP || addr.Type == corev1.NodeExternalIP) && podnet.IsIPv4Address(addr.Address) {
				cidrs = append(cidrs, addr.Address+"/32")
			}
		}
	}
	sort.Strings(cidrs)
	return cidrs
}

// monitoringEgressRule allows one TCP port on pods with the given
// app.kubernetes.io/name label in the monitoring namespace.
func monitoringEgressRule(app string, port int32) networkingv1.NetworkPolicyEgressRule {
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: platform.MonitoringNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": app}},
		}},
		Ports: tcpPorts(port),
	}
}

func tcpPorts(port int32) []networkingv1.NetworkPolicyPort {
	tcp, number := corev1.ProtocolTCP, intstr.FromInt32(port)
	return []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &number}}
}
