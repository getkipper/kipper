package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/console-api/middleware"
	"github.com/getkipper/kipper/console-api/security"
	"github.com/getkipper/kipper/console-api/uisession"
	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/signinfactor"
)

// Users provides handlers for user management.
type Users struct {
	Client    kubernetes.Interface
	RoleStore *middleware.RoleStore
	// Security records account mutations. Deleting or demoting admins is
	// the quiet first move before silencing notification channels, so the
	// mutation itself alerts — while the current recipient list still
	// includes everyone about to be cut out.
	Security *security.Notifier
	// UISessions revokes a removed user's service-UI sessions. Record
	// deletion is the authoritative revocation path (the role check is only
	// defense-in-depth), so removing a user must delete their session
	// records. Nil skips it (record deletion is best effort).
	UISessions *uisession.RecordStore
	// GrafanaURL returns the public Grafana URL while its route is live, "" otherwise. Nil means no route.
	GrafanaURL func(ctx context.Context) string
	Factors    AccountFactors
}

// AccountFactors maintains second factors across password resets and account
// removal.
type AccountFactors interface {
	// Move associates the existing factor with the user's new ID.
	Move(ctx context.Context, from, to signinfactor.Account) error
	// Forget deletes the factor of a removed account.
	Forget(ctx context.Context, account signinfactor.Account) error
}

// recipientSnapshot captures who must hear about an account mutation,
// taken BEFORE the mutation runs: the current admins plus the affected
// account. Resolving recipients any later would let a deletion or demotion
// cut its own victim out of the alert.
func (u *Users) recipientSnapshot(affected string) []string {
	seen := map[string]bool{}
	var recipients []string
	for email, role := range u.RoleStore.ListUsers() {
		if role == middleware.RoleAdmin && !seen[email] {
			seen[email] = true
			recipients = append(recipients, email)
		}
	}
	if affected != "" && !seen[affected] {
		recipients = append(recipients, affected)
	}
	return recipients
}

// emitUserEvent reports one account mutation, naming the acting admin and
// the affected account, delivered to the pre-mutation recipient snapshot.
func (u *Users) emitUserEvent(r *http.Request, recipients []string, kind, summary string, fields ...security.Field) {
	if u.Security == nil {
		return
	}
	actor := ""
	if claims := middleware.UserFromContext(r.Context()); claims != nil {
		actor = claims.Email
	}
	u.Security.Emit(r.Context(), security.Event{Kind: kind, User: actor, Summary: summary, Fields: fields, Recipients: recipients})
}

type userResponse struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

type userListEntry struct {
	Email      string `json:"email"`
	Role       string `json:"role"`
	Monitoring bool   `json:"monitoring"`
}

type meResponse struct {
	Email      string `json:"email"`
	Name       string `json:"name"`
	Role       string `json:"role"`
	Monitoring bool   `json:"monitoring"`
	GrafanaURL string `json:"grafanaUrl,omitempty"`
}

type createUserRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Role     string `json:"role"`
}

type updateRoleRequest struct {
	Role string `json:"role"`
}

// List returns users, roles, and monitoring access for display.
// GET /api/v1/users
func (u *Users) List(w http.ResponseWriter, _ *http.Request) {
	users := u.RoleStore.ListUsers()
	holders := u.RoleStore.MonitoringHolders()

	result := make([]userListEntry, 0, len(users))
	for email, role := range users {
		result = append(result, userListEntry{Email: email, Role: role, Monitoring: holders[email]})
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Email < result[j].Email
	})

	respondJSON(w, http.StatusOK, result)
}

