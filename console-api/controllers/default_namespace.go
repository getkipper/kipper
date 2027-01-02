package controllers

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// DefaultNamespaceReconciler maintains the workload egress policy in the default
// namespace, where apps run when deployed without a project.
type DefaultNamespaceReconciler struct {
	client.Client
}

// Reconcile applies the policy to the requested namespace. On success, it
// schedules a refresh in case the controller misses a node or policy change.
func (r *DefaultNamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if err := reconcileEgressPolicy(ctx, r.Client, req.Name); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: egressRefreshInterval}, nil
}

// SetupWithManager watches the default namespace, its workload egress policy,
// and all nodes. Each event queues the default namespace for reconciliation.
func (r *DefaultNamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	isDefault := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == metav1.NamespaceDefault
	})
	isItsPolicy := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == metav1.NamespaceDefault && obj.GetName() == workloadEgressPolicyName
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("default-namespace").
		For(&corev1.Namespace{}, builder.WithPredicates(isDefault)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(enqueueDefaultNamespace)).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(enqueueDefaultNamespace), builder.WithPredicates(isItsPolicy)).
		Complete(r)
}

// enqueueDefaultNamespace maps node and policy events to a single namespace request.
func enqueueDefaultNamespace(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: metav1.NamespaceDefault}}}
}
