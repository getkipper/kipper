package twofa

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/getkipper/kipper/console-api/internal/apiservertest"
	"github.com/getkipper/kipper/console-api/internal/dextest"
	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

const (
	signInPassword = "correct horse battery staple"
	setupURL       = "https://console.example.com/two-factor-setup"
	cliRedirect    = "http://localhost:18741/callback"
	pkceVerifier   = "0123456789012345678901234567890123456789012345678901"
)

var formAction = regexp.MustCompile(`<form method="post" action="([^"]*)"`)

// signIn is one browser signing in to the CLI client.
type signIn struct {
	t      *testing.T
	client *http.Client
	page   string
	action string
	final  *url.URL

	sentToSetup bool
	status      int
	hold        bool
}

// codePageTransport sends Dex's password form and code page through Kipper, as the Ingress does.
type codePageTransport struct{ page http.Handler }

func (c codePageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if c.page == nil || (!strings.HasPrefix(r.URL.Path, codePagePath) && !strings.HasPrefix(r.URL.Path, loginFormPath)) {
		return http.DefaultTransport.RoundTrip(r)
	}
	in := r.Clone(r.Context())
	if in.Body == nil {
		in.Body = http.NoBody
	}
	in.Host = r.URL.Host
	rec := httptest.NewRecorder()
	c.page.ServeHTTP(rec, in)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// refuseUpdates simulates an API server that stalls on PUT until the request expires.
type refuseUpdates struct{ next http.RoundTripper }

func (u refuseUpdates) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut {
		<-r.Context().Done()
		return nil, errors.New("the API server is unavailable")
	}
	return u.next.RoundTrip(r)
}

func newSignIn(t *testing.T, issuer string) *signIn {
	t.Helper()
	return newSignInThrough(t, nil, issuer, "local")
}

func newSignInThrough(t *testing.T, page http.Handler, issuer, connector string) *signIn {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	s := &signIn{t: t}
	s.client = &http.Client{Jar: jar, Transport: codePageTransport{page}, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		// Stop at the redirect so the test can inspect the response.
		if s.hold {
			return http.ErrUseLastResponse
		}
		if strings.HasPrefix(r.URL.String(), setupURL) {
			s.sentToSetup = true
			return http.ErrUseLastResponse
		}
		if strings.HasPrefix(r.URL.String(), cliRedirect) {
			s.final = r.URL
			return http.ErrUseLastResponse
		}
		return nil
	}}
	challenge := sha256.Sum256([]byte(pkceVerifier))
	query := url.Values{
		"client_id": {"kipper-cli"}, "redirect_uri": {cliRedirect}, "response_type": {"code"},
		"scope": {"openid email offline_access"}, "state": {"state"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	resp, err := s.client.Get(issuer + "/auth/" + connector + "?" + query.Encode())
	s.read(resp, err)
	return s
}

func (s *signIn) read(resp *http.Response, err error) {
	s.t.Helper()
	require.NoError(s.t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(s.t, err)
	s.page, s.action, s.status = string(body), "", resp.StatusCode
	if m := formAction.FindStringSubmatch(s.page); m != nil {
		action, err := resp.Request.URL.Parse(html.UnescapeString(m[1]))
		require.NoError(s.t, err)
		s.action = action.String()
	}
}

func (s *signIn) post(form url.Values) {
	s.t.Helper()
	require.NotEmpty(s.t, s.action, "the page has no form:\n%s", s.page)
	resp, err := s.client.PostForm(s.action, form)
	s.read(resp, err)
}

func (s *signIn) password(email string) {
	s.t.Helper()
	s.post(url.Values{"login": {email}, "password": {signInPassword}})
}

func (s *signIn) code(code string) {
	s.t.Helper()
	s.post(url.Values{"totp": {code}})
}

func (s *signIn) asksForCode() bool { return strings.Contains(s.page, `name="totp"`) }
func (s *signIn) showsQRCode() bool { return strings.Contains(s.page, "data:image/png") }

// requestToken calls Dex's token endpoint and returns the response fields.
func requestToken(t *testing.T, issuer string, form url.Values) (int, map[string]interface{}) {
	t.Helper()
	form.Set("client_id", "kipper-cli")
	resp, err := http.PostForm(issuer+"/token", form) //nolint:gosec,noctx // local test server
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	fields := map[string]interface{}{}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&fields))
	return resp.StatusCode, fields
}

