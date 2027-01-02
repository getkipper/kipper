package twofa

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/uisessions"
)

func requireSignIn(h *Handler, required func(context.Context) (bool, error)) {
	kinds := map[schema.GroupVersionResource]string{}
	for resource, kind := range map[string]string{
		"useridentities": "UserIdentityList", "authrequests": "AuthRequestList", "authcodes": "AuthCodeList",
		"refreshtokens": "RefreshTokenList", "offlinesessionses": "OfflineSessionsList",
	} {
		kinds[schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: resource}] = kind
	}
	h.SignIn = &SignIn{ //nolint:gosec // an issuer address, not a credential
		Store: h.Store, Issuer: h.Issuer, TokenIssuer: "https://dex.example.com/dex", Required: required,
		Dex: &signinfactor.Store{Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)},
	}
}

func always(answer bool) func(context.Context) (bool, error) {
	return func(context.Context) (bool, error) { return answer, nil }
}

func TestFactorSurvivesADomainChange(t *testing.T) {
	h := newTestHandler(t)
	before := testClaims("admin@example.com")
	enrollAndConfirm(t, h, before)

	after := testClaims("admin@example.org")
	after.Issuer = "https://dex.example.org/dex"
	state, _, _, err := h.StatusFor(context.Background(), after)
	require.NoError(t, err)
	assert.Equal(t, "active", state)

	seedBootstrap(t, h, after.Email, "HOST-CODE-5678")
	rec := doRequest(h.EnrollHandler, after, map[string]string{"bootstrap_code": "HOST-CODE-5678"})
	assert.Equal(t, http.StatusConflict, rec.Code, "a second device must not replace the first without its code")

	other := testClaims("dev@example.com")
	other.Subject = signinfactor.Subject("u1", "local")
	state, _, _, err = h.StatusFor(context.Background(), other)
	require.NoError(t, err)
	assert.Equal(t, "absent", state)
}

func TestMoveKeepsTheDeviceForTheNewUserID(t *testing.T) {
	ctx := context.Background()
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	before := signinfactor.Account{Email: "admin@example.com"}
	after := signinfactor.Account{Email: "admin@example.com", UserID: "u9"}
	enrollAndConfirm(t, h, h.SignIn.claims(before))

	require.NoError(t, h.SignIn.Move(ctx, before, after))
	for account, want := range map[signinfactor.Account]string{before: "absent", after: "active"} {
		state, _, _, err := h.StatusFor(ctx, h.SignIn.claims(account))
		require.NoError(t, err)
		assert.Equal(t, want, state, "user ID %q", account.UserID)
	}
	require.NoError(t, h.SignIn.Move(ctx, before, after), "an account without a factor has nothing to move")
}

func TestForgetRemovesTheFactor(t *testing.T) {
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	account := signinfactor.Account{Email: "admin@example.com", UserID: "u1"}
	claims := h.SignIn.claims(account)
	enrollAndConfirm(t, h, claims)
	require.NoError(t, h.SignIn.Forget(context.Background(), account))
	state, _, _, err := h.StatusFor(context.Background(), claims)
	require.NoError(t, err)
	assert.Equal(t, "absent", state)
	require.NoError(t, h.SignIn.Forget(context.Background(), account), "a second removal has nothing to do")
}

