package controllers

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

func TestResolveRedirectFromHosts_ValidationAndClaims(t *testing.T) {
	scheme := testScheme()
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		namespaceObj("other-project"),
		routeClaim("taken.example.com", "other-project"),
	).Build()
	ctx := context.Background()

	accepted, refused, err := resolveRedirectFromHosts(ctx, c, c, newTestApp(), "test.example.io", "example.com", []string{
		"WWW.Example.com.",  // canonicalised to www.example.com
		"www.example.com",   // duplicate after canonicalisation, dropped silently
		"example.com",       // the canonical host itself, dropped silently
		"not a hostname",    // malformed
		"*.example.com",     // wildcard
		"promo.kipper.run",  // gateway domain
		"taken.example.com", // owned by another live project
		"old.example.net",
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"www.example.com", "old.example.net"}, accepted)

	require.Len(t, refused, 4)
	reasons := map[string]string{}
	for _, ref := range refused {
		reasons[ref.host] = ref.reason
	}
	assert.Contains(t, reasons["not a hostname"], "not a valid hostname")
	assert.Contains(t, reasons["*.example.com"], "not a valid hostname")
	assert.Contains(t, reasons["promo.kipper.run"], "kipper.run")
	assert.Contains(t, reasons["taken.example.com"], "claimed by another project")

	// Accepted hosts hold a claim for the calling namespace.
	var claim corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: routeClaimName("www.example.com"), Namespace: routeClaimNamespace}, &claim))
	assert.Equal(t, "project-test", claim.Data["owner"])
}

func TestResolveRedirectFromHosts_RefusesOverlongHostname(t *testing.T) {
	scheme := testScheme()
	c := crfake.NewClientBuilder().WithScheme(scheme).Build()

	// Every label is valid on its own; only the combined length breaks the
	// API server's 253-character limit for an Ingress rule host.
	label := strings.Repeat("a", 63)
	overlong := strings.Join([]string{label, label, label, label}, ".") + ".example.com"
	require.Greater(t, len(overlong), 253)

	accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, newTestApp(), "test.example.io", "example.com", []string{overlong})
	require.NoError(t, err)
	assert.Empty(t, accepted)
	require.Len(t, refused, 1)
	assert.Contains(t, refused[0].reason, "not a valid hostname")
}

func TestResolveRedirectFromHosts_RefusesSiblingHosts(t *testing.T) {
	scheme := testScheme()

	sibling := &kipperv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "project-test"},
		Spec: kipperv1.AppSpec{
			Image: "shop:1", Port: 80,
			Route: &kipperv1.AppRoute{Host: "api.example.com", RedirectFrom: []string{"old.example.com"}},
		},
	}
	fnIngress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout-fn", Namespace: "project-test"},
		Spec:       networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "fn.example.com"}}},
	}
	// The app's own Ingress from the previous reconcile must not veto its
	// own alias on the next one.
	ownIngress := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-app", Namespace: "project-test",
			Labels: map[string]string{"app": "my-app", kipperLabel: kipperValue},
		},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{
			{Host: "example.com"}, {Host: "www.example.com"},
		}},
	}

	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(sibling, fnIngress, ownIngress).Build()

	accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, newTestApp(), "test.example.io", "example.com", []string{
		"api.example.com", // the sibling app's canonical host
		"old.example.com", // the sibling app's redirect alias
		"fn.example.com",  // served by an Ingress the app does not own
		"www.example.com", // the app's own alias, still free
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"www.example.com"}, accepted)
	require.Len(t, refused, 3)
	for _, ref := range refused {
		assert.Contains(t, ref.reason, "another app in this project",
			"host %q must be refused as a sibling conflict", ref.host)
	}
}

// TestResolveRedirectFromHosts_OnlyTheAppsOwnRouteIngressesAreExempt checks
// that only the app's own main, redirect, and guard Ingresses are exempt.
// Unrelated Ingresses with matching labels still block aliases, as do
// Ingresses with the app's name that another workload controls.
func TestResolveRedirectFromHosts_OnlyTheAppsOwnRouteIngressesAreExempt(t *testing.T) {
	scheme := testScheme()
	app := newTestApp()
	app.UID = "uid-my-app"

	controlledBy := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		yes := true
		return []metav1.OwnerReference{{
			APIVersion: kipperv1.GroupVersion.String(), Kind: kind, Name: name, UID: uid, Controller: &yes,
		}}
	}
	ingress := func(name, host string, owners []metav1.OwnerReference) *networkingv1.Ingress {
		return &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "project-test", OwnerReferences: owners,
				Labels: map[string]string{"app": "my-app", kipperLabel: kipperValue},
			},
			Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: host}}},
		}
	}

	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		ingress("my-app-internal-paths", "old.example.com", controlledBy("App", "my-app", app.UID)),
		ingress("my-app-public-paths", "older.example.com", nil),
		ingress("my-app.redirect-hosts", "www.example.com", controlledBy("App", "my-app", app.UID)),
		ingress("legacy-route", "legacy.example.com", nil),
		ingress("my-app", "fn.example.com", controlledBy("Function", "my-app", "uid-fn")),
	).Build()

	accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, app, "test.example.io", "example.com", []string{
		"old.example.com",    // The app controls this guard.
		"older.example.com",  // Labels identify this guard before adoption.
		"www.example.com",    // The app already redirects this host.
		"legacy.example.com", // Matching labels alone are insufficient.
		"fn.example.com",     // A Function controls this matching name.
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"old.example.com", "older.example.com", "www.example.com"}, accepted)
	refusedHosts := make([]string, 0, len(refused))
	for _, ref := range refused {
		refusedHosts = append(refusedHosts, ref.host)
		assert.Contains(t, ref.reason, "another app in this project")
	}
	assert.Equal(t, []string{"legacy.example.com", "fn.example.com"}, refusedHosts)
}

