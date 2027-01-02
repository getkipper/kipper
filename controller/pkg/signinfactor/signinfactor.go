// Package signinfactor stores Kipper's enrolled factors in Dex UserIdentity
// objects so users can use the same authenticator app entry at sign-in.
package signinfactor

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const (
	// AuthenticatorID names Kipper's authenticator in the Dex configuration.
	AuthenticatorID = "kipper-totp"
	// LocalConnector is both the ID and type of the Dex connector for local
	// passwords.
	LocalConnector = "local"

	dexNamespace = "dex"
	totpType     = "TOTP"

	// lockLabel marks a secret that belongs to no device.
	lockLabel = "Kipper:locked"
)

var (
	dexGroupVersion   = schema.GroupVersion{Group: "dex.coreos.com", Version: "v1"}
	userIdentityGVR   = dexGroupVersion.WithResource("useridentities")
	refreshTokenGVR   = dexGroupVersion.WithResource("refreshtokens")
	offlineSessionGVR = dexGroupVersion.WithResource("offlinesessionses")
	authCodeGVR       = dexGroupVersion.WithResource("authcodes")
	authRequestGVR    = dexGroupVersion.WithResource("authrequests")
)

// Dex uses unpadded lowercase base32 for Kubernetes object names.
var nameEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

var requestName = regexp.MustCompile(`^[a-z0-9]{1,63}$`)

var secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// Account is a local account in the Dex configuration. UserID is empty for the
// admin account the installer creates.
type Account struct {
	UserID string
	Email  string
}

// Subject returns the ID token subject Dex issues for an account.
func Subject(userID, connectorID string) string {
	var raw []byte
	for field, value := range []string{userID, connectorID} {
		if value == "" {
			continue
		}
		raw = protowire.AppendTag(raw, protowire.Number(field+1), protowire.BytesType)
		raw = protowire.AppendString(raw, value)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// IdentityName returns the name of the UserIdentity object Dex reads for an account.
func IdentityName(userID, connectorID string) string {
	h := fnv.New64()
	_, _ = h.Write([]byte(userID))
	_, _ = h.Write([]byte(connectorID))
	return nameEncoding.EncodeToString(h.Sum(nil))
}

// OTPAuthURI returns the TOTP URI used in enrollment QR codes and Dex storage.
// It specifies six digits, SHA-1, and a 30-second period.
func OTPAuthURI(issuer, account string, secret []byte) string {
	return fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=6&period=30",
		url.PathEscape(issuer), url.PathEscape(account), secretEncoding.EncodeToString(secret), url.QueryEscape(issuer))
}

// Store writes factors and ends sessions in Dex's Kubernetes storage.
type Store struct {
	Client dynamic.Interface
}

type mfaSecret struct {
	AuthenticatorID string    `json:"authenticatorID"`
	Type            string    `json:"type"`
	Secret          string    `json:"secret"`
	Confirmed       bool      `json:"confirmed"`
	CreatedAt       time.Time `json:"createdAt"`
	LastUsedCounter int64     `json:"lastUsedCounter"`
}

// Set installs the account's TOTP secret in Dex. It marks all time steps
// through lastUsed as spent and preserves a higher counter for the same
// secret.
func (s *Store) Set(ctx context.Context, account Account, secret []byte, issuer string, lastUsed int64) error {
	want := secretEncoding.EncodeToString(secret)
	return s.write(ctx, account, OTPAuthURI(issuer, account.Email, secret), lastUsed, func(stored *url.URL) bool {
		return !isLock(stored) && stored.Query().Get("secret") == want
	})
}

// Lock installs a random secret that no device holds until Set supplies the
// enrolled factor. Otherwise Dex would let anyone with the password enroll a
// device.
func (s *Store) Lock(ctx context.Context, account Account) error {
	secret := make([]byte, 20)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("generating a lock secret: %w", err)
	}
	return s.write(ctx, account, OTPAuthURI("Kipper", "locked", secret), 0, isLock)
}

func isLock(stored *url.URL) bool {
	return strings.TrimPrefix(stored.Path, "/") == lockLabel
}