// Create creates a new user in both the role store and Dex.
// POST /api/v1/users
func (u *Users) Create(w http.ResponseWriter, r *http.Request) {
	var req createUserRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Email == "" || req.Password == "" {
		respondError(w, http.StatusBadRequest, "email and password are required")
		return
	}

	if err := validatePassword(req.Password); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Role == "" {
		req.Role = middleware.RoleDeployer
	}

	if req.Role != middleware.RoleAdmin && req.Role != middleware.RoleDeployer && req.Role != middleware.RoleViewer {
		respondError(w, http.StatusBadRequest, "role must be admin, deployer, or viewer")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	recipients := u.recipientSnapshot(req.Email)

	// Add to Dex static passwords
	if err := u.addDexUser(ctx, req.Email, req.Password); err != nil {
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to add user to Dex: %v", err))
		return
	}

	// Add to role store
	if err := u.RoleStore.SetRole(ctx, req.Email, req.Role); err != nil {
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to set role: %v", err))
		return
	}

	u.emitUserEvent(r, recipients, "user_created",
		fmt.Sprintf("user %s created with role %s", req.Email, req.Role),
		security.Field{Key: "user", Value: req.Email},
		security.Field{Key: "role", Value: req.Role})
	respondJSON(w, http.StatusOK, userResponse{Email: req.Email, Role: req.Role})
}

// UpdateRole changes the role for the exact email address. When security alerts
// are enabled, it includes the affected user and the admins identified before
// the change as recipients.
// PUT /api/v1/users/{email}/role
func (u *Users) UpdateRole(w http.ResponseWriter, r *http.Request) {
	email, _ := url.PathUnescape(chi.URLParam(r, "email"))

	var req updateRoleRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Role != middleware.RoleAdmin && req.Role != middleware.RoleDeployer && req.Role != middleware.RoleViewer {
		respondError(w, http.StatusBadRequest, "role must be admin, deployer, or viewer")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !u.requireStoredSpelling(ctx, w, email, false) {
		return
	}
	previousRole := u.RoleStore.GetRole(email)
	recipients := u.recipientSnapshot(email)
	if err := u.RoleStore.SetRole(ctx, email, req.Role); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to update role")
		return
	}

	u.emitUserEvent(r, recipients, "user_role_changed",
		fmt.Sprintf("role of %s changed from %s to %s", email, previousRole, req.Role),
		security.Field{Key: "user", Value: email},
		security.Field{Key: "previous_role", Value: previousRole},
		security.Field{Key: "new_role", Value: req.Role})
	respondJSON(w, http.StatusOK, userResponse{Email: email, Role: req.Role})
}

// Delete removes the exact email address from Dex and the role store.
// When session cleanup is configured, it runs before and after removal.
// If the second pass fails, the account stays deleted and a retry can return
// 404 if another address differs only in capitalization.
// DELETE /api/v1/users/{email}
func (u *Users) Delete(w http.ResponseWriter, r *http.Request) {
	email, _ := url.PathUnescape(chi.URLParam(r, "email"))

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	if !u.requireStoredSpelling(ctx, w, email, false) {
		return
	}
	recipients := u.recipientSnapshot(email)
	removedRole := u.RoleStore.GetRole(email)

	// Revoke sessions first because reusing the email would reactivate old
	// cookies once the role check passes again. The email hash on session
	// records lets us find them without the Dex subject. If revocation fails,
	// leave the account intact so the admin can retry safely.
	if u.UISessions != nil {
		if err := u.UISessions.DeleteBySubject(ctx, email); err != nil {
			respondError(w, http.StatusInternalServerError, "failed to revoke user sessions: no account state changed, retry")
			return
		}
	}

	if err := u.removeDexUser(ctx, email); err != nil {
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to remove from Dex: %v", err))
		return
	}

	if err := u.RoleStore.RemoveUser(ctx, email); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to remove role")
		return
	}

	// New sessions can start between the first cleanup and role removal.
	if u.UISessions != nil {
		if err := u.UISessions.DeleteBySubject(ctx, email); err != nil {
			respondError(w, http.StatusInternalServerError, "The user was removed. Try again to end their remaining service sessions.")
			return
		}
	}

	u.emitUserEvent(r, recipients, "user_deleted",
		fmt.Sprintf("user %s (%s) deleted", email, removedRole),
		security.Field{Key: "user", Value: email},
		security.Field{Key: "role", Value: removedRole})
	w.WriteHeader(http.StatusNoContent)
}

// GrantMonitoring lets a user see every project's metrics and logs in Grafana.
// PUT /api/v1/users/{email}/monitoring
func (u *Users) GrantMonitoring(w http.ResponseWriter, r *http.Request) {
	u.setMonitoring(w, r, true)
}

// RevokeMonitoring removes the explicit grant. Admins retain access through their role.
// DELETE /api/v1/users/{email}/monitoring
func (u *Users) RevokeMonitoring(w http.ResponseWriter, r *http.Request) {
	u.setMonitoring(w, r, false)
}