func TestResolveRedirectFromHosts_RefusesSiblingDerivedHost(t *testing.T) {
	scheme := testScheme()

	// The sibling's route has no explicit host, so it serves the derived
	// <app>.<clusterDomain> hostname — and its Ingress does not exist yet,
	// so only spec-level resolution can catch the conflict.
	sibling := &kipperv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "project-test"},
		Spec: kipperv1.AppSpec{
			Image: "shop:1", Port: 80,
			Route: &kipperv1.AppRoute{},
		},
	}

	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(sibling).Build()

	accepted, refused, err := resolveRedirectFromHosts(context.Background(), c, c, newTestApp(), "test.example.io", "example.com", []string{
		"shop.test.example.io",
	})
	require.NoError(t, err)

	assert.Empty(t, accepted)
	require.Len(t, refused, 1)
	assert.Contains(t, refused[0].reason, "another app in this project")
}

func TestReconcileIngress_RedirectFromServesAliasHost(t *testing.T) {
	scheme := testScheme()

	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{
		Host:         "example.com",
		RedirectFrom: []string{"www.example.com"},
	}

	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app).
		WithStatusSubresource(app).
		Build()

	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"},
	})
	require.NoError(t, err)

	var ingress networkingv1.Ingress
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ingress))

	require.Len(t, ingress.Spec.Rules, 1, "the app's own Ingress never answers for a redirect host")
	assert.Equal(t, "example.com", ingress.Spec.Rules[0].Host)

	require.Len(t, ingress.Spec.TLS, 2)
	assert.Equal(t, []string{"example.com"}, ingress.Spec.TLS[0].Hosts)
	assert.Equal(t, "my-app-tls", ingress.Spec.TLS[0].SecretName)
	assert.Equal(t, []string{"www.example.com"}, ingress.Spec.TLS[1].Hosts)
	assert.Equal(t, aliasTLSSecretName("my-app", "www.example.com"), ingress.Spec.TLS[1].SecretName,
		"each alias gets its own cert so a missing DNS record cannot block the canonical host's issuance")
	assert.NotEqual(t, ingress.Spec.TLS[0].SecretName, ingress.Spec.TLS[1].SecretName)

	assert.Equal(t, "letsencrypt-prod", ingress.Annotations["cert-manager.io/cluster-issuer"])
	assert.NotContains(t, ingress.Annotations[routerMiddlewaresAnnotation], "-redirect-")

	redirects := redirectHostsIngress(t, fakeClient)
	require.Len(t, redirects.Spec.Rules, 1)
	assert.Equal(t, "www.example.com", redirects.Spec.Rules[0].Host)
	assert.Equal(t, "/", redirects.Spec.Rules[0].HTTP.Paths[0].Path)
	assert.Equal(t, "my-app", redirects.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name)
	assert.Equal(t, ingress.Spec.TLS[1:], redirects.Spec.TLS)
	assert.NotContains(t, redirects.Annotations, "cert-manager.io/cluster-issuer", "one Ingress requests each certificate")
	assert.NotContains(t, redirects.Annotations, routerPriorityAnnotation, "a certificate challenge wins with its longer rule")
	chain := strings.Split(redirects.Annotations[routerMiddlewaresAnnotation], ",")
	require.Len(t, chain, 3)
	assert.Equal(t, "project-test-my-app-security-max-age@kubernetescrd", chain[0])
	assert.Equal(t, "traefik-rate-limit@kubernetescrd", chain[1], "redirect traffic is metered")

	mw := getMiddleware(t, fakeClient, strings.TrimSuffix(strings.TrimPrefix(chain[2], "project-test-"), "@kubernetescrd"))
	regex, _, err := unstructured.NestedString(mw.Object, "spec", "redirectRegex", "regex")
	require.NoError(t, err)
	assert.Equal(t, "^https?://[^/]+/?(.*)", regex)
	replacement, _, err := unstructured.NestedString(mw.Object, "spec", "redirectRegex", "replacement")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/${1}", replacement)
	permanent, _, err := unstructured.NestedBool(mw.Object, "spec", "redirectRegex", "permanent")
	require.NoError(t, err)
	assert.True(t, permanent)

	var claim corev1.ConfigMap
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: routeClaimName("www.example.com"), Namespace: routeClaimNamespace}, &claim))
	assert.Equal(t, "project-test", claim.Data["owner"])
}

