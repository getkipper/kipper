package twofa

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/console-api/middleware"
)

const (
	factorNamespace    = "kipper-system"
	factorSecretPrefix = "kipper-2fa-" //nolint:gosec // k8s Secret name prefix, not a credential
	factorLabel        = "kipper.run/twofa"

	factorStatePending = "pending"
	factorStateActive  = "active"

	// pendingTTL bounds how long an unconfirmed enrollment stays claimable.
	pendingTTL = 15 * time.Minute

	recoveryCodeCount = 8

	// envMinAgeDays overrides the factor age a migration requires. Host-level
	// only: it lives in the deployment environment, out of reach of a console
	// session.
	envMinAgeDays     = "KIPPER_MIGRATION_2FA_MIN_AGE_DAYS"
	defaultMinAgeDays = 7
)

// factor stores one user's TOTP state and bcrypt hashes of recovery codes.
type factor struct {
	State         string    `json:"state"`
	Secret        []byte    `json:"secret"`
	Issuer        string    `json:"issuer"`
	Subject       string    `json:"subject"`
	Email         string    `json:"email"`
	CreatedAt     time.Time `json:"created_at"`
	EnrolledAt    time.Time `json:"enrolled_at,omitempty"`
	LastCounter   uint64    `json:"last_counter,omitempty"`
	RecoveryCodes []string  `json:"recovery_codes,omitempty"`
}

// Store keeps each TOTP factor in a separate Kubernetes Secret so concurrent
// enrollments for different users are independent. In-process locks serialize
// changes per key. Secret versions also guard updates during rolling restarts.
type Store struct {
	Client kubernetes.Interface
}

// The locks belong to the process because the API handlers and the
// ClusterIdentity controller each have a Store.
var (
	locksMu sync.Mutex
	locks   = map[string]*sync.Mutex{}
)

// lock serializes verification for one key and returns the unlock function.
// Hold it across the read, check, and write to prevent code reuse.
func (s *Store) lock(key string) func() {
	locksMu.Lock()
	l, ok := locks[key]
	if !ok {
		l = &sync.Mutex{}
		locks[key] = l
	}
	locksMu.Unlock()
	l.Lock()
	return l.Unlock
}

// userKey derives the storage key from the token issuer and subject. Email
// addresses can change or overlap across connectors.
func userKey(claims *middleware.Claims) (string, error) {
	if claims == nil || claims.Issuer == "" || claims.Subject == "" {
		return "", fmt.Errorf("token carries no issuer or subject")
	}
	sum := sha256.Sum256([]byte(claims.Issuer + "\x00" + claims.Subject))
	return hex.EncodeToString(sum[:8]), nil
}

func factorSecretName(key string) string {
	return factorSecretPrefix + key
}

// get returns a factor and its Secret so callers can check the resource
// version on update.
func (s *Store) get(ctx context.Context, key string) (*factor, *corev1.Secret, error) {
	secret, err := s.Client.CoreV1().Secrets(factorNamespace).Get(ctx, factorSecretName(key), metav1.GetOptions{})
	if err != nil {
		return nil, nil, err
	}
	var f factor
	if err := json.Unmarshal(secret.Data["factor"], &f); err != nil {
		return nil, nil, fmt.Errorf("corrupt 2FA factor record: %w", err)
	}
	return &f, secret, nil
}

// find first checks the current key. A domain or user ID change can leave a
// factor under an older key, so the fallback searches by subject, preferring
// active factors and then the newest creation time.
func (s *Store) find(ctx context.Context, key, subject string) (*factor, *corev1.Secret, error) {
	f, secret, err := s.get(ctx, key)
	if err != nil && !errors.IsNotFound(err) {
		return nil, nil, err
	}
	if err == nil && f.Subject == subject {
		return f, secret, nil
	}
	f, secret = nil, nil
	list, err := s.Client.CoreV1().Secrets(factorNamespace).List(ctx, metav1.ListOptions{LabelSelector: factorLabel + "=true"})
	if err != nil {
		return nil, nil, err
	}
	for i := range list.Items {
		var candidate factor
		if json.Unmarshal(list.Items[i].Data["factor"], &candidate) != nil || candidate.Subject != subject {
			continue
		}
		if f == nil || newerFactor(&candidate, f) {
			f, secret = &candidate, &list.Items[i]
		}
	}
	if f == nil {
		return nil, nil, errors.NewNotFound(corev1.Resource("secrets"), factorSecretName(key))
	}
	return f, secret, nil
}

func newerFactor(a, b *factor) bool {
	if (a.State == factorStateActive) != (b.State == factorStateActive) {
		return a.State == factorStateActive
	}
	return a.CreatedAt.After(b.CreatedAt)
}

// enrollmentConflict returns an empty string if enrollment can start. This
// preflight check lets EnrollHandler reject conflicts before consuming a
// bootstrap code.
func (s *Store) enrollmentConflict(ctx context.Context, key, subject string) (string, error) {
	existing, _, err := s.find(ctx, key, subject)
	if errors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if existing.State == factorStateActive {
		return "a 2FA factor is already enrolled. Use reset to rotate it", nil
	}
	if time.Since(existing.CreatedAt) < pendingTTL {
		return "an enrollment is already in progress. Confirm it or retry after it expires", nil
	}
	return "", nil
}

