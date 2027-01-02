package twofa

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"

	"github.com/getkipper/kipper/console-api/middleware"
	"github.com/getkipper/kipper/console-api/security"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

// Handler exposes the 2FA lifecycle endpoints.
type Handler struct {
	Store    *Store
	Issuer   string
	Security *security.Notifier
	SignIn   *SignIn

	limiter        *rateLimiter
	passwordChecks chan struct{}
}

// NewHandler creates a handler with its own attempt limits. The issuer labels
// the account in authenticator apps. A nil notifier disables security events.
func NewHandler(store *Store, issuer string, notifier *security.Notifier) *Handler {
	return &Handler{Store: store, Issuer: issuer, Security: notifier, limiter: newRateLimiter(), passwordChecks: make(chan struct{}, maxPasswordChecks)}
}

func (h *Handler) emit(ctx context.Context, e security.Event) {
	if h.Security != nil {
		h.Security.Emit(ctx, e)
	}
}

// identity resolves the caller's storage key and claims, rejecting tokens
// without the issuer/subject pair the key derives from.
func identity(r *http.Request) (*middleware.Claims, string, error) {
	claims := middleware.UserFromContext(r.Context())
	key, err := userKey(claims)
	if err != nil {
		return nil, "", err
	}
	return claims, key, nil
}

