package controllers

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
	"github.com/getkipper/kipper/controller/pkg/routename"
)

const (
	noAuthName  = "my-app-no-auth-paths"
	hookPath    = "/domains-api/billing/webhook"
	basicAuthMW = "project-test-my-app-basic-auth@kubernetescrd"
	keyGateMW   = "project-test-my-app-apikey@kubernetescrd"
)

func webhookApp() *kipperv1.App {
	app := guardedApp()
	app.Spec.Route.BasicAuth = true
	app.Spec.Route.NoAuthPaths = []string{"/billing/webhook"}
	return app
}

// noAuthRig reconciles an app against a fake cluster that can reject selected writes.
type noAuthRig struct {
	t      *testing.T
	c      crclient.WithWatch
	r      *AppReconciler
	app    *kipperv1.App
	refuse func(verb string, obj crclient.Object) error
}

func newNoAuthRig(t *testing.T, app *kipperv1.App, objs ...crclient.Object) *noAuthRig {
	t.Helper()
	rig := &noAuthRig{t: t, app: app}
	check := func(verb string, obj crclient.Object) error {
		if rig.refuse == nil {
			return nil
		}
		return rig.refuse(verb, obj)
	}
	scheme := testScheme()
	rig.c = crfake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, app)...).
		WithStatusSubresource(&kipperv1.App{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
				if err := check("create", obj); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
				if err := check("update", obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.DeleteOption) error {
				if err := check("delete", obj); err != nil {
					return err
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	rig.r = &AppReconciler{Client: rig.c, Scheme: scheme}
	return rig
}

func (g *noAuthRig) ingressStep() error { return g.r.reconcileIngress(context.Background(), g.app) }

func (g *noAuthRig) mustReconcile() {
	g.t.Helper()
	require.NoError(g.t, g.ingressStep())
}

// open returns the live Ingress that skips authentication, or nil.
func (g *noAuthRig) open() *networkingv1.Ingress {
	g.t.Helper()
	var ing networkingv1.Ingress
	err := g.c.Get(context.Background(), types.NamespacedName{Name: noAuthName, Namespace: "project-test"}, &ing)
	if errors.IsNotFound(err) {
		return nil
	}
	require.NoError(g.t, err)
	return &ing
}

func (g *noAuthRig) routeReady() metav1.Condition {
	if c := apimeta.FindStatusCondition(g.app.Status.Conditions, kipperv1.ConditionRouteReady); c != nil {
		return *c
	}
	return metav1.Condition{}
}

func TestNoAuthPaths_SkipOnlyTheRoutesAuthentication(t *testing.T) {
	const ns = "project-test-my-app-"
	for name, tc := range map[string]struct{ basicAuth, apiKey bool }{
		"basic auth": {basicAuth: true}, "api key": {apiKey: true}, "both": {true, true}, "no gate": {},
	} {
		t.Run(name, func(t *testing.T) {
			app := webhookApp()
			app.Spec.Route.BasicAuth, app.Spec.Route.RequireAPIKey = tc.basicAuth, tc.apiKey
			app.Spec.Route.RateLimit = 5
			app.Spec.Route.Redirects = []kipperv1.RedirectRule{{Source: "/old", Target: "/new"}}
			g := newNoAuthRig(t, app)
			g.mustReconcile()

			open := routeMiddlewares(t, g.c, noAuthName)
			assert.NotContains(t, open, basicAuthMW)
			assert.NotContains(t, open, keyGateMW)
			assert.Contains(t, open, ns+"security@kubernetescrd")
			assert.Contains(t, open, ns+"rate-limit@kubernetescrd")
			assert.Contains(t, open, ns+"redirect-0@kubernetescrd")
			assert.Contains(t, open, ns+"no-auth-headers@kubernetescrd")
			assert.Contains(t, strings.Join(open, ","), "strip-prefix")
			// Keep both filters so callers cannot forge a key holder's identity.
			assert.Equal(t, tc.apiKey, slices.Contains(open, ns+"apikey-identity-strip@kubernetescrd"))
			assert.Equal(t, tc.apiKey, slices.Contains(open, ns+"apikey-strip@kubernetescrd"))

			main := routeMiddlewares(t, g.c, "my-app")
			assert.Equal(t, tc.basicAuth, slices.Contains(main, basicAuthMW))
			assert.Equal(t, tc.apiKey, slices.Contains(main, keyGateMW))
		})
	}
}

func TestNoAuthPaths_MatchExactly(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()

	for _, p := range g.open().Spec.Rules[0].HTTP.Paths {
		require.NotNil(t, p.PathType)
		assert.Equal(t, networkingv1.PathTypeExact, *p.PathType, p.Path)
	}
	assert.Equal(t, noAuthName, servedBy(t, g.c, hookPath))
	assert.Equal(t, noAuthName, servedBy(t, g.c, hookPath+"/"))
	for _, p := range []string{"/domains-api", hookPath + "/child", hookPath + "s", hookPath + ";a=1", hookPath + "%2Fchild", "/domains-api/Billing/webhook"} {
		assert.Equal(t, "my-app", servedBy(t, g.c, p), p)
	}
}

func TestNoAuthPaths_ClearHeadersThatNameAnotherPath(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()

	headers, _, _ := unstructured.NestedStringMap(middleware(t, g.c, "project-test", "my-app-no-auth-headers").Object, "spec", "headers", "customRequestHeaders")
	assert.Equal(t, map[string]string{"X-Original-URL": "", "X-Rewrite-URL": ""}, headers)

	g.app.Spec.Route.NoAuthPaths = nil
	g.mustReconcile()
	assert.Nil(t, g.open())
	mw := &unstructured.Unstructured{}
	mw.SetGroupVersionKind(middlewareGVK)
	err := g.c.Get(context.Background(), types.NamespacedName{Name: "my-app-no-auth-headers", Namespace: "project-test"}, mw)
	assert.True(t, errors.IsNotFound(err))
}

func TestNoAuthPaths_LiftARefusal(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.InternalPaths = []string{"/billing"}
	g := newNoAuthRig(t, app)
	g.mustReconcile()

	assert.Equal(t, noAuthName, servedBy(t, g.c, hookPath))
	assert.Equal(t, "my-app-internal-paths", servedBy(t, g.c, "/domains-api/billing/admin"))
	require.NoError(t, g.c.Delete(context.Background(), g.open()))
	assert.Equal(t, "my-app-internal-paths", servedBy(t, g.c, hookPath), "without its Ingress the path is refused")
}

func TestNoAuthPaths_PublishAClosedRouteOnTheirOwn(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.Closed = true
	g := newNoAuthRig(t, app)
	g.mustReconcile()

	assert.Equal(t, noAuthName, servedBy(t, g.c, hookPath))
	assert.Empty(t, servedBy(t, g.c, "/domains-api/admin"))
	assert.Contains(t, routeMiddlewares(t, g.c, "my-app"), basicAuthMW, "the main Ingress keeps the gate")
	require.NoError(t, g.c.Delete(context.Background(), g.open()))
	assert.Equal(t, "my-app", servedBy(t, g.c, hookPath))
}

func TestNoAuthPaths_StayOutOfBackups(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()
	assert.Equal(t, "true", g.open().Labels["velero.io/exclude-from-backup"],
		"a restore must not bring back a path that was closed since")
}

func TestNoAuthPaths_UnchangedSettingsLeaveTheIngressAlone(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()
	before := g.open().UID
	version := g.open().ResourceVersion
	g.mustReconcile()
	assert.Equal(t, before, g.open().UID)
	assert.Equal(t, version, g.open().ResourceVersion)
}

// A change to the destination or access rules invalidates the old exception.
func TestNoAuthPaths_AChangeClosesThePathFirst(t *testing.T) {
	for name, change := range map[string]func(*kipperv1.App){
		"entry removed":         func(a *kipperv1.App) { a.Spec.Route.NoAuthPaths = nil },
		"entry replaced":        func(a *kipperv1.App) { a.Spec.Route.NoAuthPaths = []string{"/other"} },
		"host":                  func(a *kipperv1.App) { a.Spec.Route.Host = "shop.example.com" },
		"path":                  func(a *kipperv1.App) { a.Spec.Route.Path = "/" },
		"port":                  func(a *kipperv1.App) { a.Spec.Port = 9999 },
		"gate turned off":       func(a *kipperv1.App) { a.Spec.Route.BasicAuth = false },
		"second gate turned on": func(a *kipperv1.App) { a.Spec.Route.RequireAPIKey = true },
		"route removed":         func(a *kipperv1.App) { a.Spec.Route = nil },
		"unsafe route path":     func(a *kipperv1.App) { a.Spec.Route.Path = "/a%3Ab" },
	} {
		t.Run(name, func(t *testing.T) {
			g := newNoAuthRig(t, webhookApp())
			g.mustReconcile()
			require.NotNil(t, g.open())

			require.NoError(t, g.r.withdrawStaleNoAuthPaths(context.Background(), g.app))
			require.NotNil(t, g.open(), "unchanged settings keep serving")
			change(g.app)
			require.NoError(t, g.r.withdrawStaleNoAuthPaths(context.Background(), g.app))
			assert.Nil(t, g.open())
		})
	}
}

func TestNoAuthPaths_CloseWhenTheRouteItselfIsGone(t *testing.T) {
	for name, change := range map[string]func(*noAuthRig){
		"main Ingress missing": func(g *noAuthRig) {
			require.NoError(g.t, g.c.Delete(context.Background(), ingressNamed(g.t, g.c, "my-app")))
		},
		"main Ingress on another host": func(g *noAuthRig) {
			var ing networkingv1.Ingress
			require.NoError(g.t, g.c.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ing))
			ing.Spec.Rules[0].Host = "other.example.com"
			require.NoError(g.t, g.c.Update(context.Background(), &ing))
		},
		"app being deleted": func(g *noAuthRig) {
			now := metav1.Now()
			g.app.DeletionTimestamp = &now
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newNoAuthRig(t, webhookApp())
			g.mustReconcile()
			change(g)
			require.NoError(t, g.r.withdrawStaleNoAuthPaths(context.Background(), g.app))
			assert.Nil(t, g.open())
		})
	}
}

// A revoked path that cannot be closed stops the pass before a rollout.
func TestNoAuthPaths_AFailedWithdrawalStopsThePass(t *testing.T) {
	ctx := context.Background()
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-app", Namespace: "project-test"}}

	var stored kipperv1.App
	require.NoError(t, g.c.Get(ctx, req.NamespacedName, &stored))
	stored.Spec.Route.NoAuthPaths = nil
	require.NoError(t, g.c.Update(ctx, &stored))
	var written []string
	g.refuse = func(verb string, obj crclient.Object) error {
		if verb == "delete" && obj.GetName() == noAuthName {
			return stderrors.New("refused")
		}
		written = append(written, fmt.Sprintf("%s %T", verb, obj))
		return nil
	}

	_, err := g.r.Reconcile(ctx, req)

	require.ErrorContains(t, err, "refused")
	for _, kind := range []string{"*v1.Deployment", "*v1.Ingress", "*v1.Service"} {
		for _, verb := range []string{"create ", "update "} {
			assert.NotContains(t, written, verb+kind, "nothing rolls out while the path is still open")
		}
	}
	require.NoError(t, g.c.Get(ctx, req.NamespacedName, &stored))
	c := apimeta.FindStatusCondition(stored.Status.Conditions, kipperv1.ConditionRouteReady)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, "PathStillWithoutAuth", c.Reason)

	g.refuse = func(string, crclient.Object) error { return stderrors.New("every other write fails") }
	inner := g.refuse
	g.refuse = func(verb string, obj crclient.Object) error {
		if verb == "delete" && obj.GetName() == noAuthName {
			return nil
		}
		return inner(verb, obj)
	}
	_, _ = g.r.Reconcile(ctx, req)
	assert.Nil(t, g.open(), "the path closes even when the rest of the pass keeps failing")
}