func TestNothingReachesDexWhileSignInNeedsNoCode(t *testing.T) {
	h := newTestHandler(t)
	requireSignIn(h, always(false))
	enrollAndConfirm(t, h, testClaims("admin@example.com"))
	assert.Empty(t, h.SignIn.Dex.Client.(*dynamicfake.FakeDynamicClient).Actions())

	rec := doRequest(h.WithPassword(h.EnrollHandler), nil, map[string]string{"email": "admin@example.com", "password": "x"})
	assert.Equal(t, http.StatusNotFound, rec.Code)

	rec = httptest.NewRecorder()
	(&CodePage{Handler: h, SetupURL: setupURL}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dex/mfa?req=abc", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, h.SignIn.Dex.Client.(*dynamicfake.FakeDynamicClient).Actions())
}

func TestDailyLimitOutlastsASuccessfulSignIn(t *testing.T) {
	l := newRateLimiter()
	locked := false
	for range dailyLimitMax {
		locked = l.recordFailure("k")
		l.reset("k")
	}
	assert.True(t, locked, "reaching the daily limit must raise an alert")
	assert.Greater(t, l.wait("k"), 23*time.Hour)
	assert.Zero(t, l.wait("other"))
	l.forgive("k")
	assert.Zero(t, l.wait("k"))
}

func TestCodePageRefusesWhatItCannotAttribute(t *testing.T) {
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	dex := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the request reached Dex")
	}))
	defer dex.Close()
	dexURL, err := url.Parse(dex.URL)
	require.NoError(t, err)
	page := &CodePage{Handler: h, Dex: dexURL, SetupURL: setupURL}

	for name, tc := range map[string]struct {
		method, target, body string
		want                 int
	}{
		"unknown request":        {http.MethodPost, "/dex/mfa/totp?req=abc&hmac=x", "totp=000000", http.StatusBadRequest},
		"request named twice":    {http.MethodPost, "/dex/mfa/totp?req=abc&req=def", "totp=000000", http.StatusBadRequest},
		"no request":             {http.MethodGet, "/dex/mfa", "", http.StatusBadRequest},
		"request with a path":    {http.MethodGet, "/dex/mfa?req=../secrets", "", http.StatusBadRequest},
		"security key":           {http.MethodPost, "/dex/mfa/webauthn/register/begin?req=abc", "", http.StatusNotFound},
		"encoded path":           {http.MethodPost, "/dex/mfa%2Ftotp?req=abc", "totp=000000", http.StatusNotFound},
		"another request method": {http.MethodPut, "/dex/mfa/totp?req=abc", "totp=000000", http.StatusNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			page.ServeHTTP(rec, r)
			assert.Equal(t, tc.want, rec.Code)
		})
	}
}

// failingWriter is a browser that hangs up before the answer arrives.
type failingWriter struct{ http.ResponseWriter }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("connection closed") }

func TestCodePageCountsOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		answer, failures int
		hangUp, leaves   bool
		down             bool
	}{
		"wrong code":                   {answer: http.StatusOK, failures: 1},
		"wrong code, browser hangs up": {answer: http.StatusOK, failures: 1, hangUp: true},
		"right code":                   {answer: http.StatusSeeOther},
		"right code, browser hangs up": {answer: http.StatusSeeOther, hangUp: true},
		"right code, browser is gone":  {answer: http.StatusSeeOther, leaves: true},
		"Dex fails to check the code":  {answer: http.StatusInternalServerError},
		"Dex is not running":           {down: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHandler(t)
			requireSignIn(h, always(true))
			account := signinfactor.Account{Email: "admin@example.com", UserID: "u1"}
			claims := h.SignIn.claims(account)
			secret := enrollAndConfirm(t, h, claims)
			used := time.Now().Unix()/30 + 5
			require.NoError(t, h.SignIn.Dex.Set(context.Background(), account, secret, h.Issuer, used))
			_, err := h.SignIn.Dex.Client.Resource(schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: "authrequests"}).
				Namespace("dex").Create(context.Background(), &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "dex.coreos.com/v1", "kind": "AuthRequest", "metadata": map[string]interface{}{"name": "abc"},
				"loggedIn": true, "connectorID": "local", "claims": map[string]interface{}{"userID": "u1", "email": account.Email},
			}}, metav1.CreateOptions{})
			require.NoError(t, err)
			browser, leave := context.WithCancel(context.Background())
			defer leave()
			dex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.leaves {
					leave()
					select {
					case <-r.Context().Done():
					case <-time.After(200 * time.Millisecond):
					}
				}
				w.WriteHeader(tc.answer)
				_, _ = w.Write([]byte("page"))
			}))
			defer dex.Close()
			dexURL, err := url.Parse(dex.URL)
			require.NoError(t, err)
			page := &CodePage{Handler: h, Dex: dexURL, SetupURL: setupURL}
			if tc.down {
				dex.Close()
			}

			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.hangUp {
					w = failingWriter{w}
				}
				page.ServeHTTP(w, r.WithContext(browser))
			}))
			front.Config.ErrorLog = log.New(io.Discard, "", 0)
			defer front.Close()
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.PostForm(front.URL+"/dex/mfa/totp?req=abc&hmac=x", url.Values{"totp": {"000000"}})
			if err == nil {
				_ = resp.Body.Close()
			}
			key, err := userKey(claims)
			require.NoError(t, err)
			defer h.Store.lock(key)()
			assert.Len(t, h.limiter.failures[key], tc.failures)
			f, _, err := h.Store.find(context.Background(), key, claims.Subject)
			require.NoError(t, err)
			assert.Equal(t, tc.answer == http.StatusSeeOther, int64(f.LastCounter) == used, "an accepted code is used up everywhere") //nolint:gosec // a time step fits
		})
	}
}

