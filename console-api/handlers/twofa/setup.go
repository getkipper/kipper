package twofa

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"golang.org/x/crypto/bcrypt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/getkipper/kipper/console-api/middleware"
	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/dexsecrets"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

// Limit concurrent bcrypt checks to protect CPU capacity on the public setup
// page.
const maxPasswordChecks = 2

var unknownAccountHash = func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("no account has this password"), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return hash
}()

// SetupInfoHandler reports whether the login page should offer setup and
// recovery before sign-in.
// GET /auth/2fa/setup
func (h *Handler) SetupInfoHandler(w http.ResponseWriter, r *http.Request) {
	required, err := h.SignIn.Required(r.Context())
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, "the sign-in settings could not be read")
		return
	}
	respondJSON(w, http.StatusOK, map[string]bool{"required": required})
}

// WithPassword authenticates a local account from the JSON body when
// two-factor sign-in is required. Users setting up or replacing a device lack
// a token, so next must also verify a setup, recovery, or device code. The
// body is limited to 4 KiB and restored for next.
func (h *Handler) WithPassword(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		required, err := h.SignIn.Required(ctx)
		if err != nil {
			respondError(w, http.StatusServiceUnavailable, "the sign-in settings could not be read")
			return
		}
		if !required {
			respondError(w, http.StatusNotFound, "this cluster does not ask for a code at sign-in")
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
		if err != nil {
			respondError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		var credentials struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := json.Unmarshal(body, &credentials); err != nil {
			respondError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		account, ok, err := h.checkPassword(ctx, credentials.Email, credentials.Password)
		if err != nil {
			respondError(w, http.StatusServiceUnavailable, "We couldn't verify your password. Try again.")
			return
		}
		if !ok {
			respondError(w, http.StatusForbidden, "wrong email or password")
			return
		}

		r = r.WithContext(context.WithValue(ctx, middleware.UserContextKey, h.SignIn.claims(account)))
		r.Body = io.NopCloser(bytes.NewReader(body))
		next(w, r)
	}
}

func (h *Handler) checkPassword(ctx context.Context, email, password string) (signinfactor.Account, bool, error) {
	cm, err := h.Store.Client.CoreV1().ConfigMaps(dexsecrets.Namespace).Get(ctx, dexsecrets.ConfigMapName, metav1.GetOptions{})
	if err != nil {
		return signinfactor.Account{}, false, fmt.Errorf("reading the Dex configuration: %w", err)
	}
	cfg, err := dexcfg.Load(cm.Data["config.yaml"])
	if err != nil {
		return signinfactor.Account{}, false, err
	}
	account, hash, found := cfg.LocalAccount(email)
	compareWith := []byte(hash)
	if !found {
		// Run bcrypt for unknown accounts too to reduce timing differences.
		compareWith = unknownAccountHash
	}

	select {
	case h.passwordChecks <- struct{}{}:
		defer func() { <-h.passwordChecks }()
	case <-ctx.Done():
		return signinfactor.Account{}, false, ctx.Err()
	}
	matches := bcrypt.CompareHashAndPassword(compareWith, []byte(password)) == nil
	return account, found && matches, nil
}