func (u *Users) setMonitoring(w http.ResponseWriter, r *http.Request, granted bool) {
	email, _ := url.PathUnescape(chi.URLParam(r, "email"))

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if !u.requireStoredSpelling(ctx, w, email, false) {
		return
	}
	recipients := u.recipientSnapshot(email)
	if err := u.RoleStore.SetMonitoring(ctx, email, granted); err != nil {
		if errors.Is(err, middleware.ErrUnknownUser) {
			respondError(w, http.StatusNotFound, "user not found")
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to update monitoring access")
		return
	}

	kind, summary := "user_monitoring_granted", fmt.Sprintf("%s can now see every project's metrics and logs in Grafana", email)
	if !granted {
		kind, summary = "user_monitoring_revoked", fmt.Sprintf("The monitoring grant for %s was removed. Cluster admins retain access.", email)
	}
	u.emitUserEvent(r, recipients, kind, summary, security.Field{Key: "user", Value: email})
	w.WriteHeader(http.StatusNoContent)
}

// ResetPassword returns a generated password after creating or updating the
// local Dex account and attempting to restart Dex. It revokes service sessions when
// configured and rejects an address that differs from the local account
// only in case.
// POST /api/v1/users/{email}/reset-password
func (u *Users) ResetPassword(w http.ResponseWriter, r *http.Request) {
	email, _ := url.PathUnescape(chi.URLParam(r, "email"))

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	passBytes := make([]byte, 12)
	if _, err := rand.Read(passBytes); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to generate password")
		return
	}
	newPassword := hex.EncodeToString(passBytes)

	if !u.requireStoredSpelling(ctx, w, email, true) {
		return
	}
	recipients := u.recipientSnapshot(email)

	// Service UI sessions identify users by email, so changing the Dex user
	// ID alone leaves them active.
	if u.UISessions != nil {
		if err := u.UISessions.DeleteBySubject(ctx, email); err != nil {
			respondError(w, http.StatusInternalServerError, "The password reset failed because the user's service sessions could not be ended. Try again.")
			return
		}
	}

	if err := u.resetDexPassword(ctx, email, newPassword); err != nil {
		respondError(w, http.StatusInternalServerError, fmt.Sprintf("failed to reset password: %v", err))
		return
	}

	u.emitUserEvent(r, recipients, "user_password_reset",
		fmt.Sprintf("password of %s was reset", email),
		security.Field{Key: "user", Value: email})
	respondJSON(w, http.StatusOK, map[string]string{
		"email":    email,
		"password": newPassword,
	})
}

// Me returns the current user's info including role.
// GET /api/v1/me
func (u *Users) Me(w http.ResponseWriter, r *http.Request) {
	claims := middleware.UserFromContext(r.Context())
	if claims == nil {
		respondError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	resp := meResponse{Email: claims.Email, Name: claims.Name, Role: middleware.RoleFromContext(r.Context())}
	if _, allowed := u.RoleStore.MonitoringAccess(claims.Email); allowed {
		resp.Monitoring = true
		if u.GrafanaURL != nil {
			resp.GrafanaURL = u.GrafanaURL(r.Context())
		}
	}
	respondJSON(w, http.StatusOK, resp)
}

// resetDexPassword creates a missing account or replaces its password and user
// ID, then restarts Dex. Moving the factor to the new ID is best effort.
func (u *Users) resetDexPassword(ctx context.Context, email, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}
	userID, err := newDexUserID()
	if err != nil {
		return err
	}
	cm, err := u.Client.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading Dex config: %w", err)
	}
	cfg, err := dexcfg.Load(cm.Data["config.yaml"])
	if err != nil {
		return err
	}
	// A local account may have been created since the first address check.
	if account, _, found := cfg.LocalAccount(email); found && account.Email != email {
		return fmt.Errorf("the stored address is %s", account.Email)
	}
	previous, found := cfg.ReplaceCredentials(email, string(hash), userID)
	if !found {
		return u.addDexUser(ctx, email, password)
	}
	if cm.Data["config.yaml"], err = cfg.Marshal(); err != nil {
		return err
	}
	if _, err := u.Client.CoreV1().ConfigMaps("dex").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating Dex config: %w", err)
	}
	if u.Factors != nil {
		// The password is already saved. Return it to the admin even if
		// the user needs to enroll again.
		if err := u.Factors.Move(ctx, previous, signinfactor.Account{UserID: userID, Email: email}); err != nil {
			log.Printf("resetDexPassword: the second factor was not kept: %v", err)
		}
	}
	return u.restartDex(ctx)
}

