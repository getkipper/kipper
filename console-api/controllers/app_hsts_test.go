package controllers

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

const hstsClusterDomain = "apps.example.io"

type hstsHarness struct {
	t *testing.T
	c crclient.Client
	r *AppReconciler
}

func newHSTSHarness(t *testing.T, domain string, route *kipperv1.AppRoute, more ...crclient.Object) *hstsHarness {
	t.Helper()
	scheme := testScheme()
	app := newTestApp()
	app.UID = types.UID("uid-my-app")
	app.Spec.Route = route
	c := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(append(more, app)...).WithStatusSubresource(app).Build()
	return &hstsHarness{t: t, c: c, r: &AppReconciler{Client: c, Scheme: scheme, Domain: domain}}
}

func (h *hstsHarness) reconcile() {
	h.t.Helper()
	_, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}})
	require.NoError(h.t, err)
}

func (h *hstsHarness) setRoute(change func(*kipperv1.App)) {
	h.t.Helper()
	var app kipperv1.App
	require.NoError(h.t, h.c.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))
	change(&app)
	require.NoError(h.t, h.c.Update(context.Background(), &app))
}

func (h *hstsHarness) ingress(name string) *networkingv1.Ingress {
	h.t.Helper()
	var ing networkingv1.Ingress
	err := h.c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "project-test"}, &ing)
	if errors.IsNotFound(err) {
		return nil
	}
	require.NoError(h.t, err)
	return &ing
}

func (h *hstsHarness) middlewareExists(name string) bool {
	h.t.Helper()
	err := h.c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "project-test"}, middlewareStub(name))
	if errors.IsNotFound(err) {
		return false
	}
	require.NoError(h.t, err)
	return true
}

// chain returns the middleware references for the host's root path.
func (h *hstsHarness) chain(host string) []string {
	h.t.Helper()
	var list networkingv1.IngressList
	require.NoError(h.t, h.c.List(context.Background(), &list, crclient.InNamespace("project-test")))
	var chains []string
	for _, ing := range list.Items {
		if ing.Annotations[routerPriorityAnnotation] != "" {
			continue // The guards in these tests cover only non-root paths.
		}
		for _, rule := range ing.Spec.Rules {
			if rule.Host == host && rule.HTTP.Paths[0].Path == "/" {
				chains = append(chains, ing.Annotations[routerMiddlewaresAnnotation])
			}
		}
	}
	require.Len(h.t, chains, 1, "one router answers for %s", host)
	return strings.Split(chains[0], ",")
}

// headers returns the security middleware settings for the host's root path.
func (h *hstsHarness) headers(host string) map[string]any {
	h.t.Helper()
	for _, ref := range h.chain(host) {
		if strings.HasPrefix(ref, "project-test-my-app-security") {
			name := strings.TrimSuffix(strings.TrimPrefix(ref, "project-test-"), "@kubernetescrd")
			spec := middleware(h.t, h.c, "project-test", name).Object["spec"].(map[string]any)
			return spec["headers"].(map[string]any)
		}
	}
	h.t.Fatalf("%s is served without security headers", host)
	return nil
}

func (h *hstsHarness) assertWholeDomain(host string) {
	h.t.Helper()
	got := h.headers(host)
	assert.EqualValues(h.t, 31536000, got["stsSeconds"], host)
	assert.Equal(h.t, true, got["stsIncludeSubdomains"], host)
	assert.Equal(h.t, true, got["stsPreload"], host)
	h.assertOtherHeaders(host, got)
}

func (h *hstsHarness) assertMaxAgeOnly(host string) {
	h.t.Helper()
	got := h.headers(host)
	assert.EqualValues(h.t, 31536000, got["stsSeconds"], host)
	assert.NotContains(h.t, got, "stsIncludeSubdomains", host)
	assert.NotContains(h.t, got, "stsPreload", host)
	h.assertOtherHeaders(host, got)
}