// EnrollHandler consumes a one-time bootstrap code issued by kip and returns
// the pending enrollment secret. A token alone cannot authorize enrollment.
// POST /api/v1/auth/2fa/enroll
func (h *Handler) EnrollHandler(w http.ResponseWriter, r *http.Request) {
	claims, key, err := identity(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req struct {
		BootstrapCode string `json:"bootstrap_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.BootstrapCode == "" {
		respondError(w, http.StatusBadRequest, "bootstrap_code is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// A page reload during setup should preserve an unused bootstrap code.
	if conflict, err := h.Store.enrollmentConflict(ctx, key, claims.Subject); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to check the enrollment state")
		return
	} else if conflict != "" {
		respondError(w, http.StatusConflict, conflict)
		return
	}

	if wait := h.limiter.wait("bootstrap/" + key); wait > 0 {
		respondError(w, http.StatusTooManyRequests, tooManyAttempts(wait))
		return
	}
	if err := h.Store.consumeBootstrapCode(ctx, claims.Email, req.BootstrapCode); err != nil {
		if h.limiter.recordFailure("bootstrap/" + key) {
			h.emit(ctx, security.Event{
				Kind:    "twofa_lockout",
				User:    claims.Email,
				Summary: fmt.Sprintf("repeated failed 2FA bootstrap attempts for %s", claims.Email),
			})
		}
		respondError(w, http.StatusForbidden, err.Error())
		return
	}
	h.limiter.reset("bootstrap/" + key)

	secret, err := newTOTPSecret()
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f := &factor{
		State:     factorStatePending,
		Secret:    secret,
		Issuer:    claims.Issuer,
		Subject:   claims.Subject,
		Email:     claims.Email,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.Store.createPending(ctx, key, f); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}

	h.emit(ctx, security.Event{
		Kind:    "twofa_enrollment_started",
		User:    claims.Email,
		Summary: fmt.Sprintf("2FA enrollment started for %s", claims.Email),
	})

	respondJSON(w, http.StatusOK, map[string]string{
		"otpauth_uri": signinfactor.OTPAuthURI(h.Issuer, claims.Email, secret),
		"secret":      base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret),
	})
}

// ConfirmHandler activates the factor and returns recovery codes once. The
// migration waiting period starts when the user proves possession so delaying
// confirmation cannot shorten it.
// POST /api/v1/auth/2fa/confirm
func (h *Handler) ConfirmHandler(w http.ResponseWriter, r *http.Request) {
	claims, key, err := identity(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		respondError(w, http.StatusBadRequest, "code is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	defer h.Store.lock(key)()

	f, secret, err := h.Store.find(ctx, key, claims.Subject)
	if err != nil {
		if errors.IsNotFound(err) {
			respondError(w, http.StatusNotFound, "no enrollment in progress")
			return
		}
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if f.State != factorStatePending {
		respondError(w, http.StatusConflict, "This device is already active. Use Reset to replace it.")
		return
	}
	if time.Since(f.CreatedAt) > pendingTTL {
		respondError(w, http.StatusGone, "the enrollment has expired. Start again")
		return
	}

	counter, ok := matchCode(f.Secret, req.Code, time.Now(), f.LastCounter)
	if !ok {
		// Only the person who confirms enrollment receives recovery codes.
		// Allow one attempt to prevent guessing. Restarting requires a new
		// bootstrap code.
		if delErr := h.Store.remove(ctx, secret); delErr != nil {
			respondError(w, http.StatusConflict, delErr.Error())
			return
		}
		h.emit(ctx, security.Event{
			Kind:    "twofa_confirm_failed",
			User:    claims.Email,
			Summary: fmt.Sprintf("2FA confirmation failed for %s: the pending enrollment was voided", claims.Email),
		})
		respondError(w, http.StatusForbidden, "Incorrect code. Setup was canceled. Ask an operator for a new setup code and start again.")
		return
	}
	h.limiter.forgive(key)

	plainCodes, hashes, err := newRecoveryCodes()
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	now := time.Now().UTC()
	f.State = factorStateActive
	f.EnrolledAt = now
	f.LastCounter = counter
	f.RecoveryCodes = hashes
	if err := h.Store.update(ctx, secret, f); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}

	eligibleAt := now.Add(MinFactorAge())
	h.emit(ctx, security.Event{
		Kind:    "twofa_enrolled",
		User:    claims.Email,
		Summary: fmt.Sprintf("A device was enrolled for %s. If the user did not enroll it, their account is compromised.", claims.Email),
		Fields: []security.Field{
			{Key: "migration_eligible_at", Value: eligibleAt.Format(time.RFC3339)},
			{Key: "action_if_unexpected", Value: "Once eligible, this device can authorize a cluster migration. Reset the device and account credentials now."},
		},
	})

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":         "active",
		"recovery_codes": plainCodes,
		"enrolled_at":    now.Format(time.RFC3339),
		"eligible_at":    eligibleAt.Format(time.RFC3339),
	})
}

// StatusHandler reports the caller's enrollment state, migration eligibility,
// and sign-in policy when configured.
// GET /api/v1/auth/2fa/status
func (h *Handler) StatusHandler(w http.ResponseWriter, r *http.Request) {
	claims, key, err := identity(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	minAge := MinFactorAge()
	resp := map[string]interface{}{
		"state":        "absent",
		"min_age_days": int(minAge.Hours() / 24),
	}
	if h.SignIn != nil {
		required, err := h.SignIn.Required(ctx)
		if err != nil {
			respondError(w, http.StatusInternalServerError, "the sign-in settings could not be read")
			return
		}
		resp["required_at_sign_in"] = required
	}

	f, _, err := h.Store.find(ctx, key, claims.Subject)
	if err == nil {
		switch f.State {
		case factorStatePending:
			if time.Since(f.CreatedAt) > pendingTTL {
				resp["state"] = "absent"
			} else {
				resp["state"] = "pending"
			}
		case factorStateActive:
			eligibleAt := f.EnrolledAt.Add(minAge)
			resp["state"] = "active"
			resp["enrolled_at"] = f.EnrolledAt.Format(time.RFC3339)
			resp["eligible_at"] = eligibleAt.Format(time.RFC3339)
			resp["eligible"] = !time.Now().Before(eligibleAt)
		}
	} else if !errors.IsNotFound(err) {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	respondJSON(w, http.StatusOK, resp)
}

// ResetHandler accepts a current device code or recovery code and replaces the
// factor with a pending enrollment. Confirmation restarts the migration
// waiting period. Without either code, an operator must remove the factor and
// issue a new bootstrap code.
// POST /api/v1/auth/2fa/reset
func (h *Handler) ResetHandler(w http.ResponseWriter, r *http.Request) {
	h.reset(w, r, true)
}

// RecoverHandler starts device replacement before sign-in using a recovery
// code. Users with a working device can sign in and use ResetHandler.
// POST /auth/2fa/setup/recover
func (h *Handler) RecoverHandler(w http.ResponseWriter, r *http.Request) {
	h.reset(w, r, false)
}

func (h *Handler) reset(w http.ResponseWriter, r *http.Request, acceptDeviceCode bool) {
	claims, key, err := identity(r)
	if err != nil {
		respondError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var req struct {
		Code         string `json:"code,omitempty"`
		RecoveryCode string `json:"recovery_code,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.Code == "" && req.RecoveryCode == "") {
		respondError(w, http.StatusBadRequest, "code or recovery_code is required")
		return
	}
	if req.Code != "" && !acceptDeviceCode {
		respondError(w, http.StatusBadRequest, "a recovery code is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	defer h.Store.lock(key)()

	f, secret, err := h.Store.find(ctx, key, claims.Subject)
	if err != nil {
		if errors.IsNotFound(err) {
			respondError(w, http.StatusNotFound, "no 2FA factor enrolled")
			return
		}
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if f.State != factorStateActive {
		respondError(w, http.StatusConflict, "no active factor to reset. Confirm or restart the pending enrollment")
		return
	}

	// Separate limits keep failed sign-in attempts from blocking recovery.
	limitKey := key
	if req.Code == "" {
		limitKey = "recovery/" + key
	}
	if wait := h.limiter.wait(limitKey); wait > 0 {
		respondError(w, http.StatusTooManyRequests, tooManyAttempts(wait))
		return
	}

	authorised := false
	usedRecovery := false
	if req.Code != "" {
		if counter, ok := matchCode(f.Secret, req.Code, time.Now(), f.LastCounter); ok {
			f.LastCounter = counter
			authorised = true
		}
	} else {
		if remaining, ok := consumeRecoveryCode(f.RecoveryCodes, req.RecoveryCode); ok {
			f.RecoveryCodes = remaining
			authorised = true
			usedRecovery = true
		}
	}
	if !authorised {
		if h.limiter.recordFailure(limitKey) {
			h.emit(ctx, security.Event{
				Kind:    "twofa_lockout",
				User:    claims.Email,
				Summary: fmt.Sprintf("repeated failed 2FA reset attempts for %s", claims.Email),
			})
		}
		respondError(w, http.StatusForbidden, "invalid code")
		return
	}
	h.limiter.reset(limitKey)

	if h.SignIn != nil {
		if err := h.SignIn.EndSessionsOf(ctx, claims.Subject); err != nil {
			respondError(w, http.StatusServiceUnavailable, "We couldn't end your sessions, so your device is still enrolled. Try again.")
			return
		}
	}
	newSecret, err := newTOTPSecret()
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	replacement := &factor{
		State:     factorStatePending,
		Secret:    newSecret,
		Issuer:    claims.Issuer,
		Subject:   claims.Subject,
		Email:     claims.Email,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.Store.update(ctx, secret, replacement); err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}

	h.emit(ctx, security.Event{
		Kind:    "twofa_reset",
		User:    claims.Email,
		Summary: fmt.Sprintf("2FA factor reset for %s: the old factor and recovery codes are void", claims.Email),
		Fields: []security.Field{
			{Key: "via_recovery_code", Value: fmt.Sprintf("%t", usedRecovery)},
		},
	})

	respondJSON(w, http.StatusOK, map[string]string{
		"otpauth_uri": signinfactor.OTPAuthURI(h.Issuer, claims.Email, newSecret),
		"secret":      base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(newSecret),
	})
}

// StatusFor supplies the migration plan with the factor state and eligibility
// date. Expired enrollments count as absent. Only active factors have a
// nonzero eligibility date.
func (h *Handler) StatusFor(ctx context.Context, claims *middleware.Claims) (state string, eligibleAt time.Time, eligible bool, err error) {
	key, keyErr := userKey(claims)
	if keyErr != nil {
		return "", time.Time{}, false, keyErr
	}
	f, _, getErr := h.Store.find(ctx, key, claims.Subject)
	if getErr != nil {
		if errors.IsNotFound(getErr) {
			return "absent", time.Time{}, false, nil
		}
		return "", time.Time{}, false, getErr
	}
	switch f.State {
	case factorStatePending:
		if time.Since(f.CreatedAt) > pendingTTL {
			return "absent", time.Time{}, false, nil
		}
		return "pending", time.Time{}, false, nil
	case factorStateActive:
		at := f.EnrolledAt.Add(MinFactorAge())
		return "active", at, !time.Now().Before(at), nil
	}
	return "absent", time.Time{}, false, nil
}

// ErrFactorNotEligible marks step-up failures whose message is safe to show
// the operator (age gate, missing factor). Typed so callers can distinguish
// policy refusals from transport errors.
type ErrFactorNotEligible struct{ msg string }

func (e ErrFactorNotEligible) Error() string { return e.msg }

// VerifyStepUp checks migration eligibility and atomically consumes a valid
// TOTP code. Policy failures return ErrFactorNotEligible without consuming the
// code.
func (h *Handler) VerifyStepUp(ctx context.Context, claims *middleware.Claims, code, operation string) error {
	return h.verifyCode(ctx, claims, code, operation, MinFactorAge())
}

// VerifySignInChange consumes a valid TOTP code without the migration waiting
// period. It skips verification when two-factor sign-in is off.
func (h *Handler) VerifySignInChange(ctx context.Context, claims *middleware.Claims, code string) error {
	required, err := h.SignIn.Required(ctx)
	if err != nil || !required {
		return err
	}
	return h.verifyCode(ctx, claims, code, "sign-in settings", 0)
}

func (h *Handler) verifyCode(ctx context.Context, claims *middleware.Claims, code, operation string, minAge time.Duration) error {
	key, err := userKey(claims)
	if err != nil {
		return ErrFactorNotEligible{msg: err.Error()}
	}
	if code == "" {
		return ErrFactorNotEligible{msg: "a 2FA code is required for this operation"}
	}

	defer h.Store.lock(key)()

	for attempt := 0; attempt < 3; attempt++ {
		f, secret, err := h.Store.find(ctx, key, claims.Subject)
		if err != nil {
			if errors.IsNotFound(err) {
				return ErrFactorNotEligible{msg: "There is no 2FA factor enrolled. Set one up in Settings first."}
			}
			return fmt.Errorf("reading 2FA factor: %w", err)
		}
		if f.State != factorStateActive {
			return ErrFactorNotEligible{msg: "Finish setting up two-factor authentication in Settings first."}
		}
		if eligibleAt := f.EnrolledAt.Add(minAge); time.Now().Before(eligibleAt) {
			h.emit(ctx, security.Event{
				Kind:    "twofa_young_factor_refused",
				User:    claims.Email,
				Summary: fmt.Sprintf("%s attempt by %s refused: 2FA factor is younger than the required %d days", operation, claims.Email, int(minAge.Hours()/24)),
				Fields: []security.Field{
					{Key: "eligible_at", Value: eligibleAt.Format(time.RFC3339)},
				},
			})
			return ErrFactorNotEligible{msg: fmt.Sprintf(
				"the 2FA factor is too new for this operation: it becomes eligible on %s (host operators can adjust %s)",
				eligibleAt.Format("2 January 2006 15:04 MST"), envMinAgeDays)}
		}

		if wait := h.limiter.wait(key); wait > 0 {
			return ErrFactorNotEligible{msg: tooManyAttempts(wait)}
		}
		counter, ok := matchCode(f.Secret, code, time.Now(), f.LastCounter)
		if !ok {
			if h.limiter.recordFailure(key) {
				h.emit(ctx, security.Event{
					Kind:    "twofa_lockout",
					User:    claims.Email,
					Summary: fmt.Sprintf("repeated failed 2FA attempts by %s during %s", claims.Email, operation),
				})
			}
			return ErrFactorNotEligible{msg: "invalid 2FA code"}
		}

		f.LastCounter = counter
		if err := h.Store.update(ctx, secret, f); err != nil {
			// Recheck the latest counter in case another request used
			// this code.
			continue
		}
		h.limiter.reset(key)
		return nil
	}
	return fmt.Errorf("2FA state changed concurrently. Try again")
}

func respondJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func respondError(w http.ResponseWriter, status int, message string) {
	respondJSON(w, status, map[string]string{"error": message})
}
