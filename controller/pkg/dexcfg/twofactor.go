package dexcfg

import (
	"fmt"
	"strings"

	yaml "gopkg.in/yaml.v3"

	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

// SessionsEnv names the environment variable that enables the browser sessions
// Dex authenticators require.
const SessionsEnv = "DEX_SESSIONS_ENABLED"

const (
	twoFactorSessionLifetime = "12h"

	// Limit how long a browser session can skip the next password prompt.
	dexBrowserSessionLifetime = "1m"

	// These are the installer's refresh token defaults.
	refreshAbsoluteLifetime  = "720h"
	refreshValidIfNotUsedFor = "168h"
)

// RequireTwoFactor configures all clients to prompt local users for a code
// after the password. Dex displays issuer beside the code field and requires
// SessionsEnv=true to start. This replaces session limits, removes client MFA
// overrides, and disables the password grant.
func (c *Config) RequireTwoFactor(issuer string) {
	setValue(c.root, "sessions", struct {
		AbsoluteLifetime           string `yaml:"absoluteLifetime"`
		ValidIfNotUsedFor          string `yaml:"validIfNotUsedFor"`
		RememberMeCheckedByDefault bool   `yaml:"rememberMeCheckedByDefault"`
	}{dexBrowserSessionLifetime, dexBrowserSessionLifetime, false})

	type totpConfig struct {
		Issuer string `yaml:"issuer"`
	}
	type authenticator struct {
		ID             string     `yaml:"id"`
		Type           string     `yaml:"type"`
		Config         totpConfig `yaml:"config"`
		ConnectorTypes []string   `yaml:"connectorTypes"`
	}
	setValue(c.root, "mfa", struct {
		Authenticators  []authenticator `yaml:"authenticators"`
		DefaultMFAChain []string        `yaml:"defaultMFAChain"`
	}{
		Authenticators: []authenticator{{
			ID:             signinfactor.AuthenticatorID,
			Type:           "TOTP",
			Config:         totpConfig{Issuer: issuer},
			ConnectorTypes: []string{signinfactor.LocalConnector},
		}},
		DefaultMFAChain: []string{signinfactor.AuthenticatorID},
	})

	// Even an empty client chain overrides the default and can bypass the
	// code prompt.
	if clients := mapValue(c.root, "staticClients"); clients != nil {
		for _, client := range clients.Content {
			deleteKey(client, "mfaChain")
		}
	}
	// Dex's password grant takes an email and a password and never asks for a code.
	deleteKey(mapValue(c.root, "oauth2"), "passwordConnector")
	c.setRefreshLifetimes(twoFactorSessionLifetime, twoFactorSessionLifetime)
}

// DropTwoFactor removes MFA and browser session settings and restores the
// installer's refresh limits if Kipper's authenticator is present. Client
// overrides and the password grant stay removed.
func (c *Config) DropTwoFactor() {
	if !c.hasAuthenticator() {
		return
	}
	deleteKey(c.root, "mfa")
	deleteKey(c.root, "sessions")
	c.setRefreshLifetimes(refreshAbsoluteLifetime, refreshValidIfNotUsedFor)
}

// CustomRefreshLifetimes returns the absolute and idle refresh limits. An
// empty value means unlimited. The limits are custom if they match neither the
// installer defaults nor the active two-factor policy. Switching policies
// replaces custom limits.
func (c *Config) CustomRefreshLifetimes() (absolute, idle string, custom bool) {
	refresh := mapValue(mapValue(c.root, "expiry"), "refreshTokens")
	absolute, idle = scalarValue(mapValue(refresh, "absoluteLifetime")), scalarValue(mapValue(refresh, "validIfNotUsedFor"))
	installed := absolute == refreshAbsoluteLifetime && idle == refreshValidIfNotUsedFor
	twoFactor := c.hasAuthenticator() && absolute == twoFactorSessionLifetime && idle == twoFactorSessionLifetime
	return absolute, idle, !installed && !twoFactor
}

func (c *Config) hasAuthenticator() bool {
	authenticators := mapValue(mapValue(c.root, "mfa"), "authenticators")
	if authenticators == nil {
		return false
	}
	for _, authenticator := range authenticators.Content {
		if scalarValue(mapValue(authenticator, "id")) == signinfactor.AuthenticatorID {
			return true
		}
	}
	return false
}

// RequiresTwoFactor checks for Kipper's authenticator as the sole default,
// with no static client overrides or password grant.
func (c *Config) RequiresTwoFactor() bool {
	chain := mapValue(mapValue(c.root, "mfa"), "defaultMFAChain")
	if !c.hasAuthenticator() || chain == nil || len(chain.Content) != 1 || chain.Content[0].Value != signinfactor.AuthenticatorID {
		return false
	}
	if mapValue(mapValue(c.root, "oauth2"), "passwordConnector") != nil {
		return false
	}
	if clients := mapValue(c.root, "staticClients"); clients != nil {
		for _, client := range clients.Content {
			if mapValue(client, "mfaChain") != nil {
				return false
			}
		}
	}
	return true
}

// UsesSessions reports whether the configuration has settings that Dex reads
// only when its sessions are switched on.
func (c *Config) UsesSessions() bool {
	return mapValue(c.root, "mfa") != nil || mapValue(c.root, "sessions") != nil
}

// LocalAccounts returns password accounts in configuration order. Duplicate
// user IDs are an error because Dex stores one factor per user ID.
func (c *Config) LocalAccounts() ([]signinfactor.Account, error) {
	seq := mapValue(c.root, "staticPasswords")
	if seq == nil {
		return nil, nil
	}
	owners := map[string]string{}
	accounts := make([]signinfactor.Account, 0, len(seq.Content))
	for _, entry := range seq.Content {
		if entry.Kind != yaml.MappingNode {
			continue
		}
		account := signinfactor.Account{
			UserID: scalarValue(mapValue(entry, "userID")),
			Email:  scalarValue(mapValue(entry, "email")),
		}
		if owner, taken := owners[account.UserID]; taken {
			return nil, fmt.Errorf("%s and %s have the same user ID in the Dex configuration", owner, account.Email)
		}
		owners[account.UserID] = account.Email
		accounts = append(accounts, account)
	}
	return accounts, nil
}

// LocalAccount looks up a password account and its bcrypt hash by email,
// ignoring case. Empty and unknown addresses return found=false.
func (c *Config) LocalAccount(email string) (account signinfactor.Account, hash string, found bool) {
	seq := mapValue(c.root, "staticPasswords")
	if seq == nil || email == "" {
		return signinfactor.Account{}, "", false
	}
	for _, entry := range seq.Content {
		stored := scalarValue(mapValue(entry, "email"))
		if strings.EqualFold(stored, email) {
			return signinfactor.Account{UserID: scalarValue(mapValue(entry, "userID")), Email: stored},
				scalarValue(mapValue(entry, "hash")), true
		}
	}
	return signinfactor.Account{}, "", false
}

// ReplaceCredentials updates the bcrypt hash and user ID in the configuration
// and returns the previous account. The caller handles session cleanup. An
// unknown address returns found=false.
func (c *Config) ReplaceCredentials(email, hash, userID string) (previous signinfactor.Account, found bool) {
	seq := mapValue(c.root, "staticPasswords")
	if seq == nil {
		return signinfactor.Account{}, false
	}
	for _, entry := range seq.Content {
		// Match email case-insensitively to avoid shadowing an existing
		// Dex account.
		if stored := scalarValue(mapValue(entry, "email")); strings.EqualFold(stored, email) {
			previous = signinfactor.Account{UserID: scalarValue(mapValue(entry, "userID")), Email: stored}
			setScalar(entry, "hash", hash)
			setScalar(entry, "userID", userID)
			return previous, true
		}
	}
	return signinfactor.Account{}, false
}

func (c *Config) setRefreshLifetimes(absolute, idle string) {
	refresh := ensureMapping(ensureMapping(c.root, "expiry"), "refreshTokens")
	setScalar(refresh, "absoluteLifetime", absolute)
	setScalar(refresh, "validIfNotUsedFor", idle)
}

// setValue sets key to the YAML form of v, replacing any existing value.
func setValue(m *yaml.Node, key string, v any) {
	var node yaml.Node
	if err := node.Encode(v); err != nil {
		panic(fmt.Sprintf("encoding dex config %q: %v", key, err))
	}
	if existing := mapValue(m, key); existing != nil {
		*existing = node
		return
	}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, &node)
}

func deleteKey(m *yaml.Node, key string) {
	if m == nil || m.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return
		}
	}
}