// The path closes before the guard and the main Ingress change, and opens last.
func TestNoAuthPaths_CloseFirstAndOpenLast(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()

	var order []string
	g.refuse = func(verb string, obj crclient.Object) error {
		if _, ok := obj.(*networkingv1.Ingress); ok {
			order = append(order, verb+" "+obj.GetName())
		}
		return nil
	}
	g.app.Spec.Route.RateLimit = 7
	g.app.Spec.Route.InternalPaths = []string{"/admin"}
	g.mustReconcile()

	require.NotEmpty(t, order)
	assert.Equal(t, "delete "+noAuthName, order[0])
	assert.Equal(t, "create "+noAuthName, order[len(order)-1])
	assert.Contains(t, order, "update my-app")
	assert.NotContains(t, order, "update "+noAuthName)
}

func TestNoAuthPaths_AFailedOpeningIsReportedAndRetried(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.refuse = func(verb string, obj crclient.Object) error {
		if verb == "create" && obj.GetName() == noAuthName {
			return stderrors.New("refused")
		}
		return nil
	}
	require.ErrorContains(t, g.ingressStep(), "refused")
	assert.Equal(t, metav1.ConditionFalse, g.routeReady().Status)
	assert.Equal(t, "my-app", servedBy(t, g.c, hookPath), "until it opens the path answers behind the gate")
}

