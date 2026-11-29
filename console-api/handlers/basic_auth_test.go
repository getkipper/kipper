package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

func basicAuthCall(method, body string, params map[string]string) *http.Request {
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func routedApp() *kipperv1.App {
	return &kipperv1.App{
		ObjectMeta: metav1.ObjectMeta{Name: "docs", Namespace: "shop"},
		Spec:       kipperv1.AppSpec{Route: &kipperv1.AppRoute{Host: "docs.example.com"}},
	}
}

func TestBasicAuthSetStoresAHashedUserAndEnablesTheGate(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(routedApp())}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"s3cret-pass"}`, map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	secret, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	name, hash, _ := strings.Cut(strings.TrimSpace(string(secret.Data["users"])), ":")
	assert.Equal(t, "ana", name)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(hash), []byte("s3cret-pass")))

	var app kipperv1.App
	require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.True(t, app.Spec.Route.BasicAuth)
}

func TestBasicAuthSetRefusesAUsernameThatBreaksTheFile(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(routedApp())}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana:x","password":"s3cret-pass"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.Error(t, err)
}

func TestBasicAuthDeleteUserKeepsTheOthers(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(routedApp())}
	for _, body := range []string{`{"username":"ana","password":"pass-one"}`, `{"username":"ben","password":"pass-two"}`} {
		rec := httptest.NewRecorder()
		ba.Set(rec, basicAuthCall(http.MethodPut, body, map[string]string{"name": "shop", "app": "docs"}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	ba.Get(rec, basicAuthCall(http.MethodGet, "", map[string]string{"name": "shop", "app": "docs"}))
	assert.JSONEq(t, `{"enabled":true,"users":["ben"]}`, rec.Body.String())
}

func lockedApp() *kipperv1.App {
	app := routedApp()
	app.Spec.Route.BasicAuth = true
	return app
}

func TestBasicAuthDeleteUserOfAnUnknownUserChangesNothing(t *testing.T) {
	empty := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"}, Data: map[string][]byte{"users": []byte("")}}
	ba := &BasicAuth{Client: fake.NewClientset(empty), CRClient: testCRClient(lockedApp())}
	rec := httptest.NewRecorder()
	ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "nobody"}))
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	var app kipperv1.App
	require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.True(t, app.Spec.Route.BasicAuth, "the route must stay locked")
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestBasicAuthRefusesToEditASecretItDidNotWrite(t *testing.T) {
	typed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"username": []byte("ana"), "password": []byte("pass-one")},
	}
	ba := &BasicAuth{Client: fake.NewClientset(typed), CRClient: testCRClient(lockedApp())}

	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ben","password":"pass-two"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	stored, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, typed.Data, stored.Data)
}

func TestBasicAuthSetFillsASecretWithoutData(t *testing.T) {
	bare := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"}}
	ba := &BasicAuth{Client: fake.NewClientset(bare), CRClient: testCRClient(routedApp())}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestBasicAuthSetReportsAFailureToTurnTheGateOn(t *testing.T) {
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(routedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(context.Context, crclient.WithWatch, crclient.Object, ...crclient.UpdateOption) error {
			return assert.AnError
		}}).Build()
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: cr}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
}

func TestBasicAuthDeleteOfTheLastUserKeepsTheRouteLocked(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(routedApp())}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = httptest.NewRecorder()
	ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var app kipperv1.App
	require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.True(t, app.Spec.Route.BasicAuth, "the route must stay locked; only Remove all makes it public")
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))

	rec = httptest.NewRecorder()
	ba.Get(rec, basicAuthCall(http.MethodGet, "", map[string]string{"name": "shop", "app": "docs"}))
	assert.JSONEq(t, `{"enabled":true,"users":[]}`, rec.Body.String())
}

func TestBasicAuthGetNamesASecretItDoesNotEdit(t *testing.T) {
	typed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"username": []byte("ana"), "password": []byte("pass-one")},
	}
	ba := &BasicAuth{Client: fake.NewClientset(typed), CRClient: testCRClient(lockedApp())}
	rec := httptest.NewRecorder()
	ba.Get(rec, basicAuthCall(http.MethodGet, "", map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"enabled":true`)
	assert.Contains(t, rec.Body.String(), "kubernetes.io/basic-auth")
}

