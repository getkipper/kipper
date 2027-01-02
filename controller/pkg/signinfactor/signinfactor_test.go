package signinfactor

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newStore(objects ...runtime.Object) *Store {
	return &Store{Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			userIdentityGVR:   "UserIdentityList",
			refreshTokenGVR:   "RefreshTokenList",
			offlineSessionGVR: "OfflineSessionsList",
			authCodeGVR:       "AuthCodeList",
			authRequestGVR:    "AuthRequestList",
		}, objects...)}
}

func dexObject(kind, name string, fields map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	for k, v := range fields {
		u.Object[k] = v
	}
	u.SetAPIVersion("dex.coreos.com/v1")
	u.SetKind(kind)
	u.SetName(name)
	u.SetNamespace("dex")
	return u
}

func storedSecret(t *testing.T, s *Store, userID string) map[string]interface{} {
	t.Helper()
	obj, err := s.Client.Resource(userIdentityGVR).Namespace("dex").Get(context.Background(), IdentityName(userID, LocalConnector), metav1.GetOptions{})
	require.NoError(t, err)
	secret, _, err := unstructured.NestedMap(obj.Object, "mfaSecrets", AuthenticatorID)
	require.NoError(t, err)
	return secret
}

func TestSubject(t *testing.T) {
	assert.Equal(t, "EgVsb2NhbA", Subject("", LocalConnector), "what Dex issues for an account without a userID")
	assert.Equal(t, "CgJ1MRIFbG9jYWw", Subject("u1", LocalConnector))
}

func TestSetWritesAConfirmedFactor(t *testing.T) {
	s := newStore()
	account := Account{UserID: "", Email: "admin@example.com"}
	require.NoError(t, s.Set(context.Background(), account, []byte("12345678901234567890"), "example.com", 0))

	secret := storedSecret(t, s, "")
	assert.Equal(t, true, secret["confirmed"], "an unconfirmed secret makes Dex show its QR code to whoever has the password")
	assert.Equal(t, "TOTP", secret["type"])
	u, err := url.Parse(secret["secret"].(string))
	require.NoError(t, err)
	assert.Equal(t, "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", u.Query().Get("secret"))
}

func TestSetKeepsWhatDexStored(t *testing.T) {
	existing := dexObject("UserIdentity", IdentityName("u1", LocalConnector), map[string]interface{}{
		"userID": "u1", "connectorID": "local", "lastLogin": "2027-01-01T00:00:00Z",
		"consents": map[string]interface{}{"kipper-cli": []interface{}{"openid"}},
	})
	s := newStore(existing)
	require.NoError(t, s.Set(context.Background(), Account{UserID: "u1", Email: "a@example.com"}, []byte("12345678901234567890"), "example.com", 0))

	obj, err := s.Client.Resource(userIdentityGVR).Namespace("dex").Get(context.Background(), IdentityName("u1", LocalConnector), metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "2027-01-01T00:00:00Z", obj.Object["lastLogin"])
	assert.NotNil(t, obj.Object["consents"])
}

func TestSetLeavesAMatchingFactorAlone(t *testing.T) {
	s := newStore()
	account := Account{UserID: "u1", Email: "a@example.com"}
	key := []byte("12345678901234567890")
	require.NoError(t, s.Set(context.Background(), account, key, "example.com", 0))
	obj, err := s.Client.Resource(userIdentityGVR).Namespace("dex").Get(context.Background(), IdentityName("u1", LocalConnector), metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(obj.Object, int64(77), "mfaSecrets", AuthenticatorID, "lastUsedCounter"))
	_, err = s.Client.Resource(userIdentityGVR).Namespace("dex").Update(context.Background(), obj, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, s.Set(context.Background(), account, key, "renamed.example.com", 0))
	assert.EqualValues(t, 77, storedSecret(t, s, "u1")["lastUsedCounter"], "resetting the counter would let a used code sign in again")
	counter, err := s.LastUsedCounter(context.Background(), account)
	require.NoError(t, err)
	assert.EqualValues(t, 77, counter)

	require.NoError(t, s.Set(context.Background(), account, key, "example.com", 80))
	assert.EqualValues(t, 80, storedSecret(t, s, "u1")["lastUsedCounter"], "a code that confirmed an operation must not sign in")
}