// createPending rechecks for conflicts and replaces only expired pending
// enrollments. Active factors require a reset.
func (s *Store) createPending(ctx context.Context, key string, f *factor) error {
	existing, secret, err := s.find(ctx, key, f.Subject)
	if err == nil {
		if existing.State == factorStateActive {
			return fmt.Errorf("a 2FA factor is already enrolled. Use reset to rotate it")
		}
		if time.Since(existing.CreatedAt) < pendingTTL {
			return fmt.Errorf("an enrollment is already in progress. Confirm it or retry after it expires")
		}
		// A version check lets only one enrollment replace the expired
		// record.
		return s.update(ctx, secret, f)
	}
	if !errors.IsNotFound(err) {
		return err
	}

	payload, err := json.Marshal(f) //nolint:gosec // persisting the TOTP secret into a Kubernetes Secret is the point of this store
	if err != nil {
		return err
	}
	_, err = s.Client.CoreV1().Secrets(factorNamespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      factorSecretName(key),
			Namespace: factorNamespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "kipper",
				factorLabel:                    "true",
			},
		},
		Data: map[string][]byte{"factor": payload},
	}, metav1.CreateOptions{})
	if errors.IsAlreadyExists(err) {
		return fmt.Errorf("an enrollment is already in progress. Confirm it or retry after it expires")
	}
	return err
}

// update writes the factor only if the Secret still has the version the caller
// read. A conflict requires a fresh read.
func (s *Store) update(ctx context.Context, secret *corev1.Secret, f *factor) error {
	payload, err := json.Marshal(f) //nolint:gosec // persisting the TOTP secret into a Kubernetes Secret is the point of this store
	if err != nil {
		return err
	}
	secret.Data["factor"] = payload
	_, err = s.Client.CoreV1().Secrets(factorNamespace).Update(ctx, secret, metav1.UpdateOptions{})
	if errors.IsConflict(err) {
		return fmt.Errorf("2FA state changed concurrently. Try again")
	}
	return err
}

// remove checks the Secret UID and version to protect a concurrent
// confirmation from deletion.
func (s *Store) remove(ctx context.Context, secret *corev1.Secret) error {
	err := s.Client.CoreV1().Secrets(factorNamespace).Delete(ctx, secret.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion},
	})
	if errors.IsConflict(err) || errors.IsNotFound(err) {
		return fmt.Errorf("2FA state changed concurrently. Try again")
	}
	return err
}

// newTOTPSecret returns 20 random bytes, the RFC 4226 recommended length.
func newTOTPSecret() ([]byte, error) {
	secret := make([]byte, 20)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("generating TOTP secret: %w", err)
	}
	return secret, nil
}

// newRecoveryCodes returns one-time codes for the user and bcrypt hashes for
// storage. Each code has 128 bits of randomness independent of rate limits.
func newRecoveryCodes() (plain []string, hashes []string, err error) {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	for i := 0; i < recoveryCodeCount; i++ {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return nil, nil, fmt.Errorf("generating recovery code: %w", err)
		}
		code := enc.EncodeToString(raw) // 26 chars
		code = code[:5] + "-" + code[5:10] + "-" + code[10:15] + "-" + code[15:20] + "-" + code[20:]
		hash, err := bcrypt.GenerateFromPassword([]byte(code), bcrypt.DefaultCost)
		if err != nil {
			return nil, nil, fmt.Errorf("hashing recovery code: %w", err)
		}
		plain = append(plain, code)
		hashes = append(hashes, string(hash))
	}
	return plain, hashes, nil
}

// consumeRecoveryCode verifies a presented recovery code against the stored
// hashes and returns the remaining set with the matched hash removed. Every
// stored hash is always evaluated, so a miss costs the same as a hit.
func consumeRecoveryCode(hashes []string, presented string) ([]string, bool) {
	matchedIdx := -1
	for i, h := range hashes {
		if bcrypt.CompareHashAndPassword([]byte(h), []byte(presented)) == nil && matchedIdx == -1 {
			matchedIdx = i
		}
	}
	if matchedIdx == -1 {
		return hashes, false
	}
	remaining := append([]string(nil), hashes[:matchedIdx]...)
	return append(remaining, hashes[matchedIdx+1:]...), true
}

// MinFactorAge returns the minimum time since confirmation required for
// migration. Missing, invalid, or negative settings use the seven-day default.
func MinFactorAge() time.Duration {
	raw := strings.TrimSpace(os.Getenv(envMinAgeDays))
	if raw == "" {
		return defaultMinAgeDays * 24 * time.Hour
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days < 0 {
		log.Printf("SECURITY twofa: invalid %s value %q, using the %d-day default", envMinAgeDays, raw, defaultMinAgeDays)
		return defaultMinAgeDays * 24 * time.Hour
	}
	return time.Duration(days) * 24 * time.Hour
}

// WarnIfWeakened logs a startup warning when the host sets the minimum factor
// age below the default.
func WarnIfWeakened() {
	if MinFactorAge() < defaultMinAgeDays*24*time.Hour {
		log.Printf("SECURITY twofa: %s lowers the migration factor-age gate below %d days. Freshly enrolled factors can start migrations sooner", envMinAgeDays, defaultMinAgeDays)
	}
}