func TestNoAuthPaths_AFailedRedirectHostDoesNotHoldThemBack(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.RedirectFrom = []string{"www.example.com"}
	g := newNoAuthRig(t, app)
	g.refuse = func(verb string, obj crclient.Object) error {
		if verb == "create" && strings.Contains(obj.GetName(), "redirect") {
			return stderrors.New("refused")
		}
		return nil
	}
	require.Error(t, g.ingressStep())
	assert.NotNil(t, g.open())
}

func TestNoAuthPaths_AnUpdateOnlyPassKeepsAnUnchangedIngressAndCreatesNone(t *testing.T) {
	ctx := withRouteUpdateOnly(context.Background())
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()
	require.NoError(t, g.r.reconcileIngress(ctx, g.app))
	require.NotNil(t, g.open())

	require.NoError(t, g.c.Delete(context.Background(), g.open()))
	require.ErrorIs(t, g.r.reconcileIngress(ctx, g.app), errRouteCreateDeferred)
	assert.Nil(t, g.open())
}

func TestNoAuthPaths_LeaveAForeignIngressAlone(t *testing.T) {
	foreign := &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: noAuthName, Namespace: "project-test"}}
	g := newNoAuthRig(t, webhookApp(), foreign)

	require.ErrorContains(t, g.ingressStep(), "belongs to something else")
	assert.Empty(t, g.open().OwnerReferences)
	assert.Equal(t, metav1.ConditionFalse, g.routeReady().Status)

	g.app.Spec.Route.NoAuthPaths = nil
	g.mustReconcile()
	assert.NotNil(t, g.open(), "somebody else's Ingress is not ours to delete")
}

