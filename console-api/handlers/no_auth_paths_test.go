package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/console-api/controllers"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
)

func putAppSettings(t *testing.T, route kipperv1.AppRoute, body string) (*httptest.ResponseRecorder, kipperv1.AppRoute) {
	t.Helper()
	app := &kipperv1.App{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: kipperv1.AppSpec{Route: &route}}
	s := &Settings{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	settingsRouter(s).ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/projects/shop/apps/web/settings", strings.NewReader(body)))
	var stored kipperv1.App
	require.NoError(t, s.CRClient.Get(context.Background(), crclient.ObjectKeyFromObject(app), &stored))
	return rec, *stored.Spec.Route
}

func TestSettings_NoAuthPaths(t *testing.T) {
	hook := kipperv1.AppRoute{BasicAuth: true, NoAuthPaths: []string{"/hook"}}
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"replaced":                {`{"no_auth_paths":["/billing/webhook/"]}`, []string{"/billing/webhook"}},
		"cleared":                 {`{"no_auth_paths":[]}`, nil},
		"kept when not mentioned": {`{"rate_limit":5}`, []string{"/hook"}},
	} {
		t.Run(name, func(t *testing.T) {
			rec, route := putAppSettings(t, hook, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tc.want, route.NoAuthPaths)
		})
	}

	rec, route := putAppSettings(t, hook, `{"no_auth_paths":["/a/../b"]}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "/a/../b")
	assert.Equal(t, []string{"/hook"}, route.NoAuthPaths)
}

// The stored list can change after the client read it.
func TestSettings_AnEditedListKeepsChangesMadeInBetween(t *testing.T) {
	stored := kipperv1.AppRoute{NoAuthPaths: []string{"/hook", "/added-elsewhere"}, InternalPaths: []string{"/admin"}, PublicPaths: []string{"/health"}}
	edit := func(before, wanted string) string {
		return `{"path_lists_before":{"no_auth_paths":` + before + `},"no_auth_paths":` + wanted + `}`
	}
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"an entry removed elsewhere stays removed": {edit(`["/old","/hook"]`, `["/old","/hook","/new"]`), []string{"/hook", "/added-elsewhere", "/new"}},
		"a removal keeps the others":               {edit(`["/hook"]`, `[]`), []string{"/added-elsewhere"}},
		"a trailing slash names the same path":     {edit(`["/hook/"]`, `[]`), []string{"/added-elsewhere"}},
		"an entry added twice":                     {edit(`[]`, `["/hook/"]`), []string{"/hook", "/added-elsewhere"}},
	} {
		t.Run(name, func(t *testing.T) {
			rec, route := putAppSettings(t, stored, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tc.want, route.NoAuthPaths)
			assert.Equal(t, []string{"/admin"}, route.InternalPaths)

			var got appSettings
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, tc.want, *got.NoAuthPaths, "the answer shows the stored list")
			assert.Equal(t, []string{"/health"}, *got.PublicPaths)
			assert.Nil(t, got.PathListsBefore)
		})
	}

	full := kipperv1.AppRoute{}
	for i := range 20 {
		full.NoAuthPaths = append(full.NoAuthPaths, "/hook-"+string(rune('a'+i)))
	}
	rec, route := putAppSettings(t, full, edit(`[]`, `["/one-more"]`))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Len(t, route.NoAuthPaths, 20)
}

// A tab opened before the gate was turned on omits it when it saves another setting.
func TestSettings_ASaveThatOmitsTheAPIKeyGateKeepsIt(t *testing.T) {
	rec, route := putAppSettings(t, kipperv1.AppRoute{RequireAPIKey: true}, `{"rate_limit":5}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, route.RequireAPIKey)
	var got appSettings
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.True(t, *got.RequireAPIKey, "the answer shows the stored gate")

	_, route = putAppSettings(t, kipperv1.AppRoute{RequireAPIKey: true}, `{"require_api_key":false}`)
	assert.False(t, route.RequireAPIKey)
}