func newDexUserID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating user ID: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// addDexUser adds a static password entry to the Dex ConfigMap.
func (u *Users) addDexUser(ctx context.Context, email, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hashing password: %w", err)
	}

	userID, err := newDexUserID()
	if err != nil {
		return err
	}

	cm, err := u.Client.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading Dex config: %w", err)
	}

	configYAML := cm.Data["config.yaml"]

	// Parse the YAML to find the staticPasswords section
	var config map[string]interface{}
	if err := yaml.Unmarshal([]byte(configYAML), &config); err != nil {
		return fmt.Errorf("parsing Dex config: %w", err)
	}

	passwords, _ := config["staticPasswords"].([]interface{})

	// Check if user already exists
	username := strings.Split(email, "@")[0]
	for _, p := range passwords {
		if entry, ok := p.(map[string]interface{}); ok {
			// Dex treats email addresses that differ only in case as the
			// same account.
			if stored, _ := entry["email"].(string); strings.EqualFold(stored, email) {
				return fmt.Errorf("user %s already exists", email)
			}
		}
	}

	newEntry := map[string]interface{}{
		"email":    email,
		"hash":     string(hash),
		"username": username,
		"userID":   userID,
	}
	passwords = append(passwords, newEntry)
	config["staticPasswords"] = passwords

	newYAML, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshaling Dex config: %w", err)
	}

	cm.Data["config.yaml"] = string(newYAML)
	if _, err := u.Client.CoreV1().ConfigMaps("dex").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating Dex config: %w", err)
	}

	// Restart Dex to pick up the new user
	return u.restartDex(ctx)
}

// requireStoredSpelling allows unknown addresses so callers can retry a
// deletion or create a missing password account. It returns false and writes
// 404 for a case mismatch or 500 if the account lookup fails.
//
// Roles and sessions distinguish email case, so a password account and a
// single sign-on account can differ only in case. For password resets, an
// exact role match cannot override a differently cased Dex address.
func (u *Users) requireStoredSpelling(ctx context.Context, w http.ResponseWriter, email string, reset bool) bool {
	cm, err := u.Client.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		respondError(w, http.StatusInternalServerError, "We couldn't read the user account. Nothing changed. Try again.")
		return false
	}
	other := ""
	if err == nil {
		cfg, err := dexcfg.Load(cm.Data["config.yaml"])
		if err != nil {
			respondError(w, http.StatusInternalServerError, "We couldn't read the user account. Nothing changed.")
			return false
		}
		if account, _, found := cfg.LocalAccount(email); found {
			if account.Email == email {
				return true
			}
			other = account.Email
		}
	}
	if other == "" || !reset {
		for name := range u.RoleStore.ListUsers() {
			if name == email {
				return true
			}
			if strings.EqualFold(name, email) {
				other = name
			}
		}
	}
	if other == "" {
		return true
	}
	respondError(w, http.StatusNotFound, fmt.Sprintf("The requested address %s differs only in capitalization from the stored address %s.", email, other))
	return false
}

// removeDexUser removes a static password entry from the Dex ConfigMap.
func (u *Users) removeDexUser(ctx context.Context, email string) error {
	cm, err := u.Client.CoreV1().ConfigMaps("dex").Get(ctx, "dex-config", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading Dex config: %w", err)
	}

	var config map[string]interface{}
	if err := yaml.Unmarshal([]byte(cm.Data["config.yaml"]), &config); err != nil {
		return fmt.Errorf("parsing Dex config: %w", err)
	}

	passwords, _ := config["staticPasswords"].([]interface{})
	originalCount := len(passwords)
	var filtered []interface{}
	var removed []signinfactor.Account
	for _, p := range passwords {
		if entry, ok := p.(map[string]interface{}); ok {
			if entry["email"] == email {
				userID, _ := entry["userID"].(string)
				removed = append(removed, signinfactor.Account{UserID: userID, Email: email})
				log.Printf("removeDexUser: removing entry for %s", email)
				continue
			}
		}
		filtered = append(filtered, p)
	}

	if len(filtered) == originalCount {
		log.Printf("removeDexUser: email %q not found in %d static passwords", email, originalCount)
	}

	config["staticPasswords"] = filtered

	newYAML, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshaling Dex config: %w", err)
	}

	cm.Data["config.yaml"] = string(newYAML)
	if _, err := u.Client.CoreV1().ConfigMaps("dex").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating Dex config: %w", err)
	}

	log.Printf("removeDexUser: successfully updated ConfigMap, %d -> %d passwords", originalCount, len(filtered))
	if u.Factors != nil {
		for _, account := range removed {
			if err := u.Factors.Forget(ctx, account); err != nil {
				log.Printf("removeDexUser: failed to delete the removed account's second factor: %v", err)
			}
		}
	}
	return u.restartDex(ctx)
}

func (u *Users) restartDex(ctx context.Context) error {
	deploy, err := u.Client.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
	if err != nil {
		return nil //nolint:nilerr // non-fatal — Dex restart is best-effort
	}

	if deploy.Spec.Template.Annotations == nil {
		deploy.Spec.Template.Annotations = make(map[string]string)
	}
	deploy.Spec.Template.Annotations["kipper.run/restartedAt"] = time.Now().Format(time.RFC3339)
	_, err = u.Client.AppsV1().Deployments("dex").Update(ctx, deploy, metav1.UpdateOptions{})
	return err
}