func (h *hstsHarness) assertOtherHeaders(host string, got map[string]any) {
	h.t.Helper()
	others := map[string]any{}
	for k, v := range got {
		if !strings.HasPrefix(k, "sts") {
			others[k] = v
		}
	}
	assert.Equal(h.t, map[string]any{
		"frameDeny":               true,
		"contentTypeNosniff":      true,
		"browserXssFilter":        true,
		"referrerPolicy":          "strict-origin-when-cross-origin",
		"contentSecurityPolicy":   buildWorkloadCSP(nil),
		"customFrameOptionsValue": "SAMEORIGIN",
		"customResponseHeaders":   map[string]any{"X-Powered-By": "", "Server": ""},
	}, others, host)
}

func TestHSTS_FollowsTheHostOfTheRoute(t *testing.T) {
	for _, tc := range []struct {
		name, domain, host string
		wholeDomain        bool
	}{
		{"derived host on a custom domain", hstsClusterDomain, "", true},
		{"explicit host under the cluster domain", hstsClusterDomain, "shop.apps.example.io", true},
		{"kipper.run host", "acme.kipper.run", "", true},
		{"customer domain", hstsClusterDomain, "shop.example.com", false},
		{"parent of the cluster domain", hstsClusterDomain, "example.io", false},
		{"sibling of the cluster domain", hstsClusterDomain, "myapps.example.io", false},
		{"customer domain on a kipper.run cluster", "acme.kipper.run", "shop.example.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHSTSHarness(t, tc.domain, &kipperv1.AppRoute{Host: tc.host})
			h.reconcile()

			host := h.ingress("my-app").Spec.Rules[0].Host
			if tc.wholeDomain {
				h.assertWholeDomain(host)
			} else {
				h.assertMaxAgeOnly(host)
			}
			assert.Nil(t, h.ingress("my-app.redirect-hosts"))
		})
	}
}

func TestHSTS_EachHostOfAnAppGetsItsOwnHeader(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
		Host:         "shop.example.com",
		RedirectFrom: []string{"www.shop.example.com", "shop.apps.example.io"},
	})
	h.reconcile()
	h.reconcile()

	h.assertMaxAgeOnly("shop.example.com")
	h.assertMaxAgeOnly("www.shop.example.com")
	h.assertWholeDomain("shop.apps.example.io")

	main, extra := h.ingress("my-app"), h.ingress("my-app.redirect-cluster-hosts")
	require.NotNil(t, extra)
	assert.True(t, metav1.IsControlledBy(extra, &kipperv1.App{ObjectMeta: metav1.ObjectMeta{UID: "uid-my-app"}}))

	// Only the main Ingress requests certificates, and it covers every host.
	assert.Len(t, main.Spec.TLS, 3)
	assert.NotContains(t, extra.Annotations, "cert-manager.io/cluster-issuer")
	assert.Equal(t, []networkingv1.IngressTLS{main.Spec.TLS[2]}, extra.Spec.TLS)
	assert.NotContains(t, extra.Annotations, routerPriorityAnnotation,
		"a priority would outrank the certificate challenge for the host")

	extraChain := h.chain("shop.apps.example.io")
	assert.Equal(t, []string{
		"project-test-my-app-security-whole-domain@kubernetescrd",
		"traefik-rate-limit@kubernetescrd",
		"project-test-" + redirectToMiddlewareName("my-app", "shop.example.com") + "@kubernetescrd",
	}, extraChain)
	redirect := middleware(t, h.c, "project-test", redirectToMiddlewareName("my-app", "shop.example.com"))
	spec := redirect.Object["spec"].(map[string]any)["redirectRegex"].(map[string]any)
	assert.Equal(t, true, spec["permanent"])
	assert.Equal(t, "https://shop.example.com/a/b?c=d", regexp.MustCompile(spec["regex"].(string)).
		ReplaceAllString("http://shop.apps.example.io/a/b?c=d", spec["replacement"].(string)))

	require.Len(t, main.Spec.Rules, 1)
	require.Len(t, h.ingress("my-app.redirect-hosts").Spec.Rules, 1)
}

func TestHSTS_CustomerRedirectHostOnAClusterRoute(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{RedirectFrom: []string{"shop.example.com"}})
	h.reconcile()

	main := h.ingress("my-app")
	h.assertWholeDomain(main.Spec.Rules[0].Host)
	h.assertMaxAgeOnly("shop.example.com")
	assert.Len(t, main.Spec.Rules, 1, "the main Ingress sends the header for the whole domain, so it must never answer for the customer's host")
	assert.Len(t, main.Spec.TLS, 2, "the main Ingress still requests the certificate")
}

