package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

func TestAnAdminCannotActInASystemNamespace(t *testing.T) {
	const admin = "root@test.com"
	tokenFor := dexStandIn(t)
	secret := func(namespace string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "app-api-secrets", Namespace: namespace},
			Data:       map[string][]byte{"TOKEN": []byte("synthetic-value")},
		}
	}
	clientset := fake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kipper-system"}},
		shopProdNamespace(), secret("kipper-system"), secret("shop-prod"),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "kipper-users", Namespace: "kipper-system"},
			Data:       map[string]string{"users": `{"` + admin + `":"admin"}`},
		},
	)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{kipperv1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	app := func(namespace string) *kipperv1.App {
		return &kipperv1.App{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: namespace}}
	}
	crClient := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&kipperv1.Project{
			ObjectMeta: metav1.ObjectMeta{Name: "shop"},
			Status: kipperv1.ProjectStatus{NamespaceClaims: []kipperv1.NamespaceClaim{
				{Name: "shop-prod", UID: "the-namespace"},
			}},
		},
		shopProdNamespace(), app("shop-prod"), app("kipper-system"),
	).Build()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	router := buildRouter(ctx, clientset, dynfake.NewSimpleDynamicClient(scheme),
		&rest.Config{Host: "https://127.0.0.1:6443"}, crClient)

	call := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		token := tokenFor(admin)
		req.Header.Set("Authorization", "Bearer "+token)
		if strings.HasPrefix(path, "/api/v1/terminal/") {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Protocol", "kipper.auth, "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for _, route := range []struct{ method, path string }{
		{"GET", "/api/v1/terminal/NS/api"},
		{"GET", "/api/v1/projects/NS/apps/api/secrets/TOKEN"},
		{"GET", "/api/v1/projects/NS/apps/api/env"},
		{"DELETE", "/api/v1/projects/NS/apps/api/"},
		{"DELETE", "/api/v1/services/db?namespace=NS"},
	} {
		path := strings.Replace(route.path, "NS", "kipper-system", 1)
		rec := call(route.method, path)
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "synthetic-value") {
			t.Errorf("%s %s as an admin = %d, want 403", route.method, path, rec.Code)
		}
	}
	if rec := call("GET", "/api/v1/resources/usage?namespace=kipper-system&selector=app%3Dconsole-api"); rec.Code == http.StatusForbidden {
		t.Error("the platform page must keep showing an admin what a component uses")
	}
	for _, path := range []string{"/api/v1/terminal/shop-prod/api", "/api/v1/projects/shop-prod/apps/api/secrets/TOKEN"} {
		if rec := call("GET", path); rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
			t.Errorf("GET %s as an admin = %d, want it let through", path, rec.Code)
		}
	}
}