func TestReconcileIngress_RefusedRedirectFromDegradesRoute(t *testing.T) {
	scheme := testScheme()

	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{
		Host:         "example.com",
		RedirectFrom: []string{"www.example.com", "promo.kipper.run"},
	}

	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app, namespaceObj("other-project"), routeClaim("www.example.com", "other-project")).
		WithStatusSubresource(app).
		Build()

	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"},
	})
	require.NoError(t, err)

	// The canonical host keeps serving; the refused aliases get no rule.
	var ingress networkingv1.Ingress
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ingress))
	require.Len(t, ingress.Spec.Rules, 1)
	assert.Equal(t, "example.com", ingress.Spec.Rules[0].Host)
	assert.NotContains(t, ingress.Annotations["traefik.ingress.kubernetes.io/router.middlewares"], "redirect-from")

	err = fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: "project-test"}, &ingress)
	assert.True(t, errors.IsNotFound(err), "a refused alias must not be served")

	var updated kipperv1.App
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &updated))
	cond := apimeta.FindStatusCondition(updated.Status.Conditions, kipperv1.ConditionRouteReady)
	require.NotNil(t, cond, "refused aliases must be surfaced on the route condition")
	assert.Equal(t, "RedirectHostUnavailable", cond.Reason)
	assert.Contains(t, cond.Message, "www.example.com")
	assert.Contains(t, cond.Message, "promo.kipper.run")
}

// TestReconcileIngress_ARepeatedRefusalKeepsItsTransitionTime verifies that
// observing the same refusal again leaves status unchanged. A new transition
// time on each pass would change status and enqueue another pass.
func TestReconcileIngress_ARepeatedRefusalKeepsItsTransitionTime(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme()

	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{Host: "example.com", RedirectFrom: []string{"www.example.com"}}
	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app, namespaceObj("other-project"), routeClaim("www.example.com", "other-project")).
		WithStatusSubresource(app).
		Build()
	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var first kipperv1.App
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &first))
	firstSeen := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	apimeta.FindStatusCondition(first.Status.Conditions, kipperv1.ConditionRouteReady).LastTransitionTime = firstSeen
	require.NoError(t, fakeClient.Status().Update(ctx, &first))
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &first))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var second kipperv1.App
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &second))
	cond := apimeta.FindStatusCondition(second.Status.Conditions, kipperv1.ConditionRouteReady)
	require.NotNil(t, cond)
	assert.Equal(t, "RedirectHostUnavailable", cond.Reason)
	assert.True(t, firstSeen.Equal(&cond.LastTransitionTime), "the refusal first appeared at %s, got %s", firstSeen, cond.LastTransitionTime)
	assert.True(t, equality.Semantic.DeepEqual(first.Status, second.Status), "an unchanged refusal leaves the status as it was")
}

func TestReconcileIngress_RedirectFromWithGatewayPrimaryHost(t *testing.T) {
	scheme := testScheme()

	app := newTestApp()
	// No explicit host: the primary host derives to a *.kipper.run
	// subdomain fronted by the gateway.
	app.Spec.Route = &kipperv1.AppRoute{RedirectFrom: []string{"example.org"}}

	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app).
		WithStatusSubresource(app).
		Build()

	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"},
	})
	require.NoError(t, err)

	var ingress networkingv1.Ingress
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ingress))

	assert.Equal(t, "letsencrypt-prod", ingress.Annotations["cert-manager.io/cluster-issuer"],
		"the alias cert needs cert-manager even though the primary host is gateway-fronted")

	require.Len(t, ingress.Spec.TLS, 2)
	assert.Empty(t, ingress.Spec.TLS[0].SecretName, "no cert is requested for the gateway-fronted host")
	assert.Equal(t, aliasTLSSecretName("my-app", "example.org"), ingress.Spec.TLS[1].SecretName)

	require.Len(t, ingress.Spec.Rules, 1)
	assert.Equal(t, "example.org", redirectHostsIngress(t, fakeClient).Spec.Rules[0].Host)
}

func TestReconcileIngress_RedirectFromRemovalCleansUp(t *testing.T) {
	scheme := testScheme()

	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{
		Host:         "example.com",
		RedirectFrom: []string{"www.example.com"},
	}

	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app).
		WithStatusSubresource(app).
		Build()

	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}

	_, err := reconciler.Reconcile(context.Background(), req)
	require.NoError(t, err)
	redirectHostsIngress(t, fakeClient)
	require.Len(t, redirectFromMiddlewares(t, fakeClient), 1)

	var current kipperv1.App
	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &current))
	current.Spec.Route.RedirectFrom = nil
	require.NoError(t, fakeClient.Update(context.Background(), &current))

	_, err = reconciler.Reconcile(context.Background(), req)
	require.NoError(t, err)
	var ingress networkingv1.Ingress
	err = fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: "project-test"}, &ingress)
	assert.True(t, errors.IsNotFound(err), "removing the alias must delete its Ingress")

	// Deleting the Ingress queues another pass.
	_, err = reconciler.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, redirectFromMiddlewares(t, fakeClient))

	require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ingress))
	require.Len(t, ingress.Spec.Rules, 1)
	require.Len(t, ingress.Spec.TLS, 1)
	assert.NotContains(t, ingress.Annotations["traefik.ingress.kubernetes.io/router.middlewares"], "redirect-from")
}