func TestNoAuthPaths_LeaveOutWhatAnotherAppServes(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.Path = "/"
	app.Spec.Route.NoAuthPaths = []string{"/api/hook", "/hook", "/apis"}
	sibling := newTestApp()
	sibling.Name, sibling.UID = "api", "uid-api"
	sibling.Spec.Route = &kipperv1.AppRoute{Host: strings.ToUpper(guardedHost), Path: "/api"}
	g := newNoAuthRig(t, app, sibling)
	g.mustReconcile()

	assert.NotEqual(t, noAuthName, servedBy(t, g.c, "/api/hook"))
	assert.Equal(t, noAuthName, servedBy(t, g.c, "/hook"))
	assert.Equal(t, noAuthName, servedBy(t, g.c, "/apis"))
	assert.Equal(t, metav1.ConditionFalse, g.routeReady().Status)
	assert.Contains(t, g.routeReady().Message, "/api/hook")
}

func TestNoAuthPaths_NeedAPlainRoutePath(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.Path = "/a%3Ab"
	g := newNoAuthRig(t, app)
	g.mustReconcile()
	assert.Nil(t, g.open())
	assert.Contains(t, g.routeReady().Message, "/a%3Ab")
}

func TestNoAuthPaths_ReportInvalidEntries(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.NoAuthPaths = []string{"/hook", "/a/../b"}
	g := newNoAuthRig(t, app)
	g.mustReconcile()
	assert.Contains(t, g.routeReady().Message, "/a/../b")
	assert.Equal(t, noAuthName, servedBy(t, g.c, "/domains-api/hook"))
}