func TestPrepareGoesOnPastAnUnreadableFactor(t *testing.T) {
	ctx := context.Background()
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	broken := signinfactor.Account{Email: "dev@example.com", UserID: "u1"}
	account := signinfactor.Account{Email: "admin@example.com", UserID: "u2"}
	enrollAndConfirm(t, h, h.SignIn.claims(broken))
	enrollAndConfirm(t, h, h.SignIn.claims(account))
	key, err := userKey(h.SignIn.claims(broken))
	require.NoError(t, err)
	secret, err := h.Store.Client.CoreV1().Secrets(factorNamespace).Get(ctx, factorSecretName(key), metav1.GetOptions{})
	require.NoError(t, err)
	secret.Data["factor"] = []byte("not json")
	_, err = h.Store.Client.CoreV1().Secrets(factorNamespace).Update(ctx, secret, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.ErrorContains(t, h.SignIn.Prepare(ctx, []signinfactor.Account{broken, account}), broken.Email)
	_, err = h.SignIn.Dex.Client.Resource(schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: "useridentities"}).
		Namespace("dex").Get(ctx, signinfactor.IdentityName(account.UserID, signinfactor.LocalConnector), metav1.GetOptions{})
	assert.NoError(t, err, "the second account must be prepared as well")
}

func TestRememberCodeNeedsDexsRecordOfIt(t *testing.T) {
	ctx := context.Background()
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	account := signinfactor.Account{Email: "admin@example.com", UserID: "u1"}
	enrollAndConfirm(t, h, h.SignIn.claims(account))
	key, err := userKey(h.SignIn.claims(account))
	require.NoError(t, err)

	for _, confirmed := range []bool{false, true} {
		require.Error(t, h.SignIn.rememberCode(ctx, account, key, confirmed), "the identity is gone")
	}
	require.NoError(t, h.SignIn.Prepare(ctx, []signinfactor.Account{account}))
	require.Error(t, h.SignIn.rememberCode(ctx, account, key, false), "Dex holds the code from before")
	require.NoError(t, h.SignIn.rememberCode(ctx, account, key, true), "the code of a confirmed sign-in is recorded already")

	// A retry must save the counter if the first write failed after Dex accepted the code.
	f, stored, err := h.Store.get(ctx, key)
	require.NoError(t, err)
	recorded := f.LastCounter
	f.LastCounter--
	require.NoError(t, h.Store.update(ctx, stored, f))
	require.NoError(t, h.SignIn.rememberCode(ctx, account, key, true))
	f, _, err = h.Store.get(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, recorded, f.LastCounter, "sending the code again must record it")
}

func TestEndSessionsIncludesServiceUIs(t *testing.T) {
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	ended := 0
	h.SignIn.EndUISessions = func(context.Context) error { ended++; return nil }
	require.NoError(t, h.SignIn.EndSessions(context.Background()))
	assert.Equal(t, 1, ended)
}

func TestReplacingADeviceEndsTheSessionsOfItsAccount(t *testing.T) {
	ctx := context.Background()
	tokens := schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: "refreshtokens"}
	for name, tc := range map[string]struct {
		required, listFails bool
		status              int
		left                []string
	}{
		"codes at sign-in":       {required: true, status: http.StatusOK, left: []string{"other"}},
		"password alone":         {status: http.StatusOK, left: []string{"mine", "other"}},
		"sessions could not end": {required: true, listFails: true, status: http.StatusServiceUnavailable, left: []string{"mine", "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHandler(t)
			requireSignIn(h, always(tc.required))
			claims := testClaims("dev@example.com")
			claims.Subject = signinfactor.Subject("u1", "local")
			secret := enrollAndConfirm(t, h, claims)
			dex := h.SignIn.Dex.Client.(*dynamicfake.FakeDynamicClient)
			for token, userID := range map[string]string{"mine": "u1", "other": "u2"} {
				_, err := dex.Resource(tokens).Namespace("dex").Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "dex.coreos.com/v1", "kind": "RefreshToken", "metadata": map[string]interface{}{"name": token},
					"connectorID": "local", "claims": map[string]interface{}{"userID": userID},
				}}, metav1.CreateOptions{})
				require.NoError(t, err)
				_, err = h.Store.Client.CoreV1().Secrets(uisessions.Namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: token, Labels: map[string]string{uisessions.SubjectLabel: uisessions.Hash(signinfactor.Subject(userID, "local"))}}}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			if tc.listFails {
				dex.PrependReactor("list", "authrequests", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("down") })
			}

			rec := doRequest(h.ResetHandler, claims, map[string]string{"code": totpCode(secret, nowCounter()+1)})
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			state, _, _, err := h.StatusFor(ctx, claims)
			require.NoError(t, err)
			assert.Equal(t, tc.listFails, state == factorStateActive, "without an answer the old device has to stay")

			list, err := dex.Resource(tokens).Namespace("dex").List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			var left, services []string
			for _, item := range list.Items {
				left = append(left, item.GetName())
			}
			assert.ElementsMatch(t, tc.left, left)
			records, err := h.Store.Client.CoreV1().Secrets(uisessions.Namespace).List(ctx, metav1.ListOptions{LabelSelector: uisessions.SubjectLabel})
			require.NoError(t, err)
			for _, item := range records.Items {
				services = append(services, item.Name)
			}
			assert.ElementsMatch(t, tc.left, services)
		})
	}
}