func TestReconcileIngress_RemovingTheRouteRemovesItsRedirects(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme()
	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{Host: "example.com", RedirectFrom: []string{"www.example.com"}}
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
	reconciler := &AppReconciler{Client: c, Scheme: scheme, Domain: "test.kipper.run"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	redirectHostsIngress(t, c)

	var current kipperv1.App
	require.NoError(t, c.Get(ctx, req.NamespacedName, &current))
	current.Spec.Route = nil
	require.NoError(t, c.Update(ctx, &current))
	for range 2 {
		_, err = reconciler.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var left networkingv1.IngressList
	require.NoError(t, c.List(ctx, &left))
	assert.Empty(t, left.Items)
	assert.Empty(t, redirectFromMiddlewares(t, c))
}

// TestReconcileIngress_CanonicalHostBecomesAliasUnderRouteGuard moves the route
// from www.example.com to example.com and keeps the old host as a redirect.
// The guard still serves the old host on the first pass, so treating it as
// another app's Ingress would incorrectly block the alias.
func TestReconcileIngress_CanonicalHostBecomesAliasUnderRouteGuard(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme()

	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{Host: "www.example.com"}
	fakeClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(app, routeGuardOn()).
		WithStatusSubresource(app).
		Build()
	reconciler := &AppReconciler{Client: fakeClient, Scheme: scheme, Domain: "test.kipper.run"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}
	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var guard networkingv1.Ingress
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: InternalPathsIngressName("my-app"), Namespace: "project-test"}, &guard))
	require.Equal(t, "www.example.com", guard.Spec.Rules[0].Host, "the guard starts on the old canonical host")

	var current kipperv1.App
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &current))
	current.Spec.Route = &kipperv1.AppRoute{Host: "example.com", RedirectFrom: []string{"www.example.com"}}
	require.NoError(t, fakeClient.Update(ctx, &current))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)

	var ingress networkingv1.Ingress
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &ingress))
	require.Len(t, ingress.Spec.Rules, 1)
	assert.Equal(t, "example.com", ingress.Spec.Rules[0].Host)
	assert.Equal(t, "www.example.com", redirectHostsIngress(t, fakeClient).Spec.Rules[0].Host, "the old host is a redirect on the first pass")

	var updated kipperv1.App
	require.NoError(t, fakeClient.Get(ctx, req.NamespacedName, &updated))
	if cond := apimeta.FindStatusCondition(updated.Status.Conditions, kipperv1.ConditionRouteReady); cond != nil {
		assert.NotEqual(t, "RedirectHostUnavailable", cond.Reason, cond.Message)
	}
}

func redirectHostsIngress(t *testing.T, c client.Client) *networkingv1.Ingress {
	t.Helper()
	var ing networkingv1.Ingress
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: "project-test"}, &ing))
	return &ing
}

func redirectFromMiddlewares(t *testing.T, c client.Client) []unstructured.Unstructured {
	t.Helper()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(middlewareGVK.GroupVersion().WithKind("MiddlewareList"))
	require.NoError(t, c.List(context.Background(), &list, client.MatchingLabels{"kipper.run/middleware-type": "redirect-from"}))
	return slices.DeleteFunc(list.Items, func(mw unstructured.Unstructured) bool {
		return !strings.HasPrefix(mw.GetName(), "my-app-redirect-")
	})
}

// hostSpellings generates variants that the test treats as the same host,
// including whitespace and U+0130 cases for HTTP/2 or absolute request
// targets.
func hostSpellings(host string) []string {
	return []string{
		host, strings.ToUpper(host), host + ".", host + ":443", host + ":", host + ".:443", "[" + host + "]:443",
		" " + host, host + "\t", host + " :443", "\u00a0" + host, host + "\u00a0", host + "\u0085", host + "\u2003:443", host + "\u3000",
		strings.ReplaceAll(host, "i", "\u0130"),
	}
}

// matchedHost models how Traefik normalizes a host for a Host rule.
func matchedHost(host string) string {
	host = strings.TrimSpace(host)
	if at := strings.LastIndex(host, ":"); at >= 0 {
		host = host[:at]
	}
	return strings.TrimSuffix(strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]"), ".")
}

// reachesTheApp checks whether a request can pass the host and redirect rules.
// It ignores path denials so they cannot mask a missed redirect.
func reachesTheApp(t *testing.T, c client.Client, hostHeader, path string) bool {
	t.Helper()
	var ingresses networkingv1.IngressList
	require.NoError(t, c.List(context.Background(), &ingresses, client.InNamespace("project-test")))
	for i := range ingresses.Items {
		ing := &ingresses.Items[i]
		if ing.Name == InternalPathsIngressName("my-app") {
			continue
		}
		for _, rule := range ing.Spec.Rules {
			if rule.Host != matchedHost(hostHeader) {
				continue
			}
			for _, p := range rule.HTTP.Paths {
				if (p.Path == path || p.Path == "/" && *p.PathType == networkingv1.PathTypePrefix) &&
					passesTheRedirects(t, c, ing, hostHeader, path) {
					return true
				}
			}
		}
	}
	return false
}

// passesTheRedirects models Traefik's redirect chain. A redirect that leaves
// the URL unchanged lets the request continue.
func passesTheRedirects(t *testing.T, c client.Client, ing *networkingv1.Ingress, hostHeader, path string) bool {
	t.Helper()
	url := "https://" + hostHeader + path
	for _, ref := range strings.Split(ing.Annotations[routerMiddlewaresAnnotation], ",") {
		if !strings.Contains(ref, "-redirect-") {
			continue
		}
		mw := middlewareStub("")
		name := strings.TrimSuffix(strings.TrimPrefix(ref, ing.Namespace+"-"), "@kubernetescrd")
		err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ing.Namespace}, mw)
		if errors.IsNotFound(err) {
			return false // Traefik drops routers with missing middleware.
		}
		require.NoError(t, err)
		redirect, _, err := unstructured.NestedMap(mw.Object, "spec", "redirectRegex")
		require.NoError(t, err)
		if regexp.MustCompile(redirect["regex"].(string)).ReplaceAllString(url, redirect["replacement"].(string)) != url {
			return false
		}
	}
	return true
}