func TestNoAuthPaths_AreWithheldWhileTheRouteNameIsShared(t *testing.T) {
	app := namedRoutedApp("web", "team-prod", 8080)
	app.Spec.Route.BasicAuth = true
	app.Spec.Route.NoAuthPaths = []string{"/hook"}
	held := routeNameClaimConfigMap(routeNameClaim{
		Key: routename.Key("team-prod", "web"), Namespace: "team", UID: "uid-team",
		Shared: []string{"team-prod"}, SharedUIDs: map[string]string{"team-prod": "uid-team-prod"},
	})
	r, c := routeNameReconciler(t, true, app, existingRoute(app), held,
		namespaceWithUID("team", "uid-team"), namespaceWithUID("team-prod", "uid-team-prod"))

	require.NoError(t, r.reconcileIngress(context.Background(), app))

	assert.True(t, ingressExists(t, c, "team-prod", "web"))
	assert.False(t, ingressExists(t, c, "team-prod", NoAuthPathsIngressName("web")))
	assert.Equal(t, reasonRouteNameShared, routeReady(app).Reason)
	assert.Contains(t, routeReady(app).Message, "no path skips authentication")

	app.Spec.Route.BasicAuth = false
	require.NoError(t, r.reconcileIngress(context.Background(), app))
	assert.NotContains(t, routeReady(app).Message, "no path skips authentication", "without a gate, the route serves the path openly anyway")
}

func TestNoAuthPaths_ARouteWithoutAHostIsTakenDown(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()
	g.app.Spec.Route.Host = ""
	g.mustReconcile()
	assert.Nil(t, g.open())
	var ing networkingv1.Ingress
	err := g.c.Get(context.Background(), types.NamespacedName{Name: "my-app", Namespace: "project-test"}, &ing)
	assert.True(t, errors.IsNotFound(err), "the old host must not keep serving")
}

func TestNoAuthPaths_AStoppedAppAnswersWithItsPage(t *testing.T) {
	app := webhookApp()
	stop(app)
	g := newNoAuthRig(t, app)
	g.mustReconcile()
	chain := routeMiddlewares(t, g.c, noAuthName)
	assert.Equal(t, stoppedPageRef, chain[len(chain)-1])
}

// Cleanup and middleware checks must account for the noAuthPaths Ingress
// even after the main Ingress disappears.
func TestNoAuthPaths_EveryListKnowsTheIngress(t *testing.T) {
	ctx := context.Background()
	alone := func(t *testing.T) *noAuthRig {
		g := newNoAuthRig(t, webhookApp())
		g.mustReconcile()
		require.NoError(t, g.c.Delete(ctx, ingressNamed(t, g.c, "my-app")))
		return g
	}
	t.Run("route removal", func(t *testing.T) {
		g := alone(t)
		require.NoError(t, g.r.deleteOwnedRouteIngresses(ctx, g.app))
		assert.Nil(t, g.open())
	})
	t.Run("host change", func(t *testing.T) {
		g := alone(t)
		require.NoError(t, g.r.withdrawSupersededPublication(ctx, g.app, "new.example.com"))
		assert.Nil(t, g.open())
	})
	t.Run("host references", func(t *testing.T) {
		g := alone(t)
		assert.True(t, isAppRouteIngress(g.open(), g.app))
	})
	t.Run("middlewares in use", func(t *testing.T) {
		g := alone(t)
		used, err := g.r.routeMiddlewaresInUse(ctx, g.app)
		require.NoError(t, err)
		assert.Contains(t, strings.Join(used, ","), "strip-prefix")
	})
	t.Run("domain-wide HSTS", func(t *testing.T) {
		g := alone(t)
		g.r.Domain = "cluster.example.org"
		g.app.Spec.Route.Host = "app.cluster.example.org"
		covers, err := g.r.canonicalHSTSCoversDomain(ctx, g.app)
		require.NoError(t, err)
		assert.False(t, covers, "the old host still sends the app's security headers")
	})
}