func TestLockReplacesAFactorNobodyApproved(t *testing.T) {
	// Simulate a password holder enrolling directly through the Dex QR code.
	existing := dexObject("UserIdentity", IdentityName("u1", LocalConnector), map[string]interface{}{
		"userID": "u1", "connectorID": "local",
		"mfaSecrets": map[string]interface{}{AuthenticatorID: map[string]interface{}{ //nolint:gosec // synthetic factor
			"authenticatorID": AuthenticatorID, "type": "TOTP", "confirmed": true,
			"secret": "otpauth://totp/Kipper:%28local%29%20a@example.com?secret=AAAA&issuer=Kipper",
		}},
	})
	s := newStore(existing)
	account := Account{UserID: "u1", Email: "a@example.com"}
	require.NoError(t, s.Lock(context.Background(), account))

	first := storedSecret(t, s, "u1")
	assert.Equal(t, true, first["confirmed"])
	assert.NotContains(t, first["secret"], "secret=AAAA")

	require.NoError(t, s.Lock(context.Background(), account))
	assert.Equal(t, first["secret"], storedSecret(t, s, "u1")["secret"], "a second pass must not rewrite the lock")
}

func TestLockRepairsAnUnconfirmedLock(t *testing.T) {
	s := newStore()
	account := Account{UserID: "u1", Email: "a@example.com"}
	require.NoError(t, s.Lock(context.Background(), account))
	obj, err := s.Client.Resource(userIdentityGVR).Namespace("dex").Get(context.Background(), IdentityName("u1", LocalConnector), metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(obj.Object, false, "mfaSecrets", AuthenticatorID, "confirmed"))
	_, err = s.Client.Resource(userIdentityGVR).Namespace("dex").Update(context.Background(), obj, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, s.Lock(context.Background(), account))
	assert.Equal(t, true, storedSecret(t, s, "u1")["confirmed"])
}

func TestRemoveDeletesTheIdentity(t *testing.T) {
	s := newStore()
	account := Account{UserID: "u1", Email: "a@example.com"}
	require.NoError(t, s.Lock(context.Background(), account))
	require.NoError(t, s.Remove(context.Background(), account))
	_, err := s.Client.Resource(userIdentityGVR).Namespace("dex").Get(context.Background(), IdentityName("u1", LocalConnector), metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	assert.NoError(t, s.Remove(context.Background(), account), "removing twice is fine")
}

func TestEndLocalSessionsKeepsSingleSignOnUsers(t *testing.T) {
	s := newStore(
		dexObject("RefreshToken", "r1", map[string]interface{}{"connectorID": "local"}),
		dexObject("RefreshToken", "r2", map[string]interface{}{"connectorID": "github"}),
		dexObject("AuthRequest", "a1", map[string]interface{}{"connectorID": "local", "loggedIn": true}),
		dexObject("AuthRequest", "a2", map[string]interface{}{"connectorID": "github", "loggedIn": true}),
		dexObject("AuthCode", "c1", map[string]interface{}{"connectorID": "local"}),
		dexObject("AuthCode", "c2", map[string]interface{}{"connectorID": "github"}),
		dexObject("OfflineSessions", "o1", map[string]interface{}{"connID": "local"}),
		dexObject("OfflineSessions", "o2", map[string]interface{}{"connID": "github"}),
	)
	require.NoError(t, s.EndLocalSessions(context.Background()))

	tokens, err := s.Client.Resource(refreshTokenGVR).Namespace("dex").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, tokens.Items, 1)
	assert.Equal(t, "r2", tokens.Items[0].GetName())
	requests, err := s.Client.Resource(authRequestGVR).Namespace("dex").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, requests.Items, 1, "a sign-in that passed the password could still be approved")
	assert.Equal(t, "a2", requests.Items[0].GetName())
	codes, err := s.Client.Resource(authCodeGVR).Namespace("dex").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, codes.Items, 1, "an unused code could still be exchanged for a token")
	assert.Equal(t, "c2", codes.Items[0].GetName())
	sessions, err := s.Client.Resource(offlineSessionGVR).Namespace("dex").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, sessions.Items, 1)
	assert.Equal(t, "o2", sessions.Items[0].GetName())
}