func TestRedirectFrom_EverySpellingOfTheHostRedirects(t *testing.T) {
	ctx := context.Background()
	app := newTestApp()
	app.Spec.Route = &kipperv1.AppRoute{
		Host: "www.example.com", RedirectFrom: []string{"info.example.com", "old.example.com"},
		Closed: true, PublicPaths: []string{"/health"},
	}
	scheme := testScheme()
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
	r := &AppReconciler{Client: c, Scheme: scheme, Domain: "apps.example.io"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}})
	require.NoError(t, err)

	for _, alias := range app.Spec.Route.RedirectFrom {
		for _, spelling := range hostSpellings(alias) {
			require.Equal(t, alias, matchedHost(spelling))
			assert.False(t, reachesTheApp(t, c, spelling, "/private"), "Host: %q", spelling)
			assert.False(t, reachesTheApp(t, c, spelling, "/health"), "Host: %q", spelling)
		}
	}
	for _, spelling := range hostSpellings("www.example.com") {
		assert.True(t, reachesTheApp(t, c, spelling, "/health"), "Host: %q", spelling)
	}
}

func TestRedirectFrom_AHostChangeNeverServesTheAppOnARedirectHost(t *testing.T) {
	for name, change := range map[string]func(*kipperv1.AppRoute){
		"the hosts are swapped": func(route *kipperv1.AppRoute) {
			route.Host, route.RedirectFrom = "www.example.com", []string{"shop.example.com"}
		},
		"the redirect host is another": func(route *kipperv1.AppRoute) { route.RedirectFrom = []string{"new.example.com"} },
		"another redirect moved ahead": func(route *kipperv1.AppRoute) { route.RedirectFrom = []string{"a.example.com", "www.example.com"} },
		"the redirect host is gone":    func(route *kipperv1.AppRoute) { route.RedirectFrom = nil },
		"the headers are turned off":   func(route *kipperv1.AppRoute) { route.NoSecurityHeaders = true },
		"nothing but an upgrade":       func(*kipperv1.AppRoute) {},
	} {
		for _, upgrade := range []bool{true, false} {
			if !upgrade && name == "nothing but an upgrade" {
				continue
			}
			t.Run(fmt.Sprintf("%s, upgrade %t", name, upgrade), func(t *testing.T) {
				ctx := context.Background()
				key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
				app := newTestApp()
				app.UID = "uid-my-app"
				app.Spec.Route = &kipperv1.AppRoute{
					Host: "shop.example.com", RedirectFrom: []string{"www.example.com"},
					Closed: true, PublicPaths: []string{"/health"},
				}
				scheme := testScheme()
				server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
				r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				if upgrade {
					redirectOnTheMainIngress(t, server)
				}

				hosts := []string{"shop.example.com", "www.example.com", "new.example.com", "a.example.com"}
				assertRedirects := func(when string) {
					for _, host := range hosts {
						assert.False(t, reachesTheApp(t, server, host, "/private"), "%s: %s", when, host)
					}
				}
				usedMiddlewares := func() string {
					var ingresses networkingv1.IngressList
					require.NoError(t, server.List(ctx, &ingresses))
					var used []string
					for _, ing := range ingresses.Items {
						used = append(used, ing.Annotations[routerMiddlewaresAnnotation])
					}
					return strings.Join(used, ",")
				}

				rejectWrites := true
				atStart := usedMiddlewares()
				r.Client = interceptor.NewClient(server, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, isIngress := obj.(*networkingv1.Ingress); isIngress {
							assertRedirects("while an Ingress is written")
							if rejectWrites {
								return errors.NewConflict(networkingv1.Resource("ingresses"), obj.GetName(), nil)
							}
						}
						return c.Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if strings.Contains(obj.GetName(), "-redirect-from-") || strings.Contains(obj.GetName(), "-redirect-to-") {
							assert.NotContains(t, atStart, obj.GetName()+"@", "an Ingress still used it when this pass began")
						}
						return c.Delete(ctx, obj, opts...)
					},
				})
				var current kipperv1.App
				require.NoError(t, server.Get(ctx, key, &current))
				change(current.Spec.Route)
				require.NoError(t, server.Update(ctx, &current))

				_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				assertRedirects("after a rejected write")

				rejectWrites = false
				for range 2 {
					atStart = usedMiddlewares()
					_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
					require.NoError(t, err)
					assertRedirects("after the change")
				}
				var main networkingv1.Ingress
				require.NoError(t, server.Get(ctx, key, &main))
				assert.Len(t, main.Spec.Rules, 1)
				for _, alias := range current.Spec.Route.RedirectFrom {
					for _, spelling := range hostSpellings(alias) {
						assert.False(t, reachesTheApp(t, server, spelling, "/private"), "Host: %q", spelling)
					}
				}
				left := redirectFromMiddlewares(t, server)
				if len(current.Spec.Route.RedirectFrom) == 0 {
					assert.Empty(t, left)
					return
				}
				require.Len(t, left, 1)
				assert.Contains(t, redirectHostsIngress(t, server).Annotations[routerMiddlewaresAnnotation], left[0].GetName()+"@")
			})
		}
	}
}

