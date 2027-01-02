package dexcfg

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

func TestRequireTwoFactor(t *testing.T) {
	c := load(t)
	assert.False(t, c.RequiresTwoFactor())
	c.RequireTwoFactor("example.com")
	assert.True(t, c.RequiresTwoFactor())

	m := asMap(t, c)
	mfa := m["mfa"].(map[string]any)
	assert.Equal(t, []any{signinfactor.AuthenticatorID}, mfa["defaultMFAChain"])
	authenticators := mfa["authenticators"].([]any)
	require.Len(t, authenticators, 1)
	authenticator := authenticators[0].(map[string]any)
	assert.Equal(t, "TOTP", authenticator["type"])
	assert.Equal(t, []any{"local"}, authenticator["connectorTypes"], "single sign-on accounts rely on their provider's second factor")
	assert.NotNil(t, m["sessions"])
	refresh := m["expiry"].(map[string]any)["refreshTokens"].(map[string]any)
	assert.Equal(t, "12h", refresh["absoluteLifetime"])
	assert.Equal(t, "12h", refresh["validIfNotUsedFor"])
	assert.Equal(t, "keep-me", m["someFutureDexKnob"])
}

func TestRequireTwoFactorIsStable(t *testing.T) {
	c := load(t)
	c.RequireTwoFactor("example.com")
	once, err := c.Marshal()
	require.NoError(t, err)

	again, err := Load(once)
	require.NoError(t, err)
	again.RequireTwoFactor("example.com")
	twice, err := again.Marshal()
	require.NoError(t, err)
	assert.Equal(t, once, twice, "a changing render restarts Dex on every pass")
}

func TestRequireTwoFactorOverridesAClientThatOptsOut(t *testing.T) {
	c, err := Load(strings.Replace(fixture, "- id: kipper-cli\n", "- id: kipper-cli\n  mfaChain: []\n", 1))
	require.NoError(t, err)
	assert.False(t, c.RequiresTwoFactor())
	c.RequireTwoFactor("example.com")
	for _, client := range asMap(t, c)["staticClients"].([]any) {
		assert.NotContains(t, client.(map[string]any), "mfaChain")
	}
}

func TestRequireTwoFactorRemovesThePasswordGrant(t *testing.T) {
	c := load(t)
	c.RequireTwoFactor("example.com")
	rendered, err := c.Marshal()
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(rendered), &config))
	config["oauth2"] = map[string]any{"passwordConnector": "local", "skipApprovalScreen": true}
	edited, err := yaml.Marshal(config)
	require.NoError(t, err)

	c, err = Load(string(edited))
	require.NoError(t, err)
	assert.False(t, c.RequiresTwoFactor())
	c.RequireTwoFactor("example.com")
	assert.True(t, c.RequiresTwoFactor())
	assert.Equal(t, map[string]any{"skipApprovalScreen": true}, asMap(t, c)["oauth2"])
}

func TestDropTwoFactorRestoresTheSessionPolicy(t *testing.T) {
	c := load(t)
	c.RequireTwoFactor("example.com")
	c.DropTwoFactor()
	assert.False(t, c.RequiresTwoFactor())

	m := asMap(t, c)
	assert.NotContains(t, m, "mfa")
	assert.NotContains(t, m, "sessions")
	refresh := m["expiry"].(map[string]any)["refreshTokens"].(map[string]any)
	assert.Equal(t, "720h", refresh["absoluteLifetime"])
	assert.Equal(t, "168h", refresh["validIfNotUsedFor"])
}