// ingressServingBothHosts recreates the legacy main Ingress that served both
// the cluster host and the customer's redirect host.
func ingressServingBothHosts(h *hstsHarness) *networkingv1.Ingress {
	h.t.Helper()
	h.reconcile()
	extra := h.ingress("my-app.redirect-hosts")
	main := h.ingress("my-app")
	main.Spec.Rules = append(main.Spec.Rules, extra.Spec.Rules...)
	require.NoError(h.t, h.c.Update(context.Background(), main))
	require.NoError(h.t, h.c.Delete(context.Background(), extra))
	return main
}

func TestHSTS_ACustomerHostNeverGetsTheWholeDomainHeaderFromTheMainIngress(t *testing.T) {
	ctx := context.Background()
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{RedirectFrom: []string{"shop.example.com"}})
	ingressServingBothHosts(h)
	var app kipperv1.App
	require.NoError(t, h.c.Get(ctx, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))

	require.NoError(t, h.r.reconcileSecurityMiddleware(ctx, &app))
	h.assertMaxAgeOnly("shop.example.com")

	h.reconcile()
	h.reconcile()
	h.assertMaxAgeOnly("shop.example.com")
	h.assertWholeDomain(h.ingress("my-app").Spec.Rules[0].Host)
}

func TestHSTS_SwappingTheHostsMovesTheHeaders(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
		Host: "shop.apps.example.io", RedirectFrom: []string{"shop.example.com"},
	})
	h.reconcile()
	h.setRoute(func(app *kipperv1.App) {
		app.Spec.Route.Host = "shop.example.com"
		app.Spec.Route.RedirectFrom = []string{"shop.apps.example.io"}
	})
	// The customer's host still needs host-only HSTS before the Ingresses
	// switch roles.
	var app kipperv1.App
	require.NoError(t, h.c.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))
	require.NoError(t, h.r.reconcileSecurityMiddleware(context.Background(), &app))
	h.assertMaxAgeOnly("shop.example.com")

	h.reconcile()
	h.assertMaxAgeOnly("shop.example.com")
	h.assertWholeDomain("shop.apps.example.io")
	assert.Nil(t, h.ingress("my-app.redirect-hosts"))

	h.reconcile()
	assert.True(t, h.middlewareExists("my-app-security-whole-domain"))
	assert.False(t, h.middlewareExists("my-app-security-max-age"), "the unused middleware is removed")
}

// Browsers can enforce includeSubDomains for a year after a single response,
// even if the customer's host moves immediately afterward.
func TestHSTS_MovingToAClusterHostWaitsForTheIngress(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{Host: "shop.example.com"})
	h.reconcile()
	h.setRoute(func(app *kipperv1.App) { app.Spec.Route.Host = "shop.apps.example.io" })

	var app kipperv1.App
	require.NoError(t, h.c.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))
	require.NoError(t, h.r.reconcileSecurityMiddleware(context.Background(), &app))
	h.assertMaxAgeOnly("shop.example.com")

	h.reconcile()
	h.reconcile()
	h.assertWholeDomain("shop.apps.example.io")
}

func TestHSTS_RemovesTheRedirectIngressWithItsReason(t *testing.T) {
	for name, change := range map[string]func(*kipperv1.App){
		"the redirect host is gone": func(app *kipperv1.App) { app.Spec.Route.RedirectFrom = nil },
		"the route is gone":         func(app *kipperv1.App) { app.Spec.Route = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
				Host: "shop.example.com", RedirectFrom: []string{"shop.apps.example.io", "www.example.com"},
			})
			h.reconcile()
			require.NotNil(t, h.ingress("my-app.redirect-hosts"))
			require.NotNil(t, h.ingress("my-app.redirect-cluster-hosts"))
			h.setRoute(change)
			h.reconcile()
			assert.Nil(t, h.ingress("my-app.redirect-hosts"))
			assert.Nil(t, h.ingress("my-app.redirect-cluster-hosts"))

			h.reconcile()
			assert.False(t, h.middlewareExists("my-app-security-whole-domain"))
			assert.False(t, h.middlewareExists("my-app-security-max-age"))
			assert.False(t, h.middlewareExists(redirectToMiddlewareName("my-app", "shop.example.com")))
		})
	}
}