func TestVerifySignInChange(t *testing.T) {
	ctx := context.Background()
	h := newTestHandler(t)
	claims := testClaims("admin@example.com")
	requireSignIn(h, always(false))
	require.NoError(t, h.VerifySignInChange(ctx, claims, ""), "no code is needed while the sign-in asks for none")

	requireSignIn(h, always(true))
	require.Error(t, h.VerifySignInChange(ctx, claims, "123456"), "an account without a device")
	secret := enrollAndConfirm(t, h, claims)
	require.Error(t, h.VerifySignInChange(ctx, claims, ""))
	code := codeNow(secret, 1)
	require.NoError(t, h.VerifySignInChange(ctx, claims, code), "a device counts from its first day")
	require.Error(t, h.VerifySignInChange(ctx, claims, code), "a code works once")
}

func TestPasswordPageLetsOneAccountSignIn(t *testing.T) {
	ctx := context.Background()
	h := newTestHandler(t)
	requireSignIn(h, always(true))
	requests := h.SignIn.Dex.Client.Resource(schema.GroupVersionResource{Group: "dex.coreos.com", Version: "v1", Resource: "authrequests"}).Namespace("dex")
	_, err := requests.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dex.coreos.com/v1", "kind": "AuthRequest", "metadata": map[string]interface{}{"name": "abc"},
		"loggedIn": false, "connectorID": "local",
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = requests.Create(ctx, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "dex.coreos.com/v1", "kind": "AuthRequest", "metadata": map[string]interface{}{"name": "ghi"},
		"loggedIn": true, "connectorID": "local", "claims": map[string]interface{}{"email": "ſam@example.com"},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)
	dex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		request, err := requests.Get(r.Context(), "abc", metav1.GetOptions{})
		if err == nil {
			request.Object["loggedIn"] = true
			request.Object["claims"] = map[string]interface{}{"email": r.FormValue("login")}
			_, err = requests.Update(r.Context(), request, metav1.UpdateOptions{})
		}
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusSeeOther)
	}))
	defer dex.Close()
	dexURL, err := url.Parse(dex.URL)
	require.NoError(t, err)
	page := &CodePage{Handler: h, Dex: dexURL, SetupURL: setupURL}
	login := func(target, email string) int {
		r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(url.Values{"login": {email}, "password": {"x"}}.Encode()))
		rec := httptest.NewRecorder()
		page.ServeHTTP(rec, r)
		return rec.Code
	}

	assert.Equal(t, http.StatusConflict, login("/dex/auth/local/login?state=ghi", "sam@example.com"), "Dex has these as two accounts")

	statuses := make(chan int, 2)
	for _, email := range []string{"a@example.com", "b@example.com"} {
		go func() { statuses <- login("/dex/auth/local/login?state=abc", email) }()
	}
	assert.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusConflict}, []int{<-statuses, <-statuses})

	for name, target := range map[string]string{
		"unknown sign-in":   "/dex/auth/local/login?state=def",
		"no sign-in":        "/dex/auth/local/login",
		"path in the state": "/dex/auth/local/login?state=x/../abc",
		"two sign-ins":      "/dex/auth/local/login?state=def&state=abc",
	} {
		assert.Equal(t, http.StatusBadRequest, login(target, "b@example.com"), name)
	}
}