func TestCustomRefreshLifetimes(t *testing.T) {
	c := load(t)
	c.setRefreshLifetimes("48h", "24h")
	absolute, idle, custom := c.CustomRefreshLifetimes()
	assert.Equal(t, []any{"48h", "24h", true}, []any{absolute, idle, custom})

	c.RequireTwoFactor("example.com")
	_, _, custom = c.CustomRefreshLifetimes()
	assert.False(t, custom, "two-factor sign-in wrote them")
	c.DropTwoFactor()
	_, _, custom = c.CustomRefreshLifetimes()
	assert.False(t, custom, "the installer writes the same")

	c.setRefreshLifetimes("12h", "12h")
	_, _, custom = c.CustomRefreshLifetimes()
	assert.True(t, custom, "two-factor sign-in is off, so these are the operator's")

	c, err := Load("issuer: https://dex.example.com/dex\n")
	require.NoError(t, err)
	absolute, idle, custom = c.CustomRefreshLifetimes()
	assert.Equal(t, []any{"", "", true}, []any{absolute, idle, custom}, "without the keys Dex sets no limit")
}

func TestDropTwoFactorLeavesAnUntouchedConfigAlone(t *testing.T) {
	c := load(t)
	before, err := c.Marshal()
	require.NoError(t, err)
	c.DropTwoFactor()
	after, err := c.Marshal()
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestDropTwoFactorKeepsAnOperatorsOwnAuthenticator(t *testing.T) {
	c, err := Load(fixture + "mfa:\n  authenticators:\n  - id: hardware-key\n    type: WebAuthn\n  defaultMFAChain: [hardware-key]\n")
	require.NoError(t, err)
	assert.False(t, c.RequiresTwoFactor())
	c.DropTwoFactor()
	assert.Contains(t, asMap(t, c), "mfa")
}

func TestLocalAccounts(t *testing.T) {
	c, err := Load(strings.Replace(fixture, "  username: admin\n", "  username: admin\n- email: dev@example.com\n  username: dev\n  userID: u1\n", 1))
	require.NoError(t, err)
	accounts, err := c.LocalAccounts()
	require.NoError(t, err)
	assert.Equal(t, []signinfactor.Account{
		{Email: "admin@old.kipper.run"},
		{Email: "dev@example.com", UserID: "u1"},
	}, accounts)
}

func TestLocalAccountsRefusesASharedUserID(t *testing.T) {
	c, err := Load(strings.Replace(fixture, "  username: admin\n", "  username: admin\n- email: dev@example.com\n  username: dev\n", 1))
	require.NoError(t, err)
	_, err = c.LocalAccounts()
	assert.ErrorContains(t, err, "dev@example.com")
}

func TestReplaceCredentialsIgnoresCase(t *testing.T) {
	c := load(t)
	before, err := c.LocalAccounts()
	require.NoError(t, err)
	prev, found := c.ReplaceCredentials("Admin@Old.Kipper.Run", "NEWHASH", "newid")
	require.True(t, found, "a case variant must update the same entry, not add a duplicate")
	assert.Equal(t, "admin@old.kipper.run", prev.Email, "the stored address is returned")
	after, err := c.LocalAccounts()
	require.NoError(t, err)
	assert.Len(t, after, len(before), "no duplicate entry is created")
	acc, _, ok := c.LocalAccount("admin@old.kipper.run")
	require.True(t, ok)
	assert.Equal(t, "newid", acc.UserID)
}

func TestEntriesThatDifferInCase(t *testing.T) {
	// Lookups and resets must select the same account even when only the case differs.
	for asked, want := range map[string]string{
		"dev@example.com": "first", "Dev@example.com": "second", "DEV@example.com": "second",
	} {
		c, err := Load(strings.Replace(fixture, "  username: admin\n", "  username: admin\n- {email: dev@example.com, userID: first, hash: a}\n- {email: Dev@example.com, userID: second, hash: b}\n", 1))
		require.NoError(t, err)
		account, _, found := c.LocalAccount(asked)
		require.True(t, found)
		assert.Equal(t, want, account.UserID, asked)
		previous, found := c.ReplaceCredentials(asked, "NEW", "new")
		require.True(t, found)
		assert.Equal(t, want, previous.UserID, asked)
	}
}