// write patches only Kipper's factor because Dex updates the rest of the
// identity at sign-in. A matching confirmed factor needs a write only if its
// counter lags behind.
func (s *Store) write(ctx context.Context, account Account, uri string, lastUsed int64, current func(*url.URL) bool) error {
	identities := s.Client.Resource(userIdentityGVR).Namespace(dexNamespace)
	name := IdentityName(account.UserID, LocalConnector)
	factor := mfaSecret{
		AuthenticatorID: AuthenticatorID,
		Type:            totpType,
		Secret:          uri,
		Confirmed:       true,
		CreatedAt:       time.Now().UTC(),
		LastUsedCounter: lastUsed,
	}

	existing, err := identities.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		err = s.create(ctx, account, name, factor)
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		existing, err = identities.Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("reading the Dex identity: %w", err)
	}
	if stored, ok := storedFactor(existing); ok && stored.Confirmed && stored.Type == totpType {
		if u, perr := url.Parse(stored.Secret); perr == nil && current(u) {
			if stored.LastUsedCounter >= lastUsed {
				return nil
			}
			factor.CreatedAt = stored.CreatedAt
		}
	}

	patch, err := json.Marshal(map[string]interface{}{
		"mfaSecrets": map[string]interface{}{AuthenticatorID: factor},
	})
	if err != nil {
		return err
	}
	if _, err := identities.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("writing the sign-in factor: %w", err)
	}
	return nil
}

func (s *Store) create(ctx context.Context, account Account, name string, factor mfaSecret) error {
	now := time.Now().UTC().Format(time.RFC3339)
	raw, err := json.Marshal(map[string]interface{}{
		"apiVersion":  dexGroupVersion.String(),
		"kind":        "UserIdentity",
		"metadata":    map[string]interface{}{"name": name, "namespace": dexNamespace},
		"userID":      account.UserID,
		"connectorID": LocalConnector,
		"claims": map[string]interface{}{
			"userID": account.UserID, "username": "", "preferredUsername": "",
			"email": account.Email, "emailVerified": true,
		},
		"mfaSecrets": map[string]interface{}{AuthenticatorID: factor},
		"createdAt":  now,
		"lastLogin":  now,
	})
	if err != nil {
		return err
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return err
	}
	if _, err := s.Client.Resource(userIdentityGVR).Namespace(dexNamespace).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("creating the Dex identity: %w", err)
	}
	return nil
}

func storedFactor(identity *unstructured.Unstructured) (mfaSecret, bool) {
	raw, found, err := unstructured.NestedMap(identity.Object, "mfaSecrets", AuthenticatorID)
	if err != nil || !found {
		return mfaSecret{}, false
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return mfaSecret{}, false
	}
	var factor mfaSecret
	if err := json.Unmarshal(data, &factor); err != nil {
		return mfaSecret{}, false
	}
	return factor, true
}

// Request describes a Dex sign-in. LoggedIn means the password or provider has
// identified the account. Local distinguishes password sign-ins from single
// sign-on. Confirmed means Dex has validated the second factor and will
// skip the code check on subsequent submissions for this request.
type Request struct {
	LoggedIn  bool
	Account   Account
	Local     bool
	Confirmed bool
}

// FindRequest looks up a Dex sign-in. Invalid and unknown IDs both return
// found=false without an error.
func (s *Store) FindRequest(ctx context.Context, id string) (request Request, found bool, err error) {
	if !requestName.MatchString(id) {
		return Request{}, false, nil
	}
	obj, err := s.Client.Resource(authRequestGVR).Namespace(dexNamespace).Get(ctx, id, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return Request{}, false, nil
	}
	if err != nil {
		return Request{}, false, fmt.Errorf("reading the sign-in request: %w", err)
	}
	request.LoggedIn = loggedIn(obj)
	request.Confirmed, _, _ = unstructured.NestedBool(obj.Object, "mfa_validated")
	request.Local = stringField(obj, "connectorID") == LocalConnector
	request.Account = Account{UserID: stringField(obj, "claims", "userID"), Email: stringField(obj, "claims", "email")}
	return request, true, nil
}