func TestHSTS_WithoutSecurityHeadersARedirectHostOnlyRedirects(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
		Host: "shop.example.com", RedirectFrom: []string{"shop.apps.example.io"}, NoSecurityHeaders: true,
	})
	h.reconcile()

	assert.Equal(t, []string{
		"traefik-rate-limit@kubernetescrd",
		"project-test-" + redirectToMiddlewareName("my-app", "shop.example.com") + "@kubernetescrd",
	}, h.chain("shop.apps.example.io"))
	assert.False(t, h.middlewareExists("my-app-security-whole-domain"))
}

func TestHSTS_ClosedRouteServesEachHostItsHeader(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
		Host: "shop.example.com", RedirectFrom: []string{"shop.apps.example.io"},
		Closed: true, PublicPaths: []string{"/health"},
	})
	h.reconcile()

	h.assertWholeDomain("shop.apps.example.io")
	assert.Len(t, h.ingress("my-app").Spec.Rules[0].HTTP.Paths, 2, "the closed route still serves only its public paths")
}

// Public exceptions share the main Ingress's security middleware and can
// outlive that Ingress if deletion fails.
func TestHSTS_WaitsForThePublicExceptionsOfACustomerHost(t *testing.T) {
	ctx := context.Background()
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
		Host: "shop.example.com", InternalPaths: []string{"/internal"}, PublicPaths: []string{"/internal/health"},
	})
	h.reconcile()
	require.NotNil(t, h.ingress(PublicPathsIngressName("my-app")))
	require.NoError(t, h.c.Delete(ctx, h.ingress("my-app")))
	h.setRoute(func(app *kipperv1.App) { app.Spec.Route.Host = "shop.apps.example.io" })

	var app kipperv1.App
	require.NoError(t, h.c.Get(ctx, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))
	require.NoError(t, h.r.reconcileSecurityMiddleware(ctx, &app))
	headers := middleware(t, h.c, "project-test", "my-app-security").Object["spec"].(map[string]any)["headers"]
	assert.NotContains(t, headers, "stsIncludeSubdomains")

	h.reconcile()
	h.reconcile()
	h.assertWholeDomain("shop.apps.example.io")
}

// redirectTargets maps redirect hosts to their destinations.
func (h *hstsHarness) redirectTargets() map[string]string {
	h.t.Helper()
	targets := map[string]string{}
	for _, name := range []string{"my-app.redirect-hosts", "my-app.redirect-cluster-hosts"} {
		ing := h.ingress(name)
		if ing == nil {
			continue
		}
		chain := strings.Split(ing.Annotations[routerMiddlewaresAnnotation], ",")
		redirect := strings.TrimSuffix(strings.TrimPrefix(chain[len(chain)-1], "project-test-"), "@kubernetescrd")
		spec := middleware(h.t, h.c, "project-test", redirect).Object["spec"].(map[string]any)["redirectRegex"].(map[string]any)
		for _, rule := range ing.Spec.Rules {
			targets[rule.Host] = strings.TrimSuffix(strings.TrimPrefix(spec["replacement"].(string), "https://"), "/${1}")
		}
	}
	return targets
}