func TestBasicAuthSetForAMissingAppWritesNothing(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient()}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBasicAuthSetRefusesAPasswordBcryptCannotHash(t *testing.T) {
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(routedApp())}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"`+strings.Repeat("a", 73)+`"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "72")
}

func TestBasicAuthSetRetriesAConflictWhenTurningTheGateOn(t *testing.T) {
	conflicts := 1
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(routedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(kipperv1.GroupVersion.WithResource("apps").GroupResource(), "docs", assert.AnError)
			}
			return c.Update(ctx, obj, opts...)
		}}).Build()
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: cr}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var app kipperv1.App
	require.NoError(t, cr.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.True(t, app.Spec.Route.BasicAuth)
}

func TestBasicAuthGetReportsAFailedUsersRead(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError)
	})
	ba := &BasicAuth{Client: cs, CRClient: testCRClient(lockedApp())}
	rec := httptest.NewRecorder()
	ba.Get(rec, basicAuthCall(http.MethodGet, "", map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "a failed read must not look like an empty, locked list")
}

func TestBasicAuthDeleteUserReportsAFailedWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"conflict":  {apierrors.NewConflict(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError), http.StatusConflict},
		"forbidden": {apierrors.NewForbidden(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", ResourceVersion: "7"},
				Data: map[string][]byte{"users": []byte("ana:hash-a\nben:hash-b\n")}}
			cs := fake.NewClientset(users)
			var preconditions *metav1.Preconditions
			for _, verb := range []string{"update", "delete"} {
				cs.PrependReactor(verb, "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
					if d, ok := a.(k8stesting.DeleteActionImpl); ok {
						preconditions = d.GetDeleteOptions().Preconditions
					}
					return true, nil, tc.err
				})
			}
			ba := &BasicAuth{Client: cs, CRClient: testCRClient(lockedApp())}

			rec := httptest.NewRecorder()
			ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
			assert.Equal(t, tc.code, rec.Code, rec.Body.String())

			users.Data["users"] = []byte("ana:hash-a\n")
			require.NoError(t, cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), users, "shop"))
			rec = httptest.NewRecorder()
			ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
			assert.Equal(t, tc.code, rec.Code, rec.Body.String())
			require.NotNil(t, preconditions)
			require.NotNil(t, preconditions.ResourceVersion)
			assert.Equal(t, "7", *preconditions.ResourceVersion)
		})
	}
}

func TestBasicAuthDeleteTurnsTheGateOffAndDeletesTheUsers(t *testing.T) {
	users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"}, Data: map[string][]byte{"users": []byte("ana:hash-a\n")}}
	ba := &BasicAuth{Client: fake.NewClientset(users), CRClient: testCRClient(lockedApp())}
	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var app kipperv1.App
	require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.False(t, app.Spec.Route.BasicAuth)
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBasicAuthDeleteReportsWhatFailed(t *testing.T) {
	users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"}, Data: map[string][]byte{"users": []byte("ana:hash-a\n")}}

	t.Run("the Secret delete fails", func(t *testing.T) {
		cs := fake.NewClientset(users.DeepCopy())
		cs.PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError)
		})
		ba := &BasicAuth{Client: cs, CRClient: testCRClient(lockedApp())}
		rec := httptest.NewRecorder()
		ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Body.String(), "could not be deleted")
		var app kipperv1.App
		require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
		assert.False(t, app.Spec.Route.BasicAuth, "the gate is off before the Secret delete is tried")
	})

	t.Run("turning the gate off fails", func(t *testing.T) {
		cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(lockedApp()).
			WithInterceptorFuncs(interceptor.Funcs{Update: func(context.Context, crclient.WithWatch, crclient.Object, ...crclient.UpdateOption) error {
				return assert.AnError
			}}).Build()
		cs := fake.NewClientset(users.DeepCopy())
		ba := &BasicAuth{Client: cs, CRClient: cr}
		rec := httptest.NewRecorder()
		ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		_, err := cs.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
		assert.NoError(t, err, "the users stay while basic auth is still on")
	})
}

