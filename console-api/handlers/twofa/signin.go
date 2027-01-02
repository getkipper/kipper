package twofa

import (
	"context"
	stderrors "errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"

	"github.com/getkipper/kipper/console-api/middleware"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
	"github.com/getkipper/kipper/controller/pkg/uisessions"
)

// SignIn synchronizes Kipper factors with Dex. Issuer labels the authenticator
// app entry, and TokenIssuer identifies the Dex issuer in account keys.
type SignIn struct {
	Store         *Store
	Dex           *signinfactor.Store
	Issuer        string
	TokenIssuer   string
	Required      func(ctx context.Context) (bool, error)
	EndUISessions func(ctx context.Context) error
}

func (s *SignIn) claims(account signinfactor.Account) *middleware.Claims {
	claims := &middleware.Claims{Email: account.Email}
	claims.Issuer = s.TokenIssuer
	claims.Subject = signinfactor.Subject(account.UserID, signinfactor.LocalConnector)
	return claims
}

// Prepare removes stale local Dex identities and sessions, then installs
// active factors or locks accounts without one. Locks prevent password holders
// from enrolling directly in Dex. Preparation continues after individual
// account failures and returns the combined errors.
func (s *SignIn) Prepare(ctx context.Context, accounts []signinfactor.Account) error {
	if err := s.Dex.ForgetOthers(ctx, accounts); err != nil {
		return err
	}
	var failed []error
	for _, account := range accounts {
		if err := s.prepareOne(ctx, account); err != nil {
			failed = append(failed, fmt.Errorf("preparing %s: %w", account.Email, err))
		}
	}
	return stderrors.Join(failed...)
}

func (s *SignIn) prepareOne(ctx context.Context, account signinfactor.Account) error {
	key, err := userKey(s.claims(account))
	if err != nil {
		return err
	}
	defer s.Store.lock(key)()
	_, err = s.prepareLocked(ctx, account, key)
	return err
}

// prepareLocked synchronizes one account and reports whether it has an active
// factor. Hold the account lock so a concurrent confirmation cannot be
// overwritten by a lock.
func (s *SignIn) prepareLocked(ctx context.Context, account signinfactor.Account, key string) (bool, error) {
	f, _, err := s.Store.find(ctx, key, s.claims(account).Subject)
	if err != nil && !errors.IsNotFound(err) {
		return false, err
	}
	if err != nil || f.State != factorStateActive {
		return false, s.Dex.Lock(ctx, account)
	}
	return true, s.Dex.Set(ctx, account, f.Secret, s.Issuer, int64(f.LastCounter)) //nolint:gosec // a time step fits
}

// Withdraw deletes the listed Dex identities while preserving device
// enrollments in Kipper.
func (s *SignIn) Withdraw(ctx context.Context, accounts []signinfactor.Account) error {
	for _, account := range accounts {
		if err := s.Dex.Remove(ctx, account); err != nil {
			return err
		}
	}
	return nil
}

// EndSessions revokes local Dex sessions, then all Grafana and service UI
// sessions because they lack sign-in method information. Issued ID tokens
// remain valid until expiration.
func (s *SignIn) EndSessions(ctx context.Context) error {
	if err := s.Dex.EndLocalSessions(ctx); err != nil {
		return err
	}
	return s.EndUISessions(ctx)
}

// EndSessionsOf revokes local Dex and matching service UI sessions when
// two-factor sign-in is required. This prevents someone with the old device
// from retaining a session after replacement.
func (s *SignIn) EndSessionsOf(ctx context.Context, subject string) error {
	required, err := s.Required(ctx)
	if err != nil || !required {
		return err
	}
	if err := s.Dex.EndSessionsOf(ctx, subject); err != nil {
		return err
	}
	return uisessions.DeleteFor(ctx, s.Store.Client, uisessions.Namespace, subject)
}

// Move updates the stored factor's subject for a new user ID. It succeeds if
// the account has no factor.
func (s *SignIn) Move(ctx context.Context, from, to signinfactor.Account) error {
	claims := s.claims(from)
	key, err := userKey(claims)
	if err != nil {
		return err
	}
	defer s.Store.lock(key)()
	f, secret, err := s.Store.find(ctx, key, claims.Subject)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	f.Subject = s.claims(to).Subject
	return s.Store.update(ctx, secret, f)
}

// Forget removes all matching Kipper factors and succeeds if none exist.
func (s *SignIn) Forget(ctx context.Context, account signinfactor.Account) error {
	claims := s.claims(account)
	key, err := userKey(claims)
	if err != nil {
		return err
	}
	defer s.Store.lock(key)()
	for {
		_, secret, err := s.Store.find(ctx, key, claims.Subject)
		if errors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.Store.remove(ctx, secret); err != nil {
			return err
		}
	}
}

// rememberCode saves the time step Dex accepted to prevent reuse across
// operations or after replacing the Dex factor. The counter must advance
// unless this request was already confirmed and the stored counter matches.
// The caller must hold the account lock.
func (s *SignIn) rememberCode(ctx context.Context, account signinfactor.Account, key string, confirmed bool) error {
	counter, err := s.Dex.LastUsedCounter(ctx, account)
	if err != nil {
		return err
	}
	f, secret, err := s.Store.find(ctx, key, s.claims(account).Subject)
	if err != nil {
		return err
	}
	accepted := uint64(max(counter, 0)) //nolint:gosec // not negative
	if confirmed && accepted == f.LastCounter {
		return nil
	}
	if accepted <= f.LastCounter {
		return stderrors.New("dex accepted a code without advancing the stored counter")
	}
	f.LastCounter = accepted
	return s.Store.update(ctx, secret, f)
}