func TestHSTS_TheRedirectIngressNeverReachesTheApp(t *testing.T) {
	for name, change := range map[string]func(*kipperv1.AppRoute){
		"the redirect host became canonical": func(route *kipperv1.AppRoute) {
			route.Host, route.RedirectFrom = "shop.example.com", []string{"shop.apps.example.io"}
		},
		"both hosts are new": func(route *kipperv1.AppRoute) {
			route.Host, route.RedirectFrom = "new.example.com", []string{"b.apps.example.io"}
		},
		"the redirect host is another": func(route *kipperv1.AppRoute) { route.RedirectFrom = []string{"new.example.com"} },
		"another redirect moved ahead": func(route *kipperv1.AppRoute) {
			route.RedirectFrom = []string{"old.example.com", "shop.example.com"}
		},
		"the redirect stays in the cluster": func(route *kipperv1.AppRoute) { route.RedirectFrom = []string{"b.apps.example.io"} },
		"security headers are off": func(route *kipperv1.AppRoute) {
			route.Host, route.RedirectFrom = "shop.example.com", []string{"shop.apps.example.io"}
			route.NoSecurityHeaders = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{
				Host: "shop.apps.example.io", RedirectFrom: []string{"shop.example.com"},
				Closed: true, PublicPaths: []string{"/health"},
			})
			h.reconcile()
			assertRedirects := func(when string) {
				for _, host := range []string{"shop.apps.example.io", "b.apps.example.io", "shop.example.com", "new.example.com", "old.example.com"} {
					assert.False(t, reachesTheApp(t, h.c, host, "/private"), "%s: %s", when, host)
				}
				targets := h.redirectTargets()
				for host, target := range targets {
					assert.NotEqual(t, host, targets[target], "%s: %s and %s redirect to each other", when, host, target)
				}
			}
			reject := true
			write := func(obj crclient.Object, apply func() error) error {
				if _, isIngress := obj.(*networkingv1.Ingress); !isIngress {
					return apply()
				}
				if reject && obj.GetName() == "my-app.redirect-hosts" {
					return errors.NewForbidden(networkingv1.Resource("ingresses"), obj.GetName(), nil)
				}
				err := apply()
				assertRedirects("after the write of " + obj.GetName())
				return err
			}
			h.r.Client = interceptor.NewClient(h.c.(crclient.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
					return write(obj, func() error { return c.Create(ctx, obj, opts...) })
				},
				Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
					return write(obj, func() error { return c.Update(ctx, obj, opts...) })
				},
				Delete: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error {
					return write(obj, func() error { return c.Delete(ctx, obj, opts...) })
				},
			})
			h.setRoute(func(app *kipperv1.App) { change(app.Spec.Route) })

			var app kipperv1.App
			require.NoError(t, h.c.Get(ctx, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))
			for range 2 {
				require.NoError(t, h.r.reconcileSecurityMiddleware(ctx, &app))
				assertRedirects("before the Ingress step")
				require.Error(t, h.r.reconcileIngress(ctx, &app))
				assertRedirects("after a failed Ingress step")
				assert.Equal(t, app.Spec.Route.Host, h.ingress("my-app").Spec.Rules[0].Host, "the route does not wait for its redirects")
			}

			reject = false
			h.reconcile()
			h.reconcile()
			for _, alias := range app.Spec.Route.RedirectFrom {
				for _, spelling := range hostSpellings(alias) {
					assert.False(t, reachesTheApp(t, h.c, spelling, "/private"), "Host: %q", spelling)
				}
				if !app.Spec.Route.NoSecurityHeaders && strings.HasSuffix(alias, hstsClusterDomain) {
					h.assertWholeDomain(alias)
				} else if !app.Spec.Route.NoSecurityHeaders {
					h.assertMaxAgeOnly(alias)
				}
			}
		})
	}
}

func TestHSTS_ReadsTheServedHostsFromTheAPIServer(t *testing.T) {
	ctx := context.Background()
	served := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{Host: "shop.example.com"})
	served.reconcile()

	cached := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{Host: "shop.apps.example.io"})
	cached.r.APIReader = served.c
	var app kipperv1.App
	require.NoError(t, cached.c.Get(ctx, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &app))

	whole, err := cached.r.canonicalHSTSCoversDomain(ctx, &app)
	require.NoError(t, err)
	assert.False(t, whole, "the cache has not seen the Ingress that still serves the customer's host")
}

func TestHSTS_AnotherAppsIngressDoesNotWeakenTheHeader(t *testing.T) {
	h := newHSTSHarness(t, hstsClusterDomain, &kipperv1.AppRoute{Host: "shop.apps.example.io"}, &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: PublicPathsIngressName("my-app"), Namespace: "project-test",
			Annotations: map[string]string{routerMiddlewaresAnnotation: "project-test-my-app-public-paths-security@kubernetescrd"}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "other.example.com"}}},
	})
	h.reconcile()
	h.reconcile()

	h.assertWholeDomain("shop.apps.example.io")
}