func TestBasicAuthGetReportsAFailedAppRead(t *testing.T) {
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(lockedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, crclient.WithWatch, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
			return assert.AnError
		}}).Build()
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: cr}
	rec := httptest.NewRecorder()
	ba.Get(rec, basicAuthCall(http.MethodGet, "", map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestBasicAuthDeleteRetriesAConflictWhenTurningTheGateOff(t *testing.T) {
	conflicts := 1
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(lockedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(kipperv1.GroupVersion.WithResource("apps").GroupResource(), "docs", assert.AnError)
			}
			return c.Update(ctx, obj, opts...)
		}}).Build()
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: cr}
	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var app kipperv1.App
	require.NoError(t, cr.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.False(t, app.Spec.Route.BasicAuth)
	assert.Zero(t, conflicts)
}

func TestBasicAuthDeleteOfAMissingAppDeletesLeftoverUsers(t *testing.T) {
	users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop"}, Data: map[string][]byte{"users": []byte("ana:hash-a\n")}}
	ba := &BasicAuth{Client: fake.NewClientset(users), CRClient: testCRClient()}
	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBasicAuthDeleteKeepsAUserAddedWhileTheGateTurnsOff(t *testing.T) {
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	cs := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", ResourceVersion: "7"},
		Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
	})
	// Another writer adds ben as soon as the flag goes off.
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(lockedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
			require.NoError(t, cs.Tracker().Update(secrets, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", ResourceVersion: "8"},
				Data:       map[string][]byte{"users": []byte("ana:hash-a\nben:hash-b\n")},
			}, "shop"))
			return c.Update(ctx, obj, opts...)
		}}).Build()
	cs.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		current, err := cs.Tracker().Get(secrets, "shop", "docs-basic-auth")
		require.NoError(t, err)
		want := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		if want != nil && want.ResourceVersion != nil && *want.ResourceVersion != current.(*corev1.Secret).ResourceVersion {
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError)
		}
		return false, nil, nil
	})
	ba := &BasicAuth{Client: cs, CRClient: cr}

	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))

	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	stored, err := cs.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err, "a user added meanwhile must not be deleted")
	assert.Contains(t, string(stored.Data["users"]), "ben:")
}

func TestBasicAuthSetMakesTheAppOwnItsUsers(t *testing.T) {
	app := routedApp()
	app.UID = "uid-1"
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	secret, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, secret.OwnerReferences, 1, "deleting the app must delete its users, so a re-created app starts locked")
	assert.Equal(t, "uid-1", string(secret.OwnerReferences[0].UID))
}

func TestBasicAuthSetRefusesUsersOwnedByAnEarlierApp(t *testing.T) {
	app := routedApp()
	app.UID = "uid-2"
	stale := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kipper.run/v1alpha1", Kind: "App", Name: "docs", UID: "uid-1"}}},
		Data: map[string][]byte{"users": []byte("ana:hash-a\n")},
	}
	ba := &BasicAuth{Client: fake.NewClientset(stale), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ben","password":"pass-two"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	secret, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "ana:hash-a\n", string(secret.Data["users"]))
}

func TestBasicAuthSetRefusesAnAppWithoutARoute(t *testing.T) {
	app := &kipperv1.App{ObjectMeta: metav1.ObjectMeta{Name: "docs", Namespace: "shop"}}
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	var got kipperv1.App
	require.NoError(t, ba.CRClient.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &got))
	assert.Nil(t, got.Spec.Route, "adding a user must not create a route")
	_, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBasicAuthDeleteUserReportsAFailedRead(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError)
	})
	ba := &BasicAuth{Client: cs, CRClient: testCRClient(lockedApp())}
	rec := httptest.NewRecorder()
	ba.DeleteUser(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs", "username": "ana"}))
	assert.Equal(t, http.StatusInternalServerError, rec.Code, "a failed read is not the same as no users")
}