func TestNoAuthPaths_AStaleOneMeansTheRefusalIsNotConfirmed(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.InternalPaths = []string{"/billing"}
	g := newNoAuthRig(t, app)
	g.mustReconcile()
	deny := ingressNamed(t, g.c, "my-app-internal-paths")

	assert.True(t, RefusalInstalled(deny, nil, g.open(), g.app, guardedHost, false))
	assert.True(t, RefusalInstalled(deny, nil, nil, g.app, guardedHost, false), "a path that is not open yet is still refused")
	stale := g.open()
	g.app.Spec.Route.NoAuthPaths = nil
	assert.False(t, RefusalInstalled(deny, nil, stale, g.app, guardedHost, false))
	assert.False(t, g.r.guardEnforcing(context.Background(), g.app, guardedHost, false))
}

func TestNoAuthPathStates(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	assert.Equal(t, []internalpath.NoAuthPath{{Path: hookPath, State: internalpath.NoAuthPending}}, NoAuthPathStates(g.app, nil, guardedHost))
	g.mustReconcile()
	live := g.open()
	assert.Equal(t, []internalpath.NoAuthPath{{Path: hookPath, State: internalpath.NoAuthOpen}}, NoAuthPathStates(g.app, live, guardedHost))
	g.app.Spec.Route.NoAuthPaths = []string{"/other"}
	assert.Equal(t, []internalpath.NoAuthPath{{Path: "/domains-api/other", State: internalpath.NoAuthPending}, {Path: hookPath, State: internalpath.NoAuthClosing}}, NoAuthPathStates(g.app, live, guardedHost))
}

// The app can change between the initial read and publication.
func TestNoAuthPaths_APassWithOutdatedSettingsOpensNothing(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "my-app", Namespace: "project-test"}
	for name, change := range map[string]func(*noAuthRig, *kipperv1.App){
		"settings changed": func(g *noAuthRig, stored *kipperv1.App) {
			stored.Generation++
			require.NoError(g.t, g.c.Update(ctx, stored))
		},
		"app deleted": func(g *noAuthRig, stored *kipperv1.App) { require.NoError(g.t, g.c.Delete(ctx, stored)) },
		"app created again": func(g *noAuthRig, stored *kipperv1.App) {
			require.NoError(g.t, g.c.Delete(ctx, stored))
			again := webhookApp()
			again.UID = "uid-2"
			require.NoError(g.t, g.c.Create(ctx, again))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newNoAuthRig(t, webhookApp())
			var stored kipperv1.App
			require.NoError(t, g.c.Get(ctx, key, &stored))
			change(g, &stored)
			g.mustReconcile()
			assert.Nil(t, g.open())
		})
	}
}