// If writing the redirect Ingress fails, removing aliases from the main
// Ingress keeps them from serving the app, even if they temporarily stop
// responding.
func TestRedirectFrom_AFailedRedirectWriteDoesNotHoldUpTheRoute(t *testing.T) {
	for name, rejected := range map[string]string{
		"the Ingress is rejected":    "my-app.redirect-hosts",
		"its middleware is rejected": "my-app-redirect-to-",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
			app := newTestApp()
			app.UID = "uid-my-app"
			app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com", RedirectFrom: []string{"info.example.com"}, InternalPaths: []string{"/private"}}
			scheme := testScheme()
			server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app, namespaceObj("project-test")).WithStatusSubresource(app).Build()
			r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			redirectOnTheMainIngress(t, server)

			r.Client = interceptor.NewClient(server, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if strings.HasPrefix(obj.GetName(), rejected) {
						return errors.NewForbidden(networkingv1.Resource("ingresses"), obj.GetName(), nil)
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.Error(t, err, "the redirect is still missing")

			assert.True(t, reachesTheApp(t, server, "shop.example.com", "/"))
			for _, spelling := range hostSpellings("info.example.com") {
				assert.False(t, reachesTheApp(t, server, spelling, "/private"), "Host: %q", spelling)
			}

			r.Client = server
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Equal(t, "info.example.com", redirectHostsIngress(t, server).Spec.Rules[0].Host)
		})
	}
}

// During an upgrade, route name checks wait for the old console-api instance
// to exit.
func TestRedirectFrom_AnUpgradeKeepsTheRedirectHostsUp(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
	app := newTestApp()
	app.UID = "uid-my-app"
	app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com", RedirectFrom: []string{"info.example.com"}, InternalPaths: []string{"/private"}}
	scheme := testScheme()
	server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app, namespaceObj("project-test")).WithStatusSubresource(app).Build()
	r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	redirectOnTheMainIngress(t, server)

	assertServed := func(when string) {
		var ingresses networkingv1.IngressList
		require.NoError(t, server.List(ctx, &ingresses))
		assert.True(t, slices.ContainsFunc(ingresses.Items, func(ing networkingv1.Ingress) bool {
			return slices.ContainsFunc(ing.Spec.Rules, func(rule networkingv1.IngressRule) bool { return rule.Host == "info.example.com" })
		}), when)
	}
	r.RouteNames = NewRouteNameGate()
	r.Client = interceptor.NewClient(server, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			err := c.Update(ctx, obj, opts...)
			assertServed("after the update of " + obj.GetName())
			return err
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			err := c.Delete(ctx, obj, opts...)
			assertServed("after the deletion of " + obj.GetName())
			return err
		},
	})
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)

	assert.Equal(t, "info.example.com", redirectHostsIngress(t, server).Spec.Rules[0].Host)
	for _, spelling := range hostSpellings("info.example.com") {
		assert.False(t, reachesTheApp(t, server, spelling, "/"), "Host: %q", spelling)
	}
}

// Creating a redirect Ingress without the app's main Ingress would republish a
// route name before validation.
func TestRedirectFrom_UncheckedRouteNamesNeedTheAppsLiveIngress(t *testing.T) {
	for name, foreign := range map[string]bool{"it is gone": false, "it belongs to something else": true} {
		t.Run(name, func(t *testing.T) {
			ctx := withRouteUpdateOnly(context.Background())
			key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
			app := newTestApp()
			app.UID = "uid-my-app"
			app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com"}
			scheme := testScheme()
			server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).Build()
			r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
			require.NoError(t, r.reconcileIngress(context.Background(), app))
			var cached networkingv1.Ingress
			require.NoError(t, server.Get(ctx, key, &cached))
			live := cached.DeepCopy()
			if foreign {
				live.OwnerReferences[0].UID = "uid-other"
				require.NoError(t, server.Update(ctx, live))
			} else {
				require.NoError(t, server.Delete(ctx, live))
			}
			r.APIReader = server
			r.Client = interceptor.NewClient(server, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if ing, isIngress := obj.(*networkingv1.Ingress); isIngress && k == key {
						cached.DeepCopyInto(ing)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})

			app.Spec.Route.RedirectFrom = []string{"info.example.com"}
			require.Error(t, r.reconcileIngress(ctx, app))

			assert.False(t, ingressExists(t, server, "project-test", "my-app.redirect-hosts"))
		})
	}
}

// The API server rejects these Ingress hosts. Each could redirect a request to
// its original URL, letting it reach the app.
func TestRedirectFrom_AnInvalidRouteHostGetsNoRedirects(t *testing.T) {
	for _, host := range []string{"shop.example.com:443", "shop.example.com${2}"} {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, existing route %t", host, existing), func(t *testing.T) {
				ctx := context.Background()
				key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
				app := newTestApp()
				app.UID = "uid-my-app"
				app.Spec.Route = &kipperv1.AppRoute{
					Host: host, RedirectFrom: []string{"shop.example.com"}, Closed: true, PublicPaths: []string{"/health"},
				}
				if existing {
					app.Spec.Route.Host = "www.example.com"
				}
				scheme := testScheme()
				server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
				r := &AppReconciler{Scheme: scheme, Domain: "apps.example.io", Client: interceptor.NewClient(server, interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if ing, isIngress := obj.(*networkingv1.Ingress); isIngress && ing.Spec.Rules[0].Host == host {
							return errors.NewBadRequest("invalid host")
						}
						return c.Create(ctx, obj, opts...)
					},
				})}
				if existing {
					_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
					require.NoError(t, err)
					var current kipperv1.App
					require.NoError(t, server.Get(ctx, key, &current))
					current.Spec.Route.Host = host
					require.NoError(t, server.Update(ctx, &current))
				}
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.Error(t, err)

				assert.False(t, reachesTheApp(t, server, "shop.example.com:443", "/private"))
				assert.False(t, reachesTheApp(t, server, "shop.example.com", "/private"))
				var redirects networkingv1.Ingress
				err = server.Get(ctx, types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: key.Namespace}, &redirects)
				assert.True(t, errors.IsNotFound(err), "nothing redirects to a host without a route")
			})
		}
	}
}