func TestBasicAuthSetDoesNotLockAnAppCreatedAgainMeanwhile(t *testing.T) {
	app := routedApp()
	app.UID = "uid-1"
	cr := testCRClient(app)
	cs := fake.NewClientset()
	cs.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		var current kipperv1.App
		require.NoError(t, cr.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &current))
		require.NoError(t, cr.Delete(context.Background(), &current))
		again := routedApp()
		again.UID = "uid-2"
		require.NoError(t, cr.Create(context.Background(), again))
		return false, nil, nil
	})
	ba := &BasicAuth{Client: cs, CRClient: cr}

	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ana","password":"pass-one"}`, map[string]string{"name": "shop", "app": "docs"}))

	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var got kipperv1.App
	require.NoError(t, cr.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &got))
	assert.False(t, got.Spec.Route.BasicAuth, "the new app must not be locked by a user saved for the old one")
}

func TestBasicAuthSetWritesUsersAnotherControllerManages(t *testing.T) {
	app := routedApp()
	app.UID = "uid-1"
	sealed := []metav1.OwnerReference{{APIVersion: "bitnami.com/v1alpha1", Kind: "SealedSecret", Name: "docs-basic-auth", UID: "uid-sealed"}}
	users := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", OwnerReferences: sealed},
		Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
	}
	ba := &BasicAuth{Client: fake.NewClientset(users), CRClient: testCRClient(app)}
	rec := httptest.NewRecorder()
	ba.Set(rec, basicAuthCall(http.MethodPut, `{"username":"ben","password":"pass-two"}`, map[string]string{"name": "shop", "app": "docs"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	secret, err := ba.Client.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, sealed, secret.OwnerReferences)
}

func TestBasicAuthDeleteIsNotStoppedByAMetadataChange(t *testing.T) {
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	users := map[string][]byte{"users": []byte("ana:hash-a\n")}
	cs := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", ResourceVersion: "7"},
		Data:       users,
	})
	// The reconciler adopts the Secret while the flag goes off: new version, same users.
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(lockedApp()).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
			require.NoError(t, cs.Tracker().Update(secrets, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", ResourceVersion: "8",
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "kipper.run/v1alpha1", Kind: "App", Name: "docs", UID: "uid-1"}}},
				Data: users,
			}, "shop"))
			return c.Update(ctx, obj, opts...)
		}}).Build()
	cs.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		current, err := cs.Tracker().Get(secrets, "shop", "docs-basic-auth")
		require.NoError(t, err)
		want := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		if want != nil && want.ResourceVersion != nil && *want.ResourceVersion != current.(*corev1.Secret).ResourceVersion {
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "docs-basic-auth", assert.AnError)
		}
		return false, nil, nil
	})
	ba := &BasicAuth{Client: cs, CRClient: cr}

	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, err := cs.CoreV1().Secrets("shop").Get(context.Background(), "docs-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestBasicAuthDeleteRefusesAnAppCreatedAgainBetweenRetries(t *testing.T) {
	first := lockedApp()
	first.UID = "uid-1"
	replaced := false
	cr := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(first).
		WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.UpdateOption) error {
			if !replaced {
				// Another operator deletes the app and creates it again, locked.
				replaced = true
				require.NoError(t, c.Delete(ctx, lockedApp()))
				again := lockedApp()
				again.UID = "uid-2"
				require.NoError(t, c.Create(ctx, again))
				return apierrors.NewConflict(kipperv1.GroupVersion.WithResource("apps").GroupResource(), "docs", assert.AnError)
			}
			return c.Update(ctx, obj, opts...)
		}}).Build()
	ba := &BasicAuth{Client: fake.NewClientset(), CRClient: cr}

	rec := httptest.NewRecorder()
	ba.Delete(rec, basicAuthCall(http.MethodDelete, "", map[string]string{"name": "shop", "app": "docs"}))

	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var app kipperv1.App
	require.NoError(t, cr.Get(context.Background(), crclient.ObjectKey{Namespace: "shop", Name: "docs"}, &app))
	assert.True(t, app.Spec.Route.BasicAuth, "the app created again stays locked")
}