// EndRequest deletes the Dex request to prevent further sign-in attempts
// with that ID. It succeeds if the request is already gone.
func (s *Store) EndRequest(ctx context.Context, id string) error {
	err := s.Client.Resource(authRequestGVR).Namespace(dexNamespace).Delete(ctx, id, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("ending the sign-in request: %w", err)
	}
	return nil
}

func loggedIn(request *unstructured.Unstructured) bool {
	done, _, _ := unstructured.NestedBool(request.Object, "loggedIn")
	return done
}

func stringField(obj *unstructured.Unstructured, path ...string) string {
	value, _, _ := unstructured.NestedString(obj.Object, path...)
	return value
}

// LastUsedCounter returns the last TOTP time step recorded in Dex, or zero if
// the identity or factor is missing or the factor cannot be decoded.
func (s *Store) LastUsedCounter(ctx context.Context, account Account) (int64, error) {
	identity, err := s.Client.Resource(userIdentityGVR).Namespace(dexNamespace).Get(ctx, IdentityName(account.UserID, LocalConnector), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading the Dex identity: %w", err)
	}
	factor, _ := storedFactor(identity)
	return factor.LastUsedCounter, nil
}

// Remove deletes the local Dex identity and succeeds if it is already absent.
func (s *Store) Remove(ctx context.Context, account Account) error {
	err := s.Client.Resource(userIdentityGVR).Namespace(dexNamespace).Delete(ctx, IdentityName(account.UserID, LocalConnector), metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting the Dex identity: %w", err)
	}
	return nil
}

// EndLocalSessions deletes local sign-in requests that have passed the
// password check, unused authorization codes, refresh tokens, and offline
// sessions. Issued ID tokens remain valid until they expire. Single sign-on
// sessions are unaffected.
func (s *Store) EndLocalSessions(ctx context.Context) error {
	return s.deleteLocal(ctx, sessionKinds, func(string) bool { return true })
}

// EndSessionsOf performs the same cleanup as EndLocalSessions for one local
// token subject. Single sign-on subjects match no local accounts.
func (s *Store) EndSessionsOf(ctx context.Context, subject string) error {
	return s.deleteLocal(ctx, sessionKinds, func(userID string) bool { return Subject(userID, LocalConnector) == subject })
}

// ForgetOthers removes local Dex identities and sessions for user IDs missing
// from accounts. With two-factor sign-in enabled, Dex can renew sessions
// without checking the account list.
func (s *Store) ForgetOthers(ctx context.Context, accounts []Account) error {
	known := map[string]bool{}
	for _, account := range accounts {
		known[account.UserID] = true
	}
	kinds := append(slices.Clone(sessionKinds), localKind{userIdentityGVR, "connectorID", []string{"userID"}})
	return s.deleteLocal(ctx, kinds, func(userID string) bool { return !known[userID] })
}

// localKind says where a kind of Dex object names its connector and its user.
type localKind struct {
	gvr            schema.GroupVersionResource
	connectorField string
	userIDPath     []string
}

// sessionKinds follows sign-in order so an earlier credential cannot recreate
// a later one after cleanup.
var sessionKinds = []localKind{
	{authRequestGVR, "connectorID", []string{"claims", "userID"}},
	{authCodeGVR, "connectorID", []string{"claims", "userID"}},
	{refreshTokenGVR, "connectorID", []string{"claims", "userID"}},
	{offlineSessionGVR, "connID", []string{"userID"}},
}

func (s *Store) deleteLocal(ctx context.Context, kinds []localKind, ends func(userID string) bool) error {
	for _, kind := range kinds {
		objects := s.Client.Resource(kind.gvr).Namespace(dexNamespace)
		list, err := objects.List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("listing Dex %s: %w", kind.gvr.Resource, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if stringField(obj, kind.connectorField) != LocalConnector || !ends(stringField(obj, kind.userIDPath...)) {
				continue
			}
			// Until the password check succeeds, the request has no
			// verified owner.
			if kind.gvr == authRequestGVR && !loggedIn(obj) {
				continue
			}
			if err := objects.Delete(ctx, obj.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("ending a session in Dex %s: %w", kind.gvr.Resource, err)
			}
		}
	}
	return nil
}