func TestNoAuthPaths_AnUnreadableNamespaceDoesNotKeepARevokedPathOpen(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.NoAuthPaths = []string{"/one", "/two"}
	g := newNoAuthRig(t, app)
	g.mustReconcile()
	g.r.APIReader = interceptor.NewClient(g.c, interceptor.Funcs{
		Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				return stderrors.New("namespace unreadable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	g.app.Spec.Route.NoAuthPaths = []string{"/two"}

	require.NoError(t, g.r.withdrawStaleNoAuthPaths(context.Background(), g.app))
	assert.Nil(t, g.open())
}

// A successful check clears the earlier warning even if the route is gone.
func TestNoAuthPaths_TheWarningClearsOnceTheCheckSucceeds(t *testing.T) {
	ctx := context.Background()
	app := newTestApp()
	app.Spec.Route = nil
	app.Status.Conditions = []metav1.Condition{{
		Type: kipperv1.ConditionRouteReady, Status: metav1.ConditionFalse, Reason: reasonPathStillWithoutAuth, LastTransitionTime: metav1.Now(),
	}}
	g := newNoAuthRig(t, app)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: app.Name, Namespace: app.Namespace}}

	// The first pass adds the finalizer, which reloads the stored status.
	for range 2 {
		_, err := g.r.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var stored kipperv1.App
	require.NoError(t, g.c.Get(ctx, req.NamespacedName, &stored))
	assert.Nil(t, apimeta.FindStatusCondition(stored.Status.Conditions, kipperv1.ConditionRouteReady))
}

func TestNoAuthPaths_AClosedRouteLeavesAnotherAppsPathAlone(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.Path, app.Spec.Route.Closed = "/", true
	app.Spec.Route.NoAuthPaths = []string{"/api/hook", "/hook"}
	sibling := newTestApp()
	sibling.Name, sibling.UID = "api", "uid-api"
	sibling.Spec.Route = &kipperv1.AppRoute{Host: guardedHost, Path: "/api"}
	g := newNoAuthRig(t, app, sibling)
	g.mustReconcile()

	for _, rule := range ingressNamed(t, g.c, "my-app").Spec.Rules[0].HTTP.Paths {
		assert.NotContains(t, rule.Path, "/api")
	}
	assert.Equal(t, noAuthName, servedBy(t, g.c, "/hook"))
}

func TestEnqueueNoAuthPeers(t *testing.T) {
	added := newTestApp()
	added.Name = "api"
	added.Spec.Route = &kipperv1.AppRoute{Host: guardedHost, Path: "/api", NoAuthPaths: []string{"/own"}}
	plain := newTestApp()
	plain.Name = "plain"
	elsewhere := webhookApp()
	elsewhere.Namespace = "project-other"
	g := newNoAuthRig(t, webhookApp(), added, plain, elsewhere)

	requests := g.r.enqueueNoAuthPeers(context.Background(), added)

	require.Len(t, requests, 1)
	assert.Equal(t, types.NamespacedName{Name: "my-app", Namespace: "project-test"}, requests[0].NamespacedName)
}

func TestNoAuthPathStatesNameAnotherHost(t *testing.T) {
	g := newNoAuthRig(t, webhookApp())
	g.mustReconcile()

	assert.Equal(t, []internalpath.NoAuthPath{
		{Path: hookPath, State: internalpath.NoAuthPending},
		{Path: guardedHost + hookPath, State: internalpath.NoAuthClosing},
	}, NoAuthPathStates(g.app, g.open(), "new.example.com"))
}

func TestNoAuthPaths_AClosedRouteWithNothingLeftSaysWhy(t *testing.T) {
	app := webhookApp()
	app.Spec.Route.Path, app.Spec.Route.Closed = "/a%3Ab", true
	g := newNoAuthRig(t, app)
	g.mustReconcile()

	assert.Equal(t, "ClosedWithoutPublicPaths", g.routeReady().Reason)
	assert.Contains(t, g.routeReady().Message, "/a%3Ab")
}

// A more specific route takes precedence even if deployment fails.
func TestNoAuthPaths_AFailingAppGivesUpAPathThatAnotherAppNowServes(t *testing.T) {
	ctx := context.Background()
	for routePath, wantOpen := range map[string]bool{"/api": false, "/other": true} {
		t.Run(routePath, func(t *testing.T) {
			app := webhookApp()
			app.Spec.Route.Path, app.Spec.Route.NoAuthPaths = "/", []string{"/api/hook"}
			g := newNoAuthRig(t, app)
			g.mustReconcile()
			require.NotNil(t, g.open())

			sibling := newTestApp()
			sibling.Name, sibling.UID = "api", "uid-api"
			sibling.Spec.Route = &kipperv1.AppRoute{Host: guardedHost, Path: routePath}
			require.NoError(t, g.c.Create(ctx, sibling))
			g.refuse = func(_ string, obj crclient.Object) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return stderrors.New("quota exceeded")
				}
				return nil
			}

			var err error
			for range 2 {
				_, err = g.r.Reconcile(ctx, ctrl.Request{NamespacedName: crclient.ObjectKeyFromObject(app)})
			}
			require.ErrorContains(t, err, "quota exceeded")
			assert.Equal(t, wantOpen, g.open() != nil)
		})
	}
}