// The route must still close if middleware cleanup fails. If the redirect
// Ingress is rejected, retaining its middleware avoids repeated deletion and
// recreation.
func TestRedirectFrom_ASweepNeverHoldsUpTheRoute(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
	app := newTestApp()
	app.UID = "uid-my-app"
	app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com", RedirectFrom: []string{"info.example.com"}}
	scheme := testScheme()
	server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
	r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
	reconcile := func() error {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		return err
	}
	require.NoError(t, reconcile())
	redirectOnTheMainIngress(t, server)
	require.NoError(t, reconcile())
	require.Len(t, redirectFromMiddlewares(t, server), 2, "the old redirect goes on a later pass")

	refused := func(obj client.Object) error {
		return errors.NewForbidden(networkingv1.Resource(obj.GetName()), obj.GetName(), nil)
	}
	r.Client = interceptor.NewClient(server, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetName() == "my-app-redirect-from-0" {
				return refused(obj)
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	var current kipperv1.App
	require.NoError(t, server.Get(ctx, key, &current))
	current.Spec.Route.Closed, current.Spec.Route.PublicPaths = true, []string{"/health"}
	require.NoError(t, server.Update(ctx, &current))
	require.NoError(t, reconcile(), "an unused middleware does no harm")
	assert.True(t, reachesTheApp(t, server, "shop.example.com", "/health"))
	assert.False(t, reachesTheApp(t, server, "shop.example.com", "/private"))

	require.NoError(t, server.Delete(ctx, redirectHostsIngress(t, server)))
	writes := 0
	r.Client = interceptor.NewClient(server, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == "my-app.redirect-hosts" {
				return refused(obj)
			}
			if strings.HasPrefix(obj.GetName(), "my-app-redirect-") {
				writes++
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	for range 3 {
		require.Error(t, reconcile())
	}
	assert.Zero(t, writes, "the middleware is still there")
}

func TestRedirectFrom_ASiblingAppCannotTakeTheIngressName(t *testing.T) {
	ctx := context.Background()
	app, sibling := newTestApp(), newTestApp()
	app.UID, sibling.UID = "uid-my-app", "uid-sibling"
	app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com", RedirectFrom: []string{"www.example.com"}}
	sibling.Name = "my-app-redirect-hosts"
	sibling.Spec.Route = &kipperv1.AppRoute{Host: "other.example.com"}
	scheme := testScheme()
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app, sibling).Build()
	r := &AppReconciler{Client: c, Scheme: scheme, Domain: "apps.example.io"}

	require.NoError(t, r.reconcileIngress(ctx, sibling))
	require.NoError(t, r.reconcileIngress(ctx, app))
	assert.Equal(t, "www.example.com", redirectHostsIngress(t, c).Spec.Rules[0].Host)
}

// The deny Ingress protects one host at a time, so it must stay on the old
// host until the main Ingress stops serving it.
func TestRedirectFrom_ASwapNeverPublishesTheOldHostWithoutItsGuard(t *testing.T) {
	for _, upgrade := range []bool{true, false} {
		t.Run(fmt.Sprintf("upgrade %t", upgrade), func(t *testing.T) {
			hosts := []string{"shop.example.com", "www.example.com"}
			ctx := context.Background()
			key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
			app := newTestApp()
			app.UID = "uid-my-app"
			app.Spec.Route = &kipperv1.AppRoute{
				Host: hosts[0], RedirectFrom: []string{hosts[1]},
				InternalPaths: []string{"/private"}, PublicPaths: []string{"/private/health"},
			}
			scheme := testScheme()
			server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
			r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			if upgrade {
				redirectOnTheMainIngress(t, server)
			}

			assertGuarded := func(when string) {
				var deny networkingv1.Ingress
				require.NoError(t, client.IgnoreNotFound(server.Get(ctx, types.NamespacedName{Name: InternalPathsIngressName("my-app"), Namespace: key.Namespace}, &deny)))
				for _, host := range hosts {
					denied := len(deny.Spec.Rules) > 0 && deny.Spec.Rules[0].Host == host
					assert.True(t, denied || !reachesTheApp(t, server, host, "/private"), "%s: %s", when, host)
				}
				var redirects networkingv1.Ingress
				require.NoError(t, client.IgnoreNotFound(server.Get(ctx, types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: key.Namespace}, &redirects)))
				for _, rule := range redirects.Spec.Rules {
					assert.False(t, reachesTheApp(t, server, rule.Host, "/private/health"), "%s: %s is a redirect host", when, rule.Host)
				}
			}
			assertGuarded("before the change")

			reject := true
			write := func(obj client.Object, apply func() error) error {
				if _, isIngress := obj.(*networkingv1.Ingress); !isIngress {
					return apply()
				}
				if obj.GetName() == "my-app" && reject {
					return errors.NewForbidden(networkingv1.Resource("ingresses"), obj.GetName(), nil)
				}
				err := apply()
				assertGuarded("after the write of " + obj.GetName())
				return err
			}
			r.Client = interceptor.NewClient(server, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return write(obj, func() error { return c.Create(ctx, obj, opts...) })
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return write(obj, func() error { return c.Update(ctx, obj, opts...) })
				},
			})
			var current kipperv1.App
			require.NoError(t, server.Get(ctx, key, &current))
			current.Spec.Route.Host, current.Spec.Route.RedirectFrom = hosts[1], []string{hosts[0]}
			require.NoError(t, server.Update(ctx, &current))

			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.Error(t, err)
			assertGuarded("after a rejected write")

			reject = false
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			assertGuarded("after the change")
			assert.True(t, reachesTheApp(t, server, hosts[1], "/"))
			assert.True(t, reachesTheApp(t, server, hosts[1], "/private/health"))
			assert.False(t, reachesTheApp(t, server, hosts[0], "/"))
		})
	}
}

