package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

// solverIngress models the metadata and host of a cert-manager HTTP-01 solver Ingress.
func solverIngress(host string) *networkingv1.Ingress {
	yes := true
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cm-acme-http-solver-x7k2p", Namespace: "project-test",
			Labels: map[string]string{
				"acme.cert-manager.io/http-domain": "1017251311", "acme.cert-manager.io/http-token": "1002436702",
				"acme.cert-manager.io/http01-solver": "true",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "acme.cert-manager.io/v1", Kind: "Challenge", Name: "my-app-redirect-tls-1-2-3", UID: "uid-challenge",
				Controller: &yes, BlockOwnerDeletion: &yes,
			}},
		},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: host}}},
	}
}

func TestRedirectFrom_ARenewalKeepsTheRedirect(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme()
	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{Host: "example.com", RedirectFrom: []string{"www.example.com"}}
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
	r := &AppReconciler{Client: c, Scheme: scheme, Domain: "test.example.io"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
	served := func() bool {
		var list networkingv1.IngressList
		require.NoError(t, c.List(ctx, &list))
		for _, ing := range list.Items {
			if ing.Labels["acme.cert-manager.io/http01-solver"] != "" {
				continue
			}
			for _, rule := range ing.Spec.Rules {
				if rule.Host == "www.example.com" {
					return true
				}
			}
		}
		return false
	}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, served(), "The redirect Ingress should include www.example.com before renewal.")

	solver := solverIngress("www.example.com")
	require.NoError(t, c.Create(ctx, solver))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, served(), "The redirect Ingress should still include www.example.com during renewal.")
}

func TestRedirectFrom_OnlyASolverIngressIsIgnored(t *testing.T) {
	// Any Ingress writer can set the name or label, so the solver exemption
	// also requires a controller reference to a cert-manager Challenge.
	for name, change := range map[string]func(*networkingv1.Ingress){
		"without the label":       func(ing *networkingv1.Ingress) { ing.Labels = nil },
		"without an owner":        func(ing *networkingv1.Ingress) { ing.OwnerReferences = nil },
		"owned by something else": func(ing *networkingv1.Ingress) { ing.OwnerReferences[0].Kind = "Certificate" },
		"another API's Challenge": func(ing *networkingv1.Ingress) { ing.OwnerReferences[0].APIVersion = "example.com/v1" },
		"owner is not in control": func(ing *networkingv1.Ingress) { ing.OwnerReferences[0].Controller = nil },
	} {
		t.Run(name, func(t *testing.T) {
			ing := solverIngress("www.example.com")
			change(ing)
			c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(ing).Build()
			accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, newTestApp(), "test.example.io", "example.com", []string{"www.example.com"})
			require.NoError(t, err)
			assert.Empty(t, accepted)
			assert.Len(t, refused, 1)
		})
	}
}

func TestRedirectFrom_ASiblingsHostIsRefusedDuringItsRenewal(t *testing.T) {
	sibling := newTestApp()
	sibling.Name = "site"
	sibling.Spec.Route = &kipperv1.AppRoute{Host: "www.example.com"}
	c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(sibling, solverIngress("www.example.com")).Build()
	accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, newTestApp(), "test.example.io", "example.com", []string{"www.example.com"})
	require.NoError(t, err)
	assert.Empty(t, accepted)
	assert.Len(t, refused, 1)
}

func TestRouteHost_ARefusalIsCheckedAgain(t *testing.T) {
	// The app controller needs a retry because it doesn't watch for deletion
	// of the namespace that owns the host.
	for name, route := range map[string]*kipperv1.AppRoute{
		"redirect host": {Host: "example.com", RedirectFrom: []string{"www.example.com"}},
		"main host":     {Host: "www.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			app := newTestApp()
			app.Spec.Route = route
			other := namespaceObj("other-project")
			c := crfake.NewClientBuilder().WithScheme(testScheme()).
				WithObjects(app, other, routeClaim("www.example.com", "other-project")).WithStatusSubresource(app).Build()
			r := &AppReconciler{Client: c, Scheme: testScheme(), Domain: "test.example.io"}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
			ready := func() *metav1.Condition {
				var got kipperv1.App
				require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
				assert.Equal(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, kipperv1.ConditionRouteReady), routeNameRetry(&got) > 0,
					"The controller should retry only while the host is refused.")
				return apimeta.FindStatusCondition(got.Status.Conditions, kipperv1.ConditionRouteReady)
			}

			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			cond := ready()
			require.NotNil(t, cond)
			require.Equal(t, metav1.ConditionFalse, cond.Status)

			require.NoError(t, c.Delete(ctx, other))
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			if cond := ready(); cond != nil {
				assert.NotEqual(t, metav1.ConditionFalse, cond.Status, cond.Message)
			}
			var ings networkingv1.IngressList
			require.NoError(t, c.List(ctx, &ings))
			served := false
			for _, ing := range ings.Items {
				for _, rule := range ing.Spec.Rules {
					served = served || rule.Host == "www.example.com"
				}
			}
			assert.True(t, served, "An Ingress should serve the host once it becomes available.")
		})
	}
}

func TestRouteHost_RemovingARefusedRouteEndsTheChecks(t *testing.T) {
	for name, route := range map[string]*kipperv1.AppRoute{
		"redirect host": {Host: "example.com", RedirectFrom: []string{"www.example.com"}},
		"main host":     {Host: "www.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			app := newTestApp()
			app.Spec.Route = route
			c := crfake.NewClientBuilder().WithScheme(testScheme()).
				WithObjects(app, namespaceObj("other-project"), routeClaim("www.example.com", "other-project")).WithStatusSubresource(app).Build()
			r := &AppReconciler{Client: c, Scheme: testScheme(), Domain: "test.example.io"}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)

			var got kipperv1.App
			require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
			require.Positive(t, routeNameRetry(&got))
			got.Spec.Route = nil
			require.NoError(t, c.Update(ctx, &got))
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)

			require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
			assert.Nil(t, apimeta.FindStatusCondition(got.Status.Conditions, kipperv1.ConditionRouteReady))
			assert.Zero(t, routeNameRetry(&got))
		})
	}
}