func TestEndSessionsOfOneAccount(t *testing.T) {
	owned := func(connector, userID string) map[string]interface{} {
		return map[string]interface{}{"connectorID": connector, "loggedIn": true, "claims": map[string]interface{}{"userID": userID}}
	}
	s := newStore(
		dexObject("AuthRequest", "mine", owned("local", "u1")),
		dexObject("AuthCode", "mine", owned("local", "u1")),
		dexObject("RefreshToken", "mine", owned("local", "u1")),
		dexObject("RefreshToken", "other", owned("local", "u2")),
		dexObject("RefreshToken", "admin", owned("local", "")),
		dexObject("RefreshToken", "sso", owned("github", "u1")),
		dexObject("OfflineSessions", "mine", map[string]interface{}{"connID": "local", "userID": "u1"}),
		dexObject("UserIdentity", "mine", map[string]interface{}{"connectorID": "local", "userID": "u1"}),
	)
	left := func() (names []string) {
		t.Helper()
		for _, gvr := range []schema.GroupVersionResource{authRequestGVR, authCodeGVR, refreshTokenGVR, offlineSessionGVR, userIdentityGVR} {
			list, err := s.Client.Resource(gvr).Namespace("dex").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, err)
			for _, item := range list.Items {
				names = append(names, gvr.Resource+"/"+item.GetName())
			}
		}
		return names
	}
	require.NoError(t, s.EndSessionsOf(context.Background(), Subject("u1", "github")))
	assert.Len(t, left(), 8, "single sign-on is left to the provider")
	require.NoError(t, s.EndSessionsOf(context.Background(), Subject("u1", "local")))
	assert.Equal(t, []string{"refreshtokens/admin", "refreshtokens/other", "refreshtokens/sso", "useridentities/mine"}, left())
}

func TestFindRequest(t *testing.T) {
	claims := map[string]interface{}{"userID": "u1", "email": "a@example.com"}
	s := newStore(
		dexObject("AuthRequest", "local1", map[string]interface{}{"loggedIn": true, "connectorID": "local", "claims": claims}),
		dexObject("AuthRequest", "done1", map[string]interface{}{"loggedIn": true, "mfa_validated": true, "connectorID": "local", "claims": claims}),
		dexObject("AuthRequest", "sso1", map[string]interface{}{"loggedIn": true, "connectorID": "github", "claims": claims}),
		dexObject("AuthRequest", "early1", map[string]interface{}{"loggedIn": false, "connectorID": "local", "claims": claims}),
	)
	account := Account{UserID: "u1", Email: "a@example.com"}
	for id, want := range map[string]Request{
		"local1": {LoggedIn: true, Local: true, Account: account},
		"done1":  {LoggedIn: true, Local: true, Confirmed: true, Account: account},
		"sso1":   {LoggedIn: true, Account: account},
		"early1": {Local: true, Account: account},
	} {
		request, found, err := s.FindRequest(context.Background(), id)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, want, request)
	}
	for _, id := range []string{"missing", "", "../local1"} {
		_, found, err := s.FindRequest(context.Background(), id)
		require.NoError(t, err)
		assert.False(t, found, "request %q", id)
	}
}

func TestForgetOthersKeepsCurrentAccounts(t *testing.T) {
	owned := func(connector, userID string) map[string]interface{} {
		return map[string]interface{}{"connectorID": connector, "claims": map[string]interface{}{"userID": userID}}
	}
	waiting := map[string]interface{}{"connectorID": "local", "loggedIn": false}
	s := newStore(
		dexObject("AuthRequest", "waiting", waiting),
		dexObject("RefreshToken", "former", owned("local", "u1")),
		dexObject("RefreshToken", "current", owned("local", "u2")),
		dexObject("RefreshToken", "admin", map[string]interface{}{"connectorID": "local"}),
		dexObject("RefreshToken", "sso", owned("github", "u1")),
		dexObject("OfflineSessions", "former", map[string]interface{}{"connID": "local", "userID": "u1"}),
		dexObject("UserIdentity", "former", map[string]interface{}{"connectorID": "local", "userID": "u1"}),
		dexObject("UserIdentity", "current", map[string]interface{}{"connectorID": "local", "userID": "u2"}),
	)
	require.NoError(t, s.ForgetOthers(context.Background(), []Account{{UserID: "u2"}, {UserID: ""}}))
	for gvr, want := range map[schema.GroupVersionResource][]string{
		authRequestGVR:    {"waiting"},
		refreshTokenGVR:   {"admin", "current", "sso"},
		offlineSessionGVR: nil,
		userIdentityGVR:   {"current"},
	} {
		list, err := s.Client.Resource(gvr).Namespace("dex").List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		var names []string
		for _, item := range list.Items {
			names = append(names, item.GetName())
		}
		assert.ElementsMatch(t, want, names, gvr.Resource)
	}
}