// A failed path withdrawal must still allow other access revocations.
func TestNoAuthPaths_AFailedWithdrawalHoldsNoOtherWithdrawalBack(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(t *testing.T, g *noAuthRig, stored *kipperv1.App){
		"revoked link": func(t *testing.T, g *noAuthRig, stored *kipperv1.App) {
			require.NoError(t, g.c.Update(ctx, stored))
		},
		"deleted app": func(t *testing.T, g *noAuthRig, stored *kipperv1.App) {
			require.NoError(t, g.c.Delete(ctx, stored))
		},
		"wildcard host": func(t *testing.T, g *noAuthRig, stored *kipperv1.App) {
			stored.Spec.Route.Host = "*.example.com"
			require.NoError(t, g.c.Update(ctx, stored))
		},
	} {
		t.Run(name, func(t *testing.T) {
			app := webhookApp()
			app.Finalizers = []string{appFinalizer}
			g := newNoAuthRig(t, app)
			g.mustReconcile()
			key := crclient.ObjectKeyFromObject(app)
			policy := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: linkPolicyName(app.Name), Namespace: app.Namespace}}
			require.NoError(t, g.c.Create(ctx, policy))

			var stored kipperv1.App
			require.NoError(t, g.c.Get(ctx, key, &stored))
			stored.Spec.Route.NoAuthPaths = nil
			change(t, g, &stored)
			g.refuse = func(verb string, obj crclient.Object) error {
				if verb == "delete" && obj.GetName() == noAuthName {
					return stderrors.New("refused")
				}
				return nil
			}

			_, err := g.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

			require.ErrorContains(t, err, "refused")
			assert.True(t, errors.IsNotFound(g.c.Get(ctx, crclient.ObjectKeyFromObject(policy), policy)), "the link policy is gone")
			assert.Equal(t, name == "wildcard host", errors.IsNotFound(g.c.Get(ctx, key, &networkingv1.Ingress{})), "the main Ingress")
			require.NoError(t, g.c.Get(ctx, key, &stored), "a deleted app stays until the path is closed")
			assert.True(t, PathMayStillSkipAuth(&stored))
		})
	}
}

// An app named my-app-no-auth-paths has a main Ingress with the same name
// as the authentication exception for my-app.
func TestNoAuthPaths_AnAppWithTheIngressNameDoesNotTakeThisRouteDown(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		priority string
		survives bool
	}{
		"another app's main Ingress":           {"", true},
		"an exception of an app deleted since": {noAuthPriority, false},
	} {
		t.Run(name, func(t *testing.T) {
			app := guardedApp()
			app.Spec.Route.InternalPaths = []string{"/admin"}
			other := newTestApp()
			other.Name, other.UID = noAuthName, "uid-other"
			yes := true
			foreign := &networkingv1.Ingress{
				ObjectMeta: metav1.ObjectMeta{
					Name: noAuthName, Namespace: "project-test", Annotations: map[string]string{routerPriorityAnnotation: tc.priority},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: kipperv1.GroupVersion.String(), Kind: "App", Name: other.Name, UID: other.UID, Controller: &yes}},
				},
				Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: "other.example.com"}}},
			}
			g := newNoAuthRig(t, app, other, foreign)
			g.mustReconcile()
			g.app.Spec.Port++
			g.refuse = func(verb string, obj crclient.Object) error {
				if verb == "update" && obj.GetName() == InternalPathsIngressName(app.Name) {
					return stderrors.New("conflict")
				}
				return nil
			}

			require.ErrorContains(t, g.ingressStep(), "conflict")

			err := g.c.Get(ctx, crclient.ObjectKeyFromObject(app), &networkingv1.Ingress{})
			assert.Equal(t, tc.survives, err == nil, "the main Ingress")
		})
	}
}