func (s *signIn) exchange(issuer string) map[string]interface{} {
	s.t.Helper()
	require.NotNil(s.t, s.final, "the sign-in did not finish:\n%s", s.page)
	status, tokens := requestToken(s.t, issuer, url.Values{
		"grant_type": {"authorization_code"}, "code": {s.final.Query().Get("code")},
		"redirect_uri": {cliRedirect}, "code_verifier": {pkceVerifier},
	})
	require.Equal(s.t, http.StatusOK, status, "%v", tokens)
	return tokens
}

func subjectOf(t *testing.T, tokens map[string]interface{}) string {
	t.Helper()
	parts := strings.Split(tokens["id_token"].(string), ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims struct {
		Subject string `json:"sub"`
	}
	require.NoError(t, json.Unmarshal(raw, &claims))
	return claims.Subject
}

func codeNow(secret []byte, steps int) string {
	return totpCode(secret, uint64(time.Now().Unix()/30+int64(steps))) //nolint:gosec // the current time is positive
}

// The factor and configuration that Kipper writes must work with the Dex
// release kip installs, because Dex's storage format is not a public contract.
func TestDexAsksForTheFactorKipperEnrolled(t *testing.T) {
	cfg := apiservertest.Start(t)
	hash, err := bcrypt.GenerateFromPassword([]byte(signInPassword), bcrypt.DefaultCost)
	require.NoError(t, err)

	var dexConfig string
	dex := dextest.Start(t, cfg, func(issuer, listen, kubeconfig string) string {
		c, err := dexcfg.Load(fmt.Sprintf(`issuer: %s
storage: {type: kubernetes, config: {kubeConfigFile: %s}}
web: {http: %s}
enablePasswordDB: true
oauth2: {skipApprovalScreen: true}
connectors:
- {type: mockCallback, id: sso, name: SSO}
staticClients:
- {id: kipper-cli, name: Kipper CLI, public: true, redirectURIs: ["%s"]}
staticPasswords:
- {email: admin@example.com, hash: "%s", username: admin}
- {email: dev@example.com, hash: "%s", username: dev, userID: u1}
- {email: new@example.com, hash: "%s", username: new, userID: u2}
`, issuer, kubeconfig, listen, cliRedirect, hash, hash, hash))
		require.NoError(t, err)
		c.RequireTwoFactor("example.com")
		out, err := c.Marshal()
		require.NoError(t, err)
		dexConfig = out
		return out
	})
	client, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	store := &signinfactor.Store{Client: client}
	ctx := context.Background()
	admin := signinfactor.Account{Email: "admin@example.com"}
	dev := signinfactor.Account{Email: "dev@example.com", UserID: "u1"}
	secret, err := newTOTPSecret()
	require.NoError(t, err)
	require.NoError(t, store.Set(ctx, admin, secret, "example.com", 0))
	require.NoError(t, store.Lock(ctx, dev))

	t.Run("the enrolled device signs in once per code", func(t *testing.T) {
		s := newSignIn(t, dex.Issuer)
		s.password(admin.Email)
		require.True(t, s.asksForCode(), s.page)
		assert.False(t, s.showsQRCode())
		s.code("000000")
		require.Nil(t, s.final)
		used := codeNow(secret, 0)
		s.code(used)
		tokens := s.exchange(dex.Issuer)
		assert.Equal(t, signinfactor.Subject("", "local"), subjectOf(t, tokens))

		counter, err := store.LastUsedCounter(ctx, admin)
		require.NoError(t, err)
		assert.NotZero(t, counter)
		require.NoError(t, store.Set(ctx, admin, secret, "example.com", 0))

		replay := newSignIn(t, dex.Issuer)
		replay.password(admin.Email)
		replay.code(used)
		assert.Nil(t, replay.final, "a used code must not sign in again")
	})

	t.Run("a locked account gets no QR code", func(t *testing.T) {
		s := newSignIn(t, dex.Issuer)
		s.password(dev.Email)
		require.True(t, s.asksForCode(), s.page)
		assert.False(t, s.showsQRCode(), "anyone with the password could enroll a device")
		s.code(codeNow(secret, 0))
		assert.Nil(t, s.final)
	})

	t.Run("enrolling replaces the lock", func(t *testing.T) {
		require.NoError(t, store.Set(ctx, dev, secret, "example.com", 0))
		s := newSignIn(t, dex.Issuer)
		s.password(dev.Email)
		s.code(codeNow(secret, 0))
		tokens := s.exchange(dex.Issuer)
		assert.Equal(t, signinfactor.Subject("u1", "local"), subjectOf(t, tokens))
	})

	t.Run("ending sessions stops refreshes until the next sign-in", func(t *testing.T) {
		s := newSignIn(t, dex.Issuer)
		s.password(dev.Email)
		s.code(codeNow(secret, 1))
		tokens := s.exchange(dex.Issuer)
		refresh := func(token interface{}) (int, map[string]interface{}) {
			return requestToken(t, dex.Issuer, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token.(string)}})
		}
		status, tokens := refresh(tokens["refresh_token"])
		require.Equal(t, http.StatusOK, status, "%v", tokens)

		require.NoError(t, store.EndLocalSessions(ctx))
		status, _ = refresh(tokens["refresh_token"])
		assert.NotEqual(t, http.StatusOK, status)
	})

	clientset, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	_, err = clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: factorNamespace}}, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = clientset.CoreV1().ConfigMaps("dex").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "dex-config"}, Data: map[string]string{"config.yaml": dexConfig},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	h := NewHandler(&Store{Client: clientset}, "example.com", nil)
	h.SignIn = &SignIn{Store: h.Store, Dex: store, Issuer: "example.com", TokenIssuer: dex.Issuer,
		Required: func(context.Context) (bool, error) { return true, nil }}
	dexURL, err := url.Parse(dex.Issuer)
	require.NoError(t, err)
	page := &CodePage{Handler: h, Dex: &url.URL{Scheme: dexURL.Scheme, Host: dexURL.Host}, SetupURL: setupURL}

	t.Run("single sign-on is left to the provider", func(t *testing.T) {
		s := newSignInThrough(t, page, dex.Issuer, "sso")
		assert.False(t, s.asksForCode())
		s.exchange(dex.Issuer)
	})

	newcomer := signinfactor.Account{Email: "new@example.com", UserID: "u2"}
	setup := func(step http.HandlerFunc, fields map[string]string) (int, map[string]interface{}) {
		t.Helper()
		body := map[string]string{"email": newcomer.Email, "password": signInPassword}
		for k, v := range fields {
			body[k] = v
		}
		rec := doRequest(h.WithPassword(step), nil, body)
		answer := map[string]interface{}{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
		return rec.Code, answer
	}
	deviceSecret := func() []byte {
		t.Helper()
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		f, _, err := h.Store.get(ctx, key)
		require.NoError(t, err)
		return f.Secret
	}
	var recoveryCode, used string

	t.Run("an account without a device is sent to the setup page", func(t *testing.T) {
		s := newSignInThrough(t, page, dex.Issuer, "local")
		s.password(newcomer.Email)
		assert.True(t, s.sentToSetup, s.page)
		assert.False(t, s.showsQRCode())
	})

	t.Run("setting up a device takes the password and a code from the host", func(t *testing.T) {
		seedBootstrap(t, h, newcomer.Email, "HOST-CODE-1234")
		status, _ := setup(h.EnrollHandler, map[string]string{"bootstrap_code": "HOST-CODE-1234", "password": "wrong"})
		require.Equal(t, http.StatusForbidden, status)
		status, _ = setup(h.EnrollHandler, map[string]string{"bootstrap_code": "WRONG"})
		require.Equal(t, http.StatusForbidden, status)
		status, answer := setup(h.EnrollHandler, map[string]string{"bootstrap_code": "HOST-CODE-1234"})
		require.Equal(t, http.StatusOK, status, "%v", answer)
		confirmed := codeNow(deviceSecret(), 0)
		status, answer = setup(h.ConfirmHandler, map[string]string{"code": confirmed})
		require.Equal(t, http.StatusOK, status, "%v", answer)
		recoveryCode = answer["recovery_codes"].([]interface{})[0].(string)

		s := newSignInThrough(t, page, dex.Issuer, "local")
		s.password(newcomer.Email)
		require.True(t, s.asksForCode(), s.page)
		s.code("000000")
		require.Nil(t, s.final)
		require.True(t, s.asksForCode(), s.page)
		s.code(confirmed)
		require.Nil(t, s.final, "the code that confirmed the device must not sign in")
		s.code(codeNow(deviceSecret(), 1))
		assert.Equal(t, signinfactor.Subject("u2", "local"), subjectOf(t, s.exchange(dex.Issuer)))
	})

	t.Run("a sign-in stays with the account that started it", func(t *testing.T) {
		// Reset both stores so the test can reuse the current code without waiting.
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		f, stored, err := h.Store.get(ctx, key)
		require.NoError(t, err)
		f.LastCounter = 0
		require.NoError(t, h.Store.update(ctx, stored, f))
		require.NoError(t, store.Remove(ctx, newcomer))

		s := newSignInThrough(t, page, dex.Issuer, "local")
		passwordForm := s.action
		s.password(newcomer.Email)
		s.action, s.hold = passwordForm, true
		s.password(admin.Email)
		assert.Equal(t, http.StatusConflict, s.status)

		s.hold = false
		s.action = passwordForm
		s.password(newcomer.Email)
		require.True(t, s.asksForCode(), "the same account can enter its password again:\n%s", s.page)
		s.hold = true
		used = codeNow(deviceSecret(), 1)
		s.code(used)
		require.Equal(t, http.StatusSeeOther, s.status)
		s.hold = false
		s.action = passwordForm
		s.password(admin.Email)
		assert.Nil(t, s.final, "one account's code must not sign in another")
	})

	t.Run("a code used at sign-in authorizes nothing else", func(t *testing.T) {
		t.Setenv(envMinAgeDays, "0")
		err := h.VerifyStepUp(ctx, h.SignIn.claims(newcomer), used, "migration")
		assert.Error(t, err)
		rec := doRequest(h.ResetHandler, h.SignIn.claims(newcomer), map[string]string{"code": used})
		assert.Equal(t, http.StatusForbidden, rec.Code)
		status, _ := setup(h.RecoverHandler, map[string]string{"code": used})
		assert.Equal(t, http.StatusBadRequest, status, "the setup page takes recovery codes only")
	})

	t.Run("sending the same code twice signs in once", func(t *testing.T) {
		// Reset both stores so the test can reuse the current code without waiting.
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		f, stored, err := h.Store.get(ctx, key)
		require.NoError(t, err)
		f.LastCounter = 0
		require.NoError(t, h.Store.update(ctx, stored, f))
		require.NoError(t, store.Remove(ctx, newcomer))

		s := newSignInThrough(t, page, dex.Issuer, "local")
		s.password(newcomer.Email)
		codeForm, code := s.action, codeNow(deviceSecret(), 1)
		// Hold the lock to give both submissions time to pass the initial checks.
		unlock := h.Store.lock(key)
		statuses := make(chan int, 2)
		for range 2 {
			go func() {
				r := httptest.NewRequest(http.MethodPost, codeForm, strings.NewReader(url.Values{"totp": {code}}.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				rec := httptest.NewRecorder()
				page.ServeHTTP(rec, r)
				statuses <- rec.Code
			}()
		}
		time.Sleep(300 * time.Millisecond)
		unlock()
		for range 2 {
			assert.Equal(t, http.StatusSeeOther, <-statuses)
		}

		h.limiter.recordFailure(key)
		s.hold = true
		s.action = codeForm
		s.code("000000")
		assert.Len(t, h.limiter.failures[key], 1, "a confirmed sign-in must not clear the failures")
		h.limiter.forgive(key)
		s.hold = false
		s.action = codeForm
		s.code(code)
		s.exchange(dex.Issuer)

		t.Setenv(envMinAgeDays, "0")
		assert.Error(t, h.VerifyStepUp(ctx, h.SignIn.claims(newcomer), code, "migration"), "the code is spent")
		again := newSignInThrough(t, page, dex.Issuer, "local")
		again.password(newcomer.Email)
		again.code(code)
		assert.Nil(t, again.final, "the code must not start a second sign-in")
	})

	t.Run("a sign-in whose code could not be recorded has ended", func(t *testing.T) {
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		f, stored, err := h.Store.get(ctx, key)
		require.NoError(t, err)
		f.LastCounter = 0
		require.NoError(t, h.Store.update(ctx, stored, f))
		require.NoError(t, store.Remove(ctx, newcomer))

		// Cleanup needs a fresh deadline after the update times out.
		limit := codePageTimeout
		codePageTimeout = time.Second
		defer func() { codePageTimeout = limit }()
		readOnly := rest.CopyConfig(cfg)
		readOnly.Wrap(func(next http.RoundTripper) http.RoundTripper { return refuseUpdates{next} })
		failing, err := kubernetes.NewForConfig(readOnly)
		require.NoError(t, err)
		broken := NewHandler(&Store{Client: failing}, "example.com", nil)
		broken.SignIn = &SignIn{Store: broken.Store, Dex: store, Issuer: "example.com", TokenIssuer: dex.Issuer, Required: h.SignIn.Required}

		s := newSignInThrough(t, &CodePage{Handler: broken, Dex: page.Dex, SetupURL: setupURL}, dex.Issuer, "local")
		s.password(newcomer.Email)
		codeForm, code := s.action, codeNow(deviceSecret(), 1)
		s.code(code)
		require.Equal(t, http.StatusBadGateway, s.status)
		assert.Contains(t, s.page, "Start again from the login page")

		s.client.Transport = codePageTransport{page}
		s.action = codeForm
		s.code(code)
		assert.Nil(t, s.final, "sending the form again must not finish a refused sign-in")
		assert.Equal(t, http.StatusBadRequest, s.status)
	})

	t.Run("wrong codes lock the account, also for the right code", func(t *testing.T) {
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		h.limiter.forgive(key)
		s := newSignInThrough(t, page, dex.Issuer, "local")
		s.password(newcomer.Email)
		action := s.action
		for range rateLimitMax {
			s.code("000000")
		}
		s.action = action
		s.code(codeNow(deviceSecret(), 1))
		assert.Equal(t, http.StatusTooManyRequests, s.status)
		assert.Nil(t, s.final)
	})

	t.Run("a recovery code replaces a lost phone", func(t *testing.T) {
		lost := deviceSecret()
		key, err := userKey(h.SignIn.claims(newcomer))
		require.NoError(t, err)
		h.limiter.forgive(key)
		opened := newSignInThrough(t, page, dex.Issuer, "local")
		opened.password(newcomer.Email)
		require.True(t, opened.asksForCode(), opened.page)
		for range rateLimitMax {
			h.limiter.recordFailure(key)
		}
		status, answer := setup(h.RecoverHandler, map[string]string{"recovery_code": recoveryCode})
		require.Equal(t, http.StatusOK, status, "%v", answer)
		h.limiter.forgive(key)
		opened.code(codeNow(lost, 1))
		assert.Equal(t, http.StatusBadRequest, opened.status, "a sign-in from before the recovery has ended")
		assert.Nil(t, opened.final)
		unconfirmed := newSignInThrough(t, page, dex.Issuer, "local")
		unconfirmed.password(newcomer.Email)
		assert.True(t, unconfirmed.sentToSetup, "the lost phone still counts")

		status, answer = setup(h.ConfirmHandler, map[string]string{"code": codeNow(deviceSecret(), 0)})
		require.Equal(t, http.StatusOK, status, "%v", answer)
		s := newSignInThrough(t, page, dex.Issuer, "local")
		s.password(newcomer.Email)
		s.code(codeNow(deviceSecret(), 1))
		s.exchange(dex.Issuer)
	})

	t.Run("an attempt counts for the account that Dex checks", func(t *testing.T) {
		victim, attacker := newSignIn(t, dex.Issuer), newSignInThrough(t, page, dex.Issuer, "local")
		victim.password(dev.Email)
		attacker.password(newcomer.Email)
		u, err := url.Parse(victim.action)
		require.NoError(t, err)
		attacker.post(url.Values{"totp": {"000000"}, "req": {u.Query().Get("req")}, "hmac": {u.Query().Get("hmac")}})
		for account, failures := range map[signinfactor.Account]int{newcomer: 1, dev: 0} {
			key, err := userKey(h.SignIn.claims(account))
			require.NoError(t, err)
			assert.Len(t, h.limiter.failures[key], failures, account.Email)
		}
	})
}