func TestSettings_AnUneditedAPIKeyGateKeepsTheStoredOne(t *testing.T) {
	// The console always sends require_api_key because API versions predating
	// no_auth_paths treat an omitted value as false.
	for name, tc := range map[string]struct {
		stored bool
		body   string
		want   bool
	}{
		"turned on elsewhere":  {true, `{"require_api_key":false,"path_lists_before":{"require_api_key":false}}`, true},
		"turned off elsewhere": {false, `{"require_api_key":true,"path_lists_before":{"require_api_key":true}}`, false},
		"turned off here":      {true, `{"require_api_key":false,"path_lists_before":{"require_api_key":true}}`, false},
		"turned on here":       {false, `{"require_api_key":true,"path_lists_before":{"require_api_key":false}}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			rec, route := putAppSettings(t, kipperv1.AppRoute{RequireAPIKey: tc.stored}, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tc.want, route.RequireAPIKey)
		})
	}
}

func TestSettings_AreNotSavedToARouteWithAnotherAddress(t *testing.T) {
	// A stale save could expose a path without authentication on a new route.
	route := kipperv1.AppRoute{Host: "shop.example.com", Path: "/v2", BasicAuth: true}
	for _, address := range []string{"staging.example.com/v2", "shop.example.com/", "/v2", ""} {
		rec, stored := putAppSettings(t, route, fmt.Sprintf(`{"route_address":%q,"path_lists_before":{},"no_auth_paths":["/hook"]}`, address))
		assert.Equal(t, http.StatusConflict, rec.Code, address)
		assert.Contains(t, rec.Body.String(), "address changed")
		assert.Empty(t, stored.NoAuthPaths, address)
	}

	rec, stored := putAppSettings(t, route, `{"route_address":"shop.example.com/v2","path_lists_before":{},"no_auth_paths":["/hook"]}`)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"/hook"}, stored.NoAuthPaths)

	app := &kipperv1.App{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: kipperv1.AppSpec{Route: &kipperv1.AppRoute{}}}
	s := &Settings{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	rec = httptest.NewRecorder()
	settingsRouter(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/shop/apps/web/settings", nil))
	assert.Contains(t, rec.Body.String(), `"route_address":"/"`, "a derived host is left empty")

	app.Spec.Route = nil
	s.CRClient = testCRClient(app)
	rec = httptest.NewRecorder()
	settingsRouter(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/projects/shop/apps/web/settings", nil))
	assert.Contains(t, rec.Body.String(), `"route_address":""`, "a client can tell that there was no route")
}

func openIngress(app *kipperv1.App, host string, paths ...string) *networkingv1.Ingress {
	yes, class, exact := true, "traefik", networkingv1.PathTypeExact
	rule := networkingv1.IngressRule{Host: host}
	rule.HTTP = &networkingv1.HTTPIngressRuleValue{}
	for _, p := range paths {
		rule.HTTP.Paths = append(rule.HTTP.Paths, networkingv1.HTTPIngressPath{Path: p, PathType: &exact}, networkingv1.HTTPIngressPath{Path: p + "/", PathType: &exact})
	}
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name: controllers.NoAuthPathsIngressName(app.Name), Namespace: app.Namespace,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kipper.run/v1alpha1", Kind: "App", Name: app.Name, UID: app.UID, Controller: &yes}},
		},
		Spec: networkingv1.IngressSpec{IngressClassName: &class, Rules: []networkingv1.IngressRule{rule}},
	}
}

func TestRoutesList_SeparatesPathsWithoutAuthentication(t *testing.T) {
	api := appWithRoute("team-test", "api", "team-test.kipper.run", "/api", 8080)
	api.UID = "uid-api"
	api.Spec.Route.BasicAuth, api.Spec.Route.Closed = true, true
	api.Spec.Route.PublicPaths = []string{"/health", "/hook"}
	api.Spec.Route.NoAuthPaths = []string{"/hook", "/late"}
	kube := fake.NewClientset(kipperNamespace(), openIngress(api, "team-test.kipper.run", "/api/hook", "/api/old"))

	entry := listRoutesWith(t, kube, api)[0].Routes[0]

	assert.True(t, entry.BasicAuth)
	assert.False(t, entry.RequireAPIKey)
	assert.Equal(t, []string{"/api/health"}, entry.PublicPaths, "a path in both lists is shown once, as open")
	assert.Equal(t, []internalpath.NoAuthPath{
		{Path: "/api/hook", State: internalpath.NoAuthOpen},
		{Path: "/api/late", State: internalpath.NoAuthPending},
		{Path: "/api/old", State: internalpath.NoAuthClosing},
	}, entry.NoAuthPaths)
}

func TestRoutesList_AClosedRouteWithAnOpenPathLeftIsNotUnpublished(t *testing.T) {
	api := appWithRoute("team-test", "api", "team-test.kipper.run", "/api", 8080)
	api.UID = "uid-api"
	api.Spec.Route.Closed = true
	assert.True(t, listRoutes(t, api)[0].Routes[0].Health.Unpublished)
	kube := fake.NewClientset(kipperNamespace(), openIngress(api, "team-test.kipper.run", "/api/hook"))
	assert.False(t, listRoutesWith(t, kube, api)[0].Routes[0].Health.Unpublished)
}

// An Ingress that cannot be read may still open a path under a refused prefix.
func TestRoutesList_AnUnreadableNoAuthIngressLeavesTheRefusalUnconfirmed(t *testing.T) {
	const host = "team-test.kipper.run"
	api := appWithRoute("team-test", "api", host, "/", 8080)
	api.UID = "uid-api"
	api.Spec.Route.InternalPaths = []string{"/admin"}
	exact, prefix, loose := networkingv1.PathTypeExact, networkingv1.PathTypePrefix, networkingv1.PathTypeImplementationSpecific
	deny := openIngress(api, host)
	deny.Name = controllers.InternalPathsIngressName(api.Name)
	deny.Annotations = map[string]string{
		"traefik.ingress.kubernetes.io/router.priority":    "100000",
		"traefik.ingress.kubernetes.io/router.middlewares": "team-test-api-internal-paths@kubernetescrd",
	}
	deny.Spec.Rules[0].HTTP.Paths = []networkingv1.HTTPIngressPath{
		{Path: "/admin", PathType: &exact}, {Path: "/admin/", PathType: &prefix}, {Path: "/admin;", PathType: &prefix},
		{Path: "/admin%2F", PathType: &loose}, {Path: "/admin%2f", PathType: &loose},
	}
	kube := fake.NewClientset(kipperNamespace(), deny)
	require.True(t, listRoutesWith(t, kube, api)[0].Routes[0].RefusalReady)

	kube.PrependReactor("get", "ingresses", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.GetAction).GetName() == controllers.NoAuthPathsIngressName("api") {
			return true, nil, assert.AnError
		}
		return false, nil, nil
	})
	api.Spec.Route.NoAuthPaths = []string{"/hook"}
	entry := listRoutesWith(t, kube, api)[0].Routes[0]
	assert.False(t, entry.RefusalReady)
	assert.True(t, entry.NoAuthUnread)
	assert.Equal(t, []internalpath.NoAuthPath{{Path: "/hook", State: internalpath.NoAuthUnknown}}, entry.NoAuthPaths)
}

// A stale tab may refer to a deleted app whose name has been reused.
func TestSettings_AreNotSavedToAnAppCreatedAgain(t *testing.T) {
	app := &kipperv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", UID: "uid-2"},
		Spec:       kipperv1.AppSpec{Route: &kipperv1.AppRoute{BasicAuth: true}},
	}
	s := &Settings{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	send := func(method, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		settingsRouter(s).ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/projects/shop/apps/web/settings", strings.NewReader(body)))
		return rec
	}
	paths := func() []string {
		var stored kipperv1.App
		require.NoError(t, s.CRClient.Get(context.Background(), crclient.ObjectKeyFromObject(app), &stored))
		return stored.Spec.Route.NoAuthPaths
	}

	rec := send(http.MethodPut, `{"app_uid":"uid-1","path_lists_before":{},"no_auth_paths":["/hook"]}`)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "created again")
	assert.Empty(t, paths())

	var read appSettings
	require.NoError(t, json.Unmarshal(send(http.MethodGet, "").Body.Bytes(), &read))
	assert.Equal(t, "uid-2", read.AppUID)
	assert.Equal(t, http.StatusOK, send(http.MethodPut, `{"app_uid":"uid-2","no_auth_paths":["/hook"]}`).Code)
	assert.Equal(t, []string{"/hook"}, paths())
}

func TestSettings_DoNotCreateARoute(t *testing.T) {
	app := &kipperv1.App{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}}
	s := &Settings{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	body := `{"path_lists_before":{"no_auth_paths":["/hook"]},"no_auth_paths":[]}`
	settingsRouter(s).ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/v1/projects/shop/apps/web/settings", strings.NewReader(body)))

	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "has no route")
	var stored kipperv1.App
	require.NoError(t, s.CRClient.Get(context.Background(), crclient.ObjectKeyFromObject(app), &stored))
	assert.Nil(t, stored.Spec.Route)
}

func TestRoutesList_ShowsAPathThatOutlivesItsRoute(t *testing.T) {
	list := func(reason string, owner types.UID) []routeGroupResponse {
		app := appWithRoute("team-test", "api", "", "", 8080)
		app.UID, app.Spec.Route = owner, nil
		live := openIngress(app, "old.example.com", "/hook")
		app.UID = "uid-api"
		app.Status.Conditions = []metav1.Condition{{Type: kipperv1.ConditionRouteReady, Status: metav1.ConditionFalse, Reason: reason}}
		return listRoutesWith(t, fake.NewClientset(kipperNamespace(), live), app)
	}

	groups := list("PathStillWithoutAuth", "uid-api")
	require.Len(t, groups, 1)
	assert.Equal(t, "old.example.com", groups[0].Host)
	require.Len(t, groups[0].Routes, 1)
	assert.True(t, groups[0].Routes[0].Leftover)
	assert.False(t, groups[0].Routes[0].Health.Unpublished)
	assert.Equal(t, []internalpath.NoAuthPath{{Path: "/hook", State: internalpath.NoAuthClosing}}, groups[0].Routes[0].NoAuthPaths)

	assert.Empty(t, list("PathStillWithoutAuth", "uid-of-an-earlier-app"))
	assert.Empty(t, list("Published", "uid-api"))
}