func TestRedirectFrom_TheGuardStaysUntilTheOldRouteIsGone(t *testing.T) {
	for name, tc := range map[string]struct {
		staleCache, finalizer, gateClosed, refused, exceptions bool
	}{
		"the cache has not seen the main Ingress":        {staleCache: true},
		"the same while route names are not checked yet": {staleCache: true, gateClosed: true},
		"a finalizer holds the main Ingress":             {finalizer: true},
		"a finalizer while names are not checked yet":    {finalizer: true, gateClosed: true},
		"the new host is refused, with a stale cache":    {staleCache: true, refused: true},
		"the new host is refused, with a finalizer":      {finalizer: true, refused: true},
		"a finalizer holds the public exceptions":        {finalizer: true, exceptions: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
			app := newTestApp()
			app.UID = "uid-my-app"
			app.Spec.Route = &kipperv1.AppRoute{Host: "shop.example.com", RedirectFrom: []string{"www.example.com"}, InternalPaths: []string{"/private"}, PublicPaths: []string{"/private/health"}}
			scheme := testScheme()
			server := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithStatusSubresource(app).Build()
			r := &AppReconciler{Client: server, Scheme: scheme, Domain: "apps.example.io"}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			held := key
			if tc.exceptions {
				held.Name = PublicPathsIngressName("my-app")
			}
			var main networkingv1.Ingress
			require.NoError(t, server.Get(ctx, held, &main))
			if tc.finalizer {
				main.Finalizers = []string{"example.com/hold"}
				require.NoError(t, server.Update(ctx, &main))
			}

			r.APIReader = server
			r.Client = interceptor.NewClient(server, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isIngress := obj.(*networkingv1.Ingress); isIngress && k == key && tc.staleCache {
						return errors.NewNotFound(networkingv1.Resource("ingresses"), k.Name)
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			var current kipperv1.App
			require.NoError(t, server.Get(ctx, key, &current))
			current.Spec.Route.Host, current.Spec.Route.RedirectFrom = "www.example.com", []string{"shop.example.com"}
			if tc.gateClosed {
				ctx = withRouteUpdateOnly(ctx)
			}
			if tc.refused {
				require.NoError(t, server.Create(ctx, namespaceObj("other-project")))
				require.NoError(t, server.Create(ctx, routeClaim("taken.example.com", "other-project")))
				current.Spec.Route.Host = "taken.example.com"
			}
			_ = r.reconcileIngress(ctx, &current)
			if tc.exceptions {
				assert.False(t, reachesTheApp(t, server, "www.example.com", "/"), "the new host waits for them to go")
			}

			err = server.Get(ctx, held, &main)
			if errors.IsNotFound(err) || main.Spec.Rules[0].Host == "www.example.com" {
				return
			}
			require.NoError(t, err)
			var deny networkingv1.Ingress
			require.NoError(t, server.Get(ctx, types.NamespacedName{Name: InternalPathsIngressName("my-app"), Namespace: key.Namespace}, &deny))
			assert.Equal(t, "shop.example.com", deny.Spec.Rules[0].Host, "the old route is still published")
		})
	}
}

// redirectOnTheMainIngress recreates the layout from v0.48.0 and earlier. The
// main Ingress served the app's only redirect host with a regex that matched
// just one spelling.
func redirectOnTheMainIngress(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	var redirects, main networkingv1.Ingress
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "my-app.redirect-hosts", Namespace: "project-test"}, &redirects))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &main))
	list := redirectFromMiddlewares(t, c)
	require.Len(t, list, 1)
	indexed := list[0].DeepCopy()
	indexed.SetName("my-app-redirect-from-0")
	indexed.SetResourceVersion("")
	require.NoError(t, unstructured.SetNestedField(indexed.Object,
		"^https?://"+regexp.QuoteMeta(redirects.Spec.Rules[0].Host)+"/(.*)", "spec", "redirectRegex", "regex"))
	require.NoError(t, c.Create(ctx, indexed))
	main.Spec.Rules = append(main.Spec.Rules, redirects.Spec.Rules...)
	main.Annotations[routerMiddlewaresAnnotation] += ",project-test-my-app-redirect-from-0@kubernetescrd"
	require.NoError(t, c.Update(ctx, &main))
	require.NoError(t, c.Delete(ctx, &redirects))
	require.NoError(t, c.Delete(ctx, &list[0]))
}
