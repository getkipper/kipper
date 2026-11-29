package handlers

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getkipper/kipper/controller/pkg/appowner"
	"github.com/getkipper/kipper/controller/pkg/basicauth"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

// BasicAuth provides handlers for HTTP basic authentication management.
type BasicAuth struct {
	Client   kubernetes.Interface
	CRClient crclient.Client
}

type basicAuthResponse struct {
	Enabled bool     `json:"enabled"`
	Users   []string `json:"users"`
	Problem string   `json:"problem,omitempty"`
}

type basicAuthRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Get returns the basic auth status and list of usernames.
// GET /api/v1/projects/{name}/apps/{app}/basic-auth
func (ba *BasicAuth) Get(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app, _ := url.PathUnescape(chi.URLParam(r, "app"))

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var appCR kipperv1.App
	if err := ba.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
		if errors.IsNotFound(err) {
			respondJSON(w, http.StatusOK, basicAuthResponse{Users: []string{}})
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to read the app")
		return
	}

	enabled := appCR.Spec.Route != nil && appCR.Spec.Route.BasicAuth

	users, problem, err := parseHtpasswdUsernames(ctx, ba.Client, project, app)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to read the basic auth users")
		return
	}

	respondJSON(w, http.StatusOK, basicAuthResponse{Enabled: enabled, Users: users, Problem: problem})
}

// Set saves a basic auth user with a bcrypt password hash, then enables basic
// auth. If enabling fails, the user remains saved and the response reports it.
// PUT /api/v1/projects/{name}/apps/{app}/basic-auth
func (ba *BasicAuth) Set(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app, _ := url.PathUnescape(chi.URLParam(r, "app"))

	var req basicAuthRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Username == "" || req.Password == "" {
		respondError(w, http.StatusBadRequest, "username and password are required")
		return
	}
	if err := basicauth.ValidateUsername(req.Username); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := basicauth.ValidatePassword(req.Password); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var appCR kipperv1.App
	if err := ba.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
		if errors.IsNotFound(err) {
			respondError(w, http.StatusNotFound, "app not found")
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to read the app")
		return
	}
	if appCR.Spec.Route == nil {
		respondError(w, http.StatusConflict, fmt.Sprintf("app %q has no route to protect. Add one first", app))
		return
	}
	if appCR.DeletionTimestamp != nil {
		respondError(w, http.StatusConflict, fmt.Sprintf("app %q is being deleted", app))
		return
	}
	// App ownership lets garbage collection delete these users with the App,
	// so a replacement App with the same name starts without them.
	var owners []metav1.OwnerReference
	owner := appowner.Reference(kipperv1.GroupVersion.String(), app, appCR.UID)
	if appCR.UID != "" {
		owners = []metav1.OwnerReference{owner}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}

	secretName := basicauth.SecretName(app)
	secret, err := ba.Client.CoreV1().Secrets(project).Get(ctx, secretName, metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: project,
				Labels: map[string]string{
					"app":                          app,
					"app.kubernetes.io/managed-by": "kipper",
				},
				OwnerReferences: owners,
			},
			Data: map[string][]byte{
				basicauth.UsersKey: []byte(req.Username + ":" + string(hash) + "\n"),
			},
		}
		if _, err := ba.Client.CoreV1().Secrets(project).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			respondError(w, http.StatusInternalServerError, "failed to create basic auth secret")
			return
		}
	case err != nil:
		respondError(w, http.StatusInternalServerError, "failed to read basic auth secret")
		return
	default:
		current, err := basicauth.Htpasswd(secret)
		if err != nil {
			respondError(w, http.StatusConflict, err.Error())
			return
		}
		// Require Kipper labels for adoption, as the reconciler does, to preserve
		// ownership of manually created Secrets and those managed by other controllers.
		switch {
		case appowner.OwnedByAnotherApp(secret.OwnerReferences, appCR.UID):
			respondError(w, http.StatusConflict, fmt.Sprintf("secret %s is owned by another app, usually an earlier app with this name that is being deleted. Try again once it is gone", secret.Name))
			return
		case owners != nil && secret.Labels["app"] == app && secret.Labels["app.kubernetes.io/managed-by"] == "kipper":
			if refs, ok := appowner.Take(secret.OwnerReferences, owner); ok {
				secret.OwnerReferences = refs
			}
		}
		updated, _ := basicauth.Put(current, req.Username, string(hash))
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[basicauth.UsersKey] = []byte(updated)
		if _, err := ba.Client.CoreV1().Secrets(project).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			respondError(w, http.StatusInternalServerError, "failed to update basic auth secret")
			return
		}
	}

	uid := appCR.UID
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var appCR kipperv1.App
		if err := ba.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
			return err
		}
		if appCR.UID != uid {
			return errAppCreatedAgain
		}
		if appCR.Spec.Route == nil {
			return fmt.Errorf("app %q has no route", app)
		}
		if appCR.Spec.Route.BasicAuth {
			return nil
		}
		appCR.Spec.Route.BasicAuth = true
		return ba.CRClient.Update(ctx, &appCR)
	})
	if stderrors.Is(err, errAppCreatedAgain) {
		respondError(w, http.StatusConflict, "the app was deleted and created again while the user was being saved, so basic auth was not turned on. Add the user again")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "the user is saved, but turning basic auth on failed. Try again")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "saved", "username": req.Username})
}

// errAppCreatedAgain reports that the App was deleted and created again during
// Set or Delete, so the request leaves the replacement App unchanged.
var errAppCreatedAgain = stderrors.New("app was created again")

// Delete turns basic auth off, then deletes the previously read users Secret.
// A replacement Secret or changes to its type or data prevent deletion and are
// reported. Metadata-only changes are retried. Failures report the resulting state.
// DELETE /api/v1/projects/{name}/apps/{app}/basic-auth
func (ba *BasicAuth) Delete(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app, _ := url.PathUnescape(chi.URLParam(r, "app"))

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	secrets := ba.Client.CoreV1().Secrets(project)
	stored, err := secrets.Get(ctx, basicauth.SecretName(app), metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		stored = nil
	case err != nil:
		respondError(w, http.StatusInternalServerError, "failed to read the basic auth users. Nothing was changed")
		return
	}

	// Pin the first App UID so retries preserve a replacement App with the same name.
	var uid types.UID
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var appCR kipperv1.App
		if err := ba.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
			return crclient.IgnoreNotFound(err)
		}
		if uid == "" {
			uid = appCR.UID
		} else if appCR.UID != uid {
			return errAppCreatedAgain
		}
		if appCR.Spec.Route == nil || !appCR.Spec.Route.BasicAuth {
			return nil
		}
		appCR.Spec.Route.BasicAuth = false
		return ba.CRClient.Update(ctx, &appCR)
	})
	if stderrors.Is(err, errAppCreatedAgain) {
		respondError(w, http.StatusConflict, "the app was deleted and created again while basic auth was being turned off, so nothing was changed. Reload to see it")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to turn basic auth off. Nothing was changed")
		return
	}
	if stored == nil {
		// A Secret created after the read belongs to a concurrent add.
		respondJSON(w, http.StatusOK, map[string]string{"status": "removed"})
		return
	}
	err = basicauth.DeleteIfUnchanged(ctx, secrets, stored)
	switch {
	case errors.IsConflict(err):
		respondError(w, http.StatusConflict, "basic auth is off, but its users changed while it was being turned off, so they were kept. Reload to see them")
		return
	case err != nil && !errors.IsNotFound(err):
		respondError(w, http.StatusInternalServerError, "basic auth is off, but its stored users could not be deleted. They can sign in again when basic auth is turned on")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

// DeleteUser removes a single user and preserves the current basic auth setting.
// If basic auth is on, removing the last user locks the route until a user is
// added. Delete turns basic auth off and makes the route public.
// DELETE /api/v1/projects/{name}/apps/{app}/basic-auth/{username}
func (ba *BasicAuth) DeleteUser(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app, _ := url.PathUnescape(chi.URLParam(r, "app"))
	username, _ := url.PathUnescape(chi.URLParam(r, "username"))

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	secretName := basicauth.SecretName(app)
	secret, err := ba.Client.CoreV1().Secrets(project).Get(ctx, secretName, metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		respondError(w, http.StatusNotFound, "no basic auth configured")
		return
	case err != nil:
		respondError(w, http.StatusInternalServerError, "failed to read the basic auth users")
		return
	}

	current, err := basicauth.Htpasswd(secret)
	if err != nil {
		respondError(w, http.StatusConflict, err.Error())
		return
	}
	remaining, found := basicauth.Remove(current, username)
	if !found {
		respondError(w, http.StatusNotFound, "no such user")
		return
	}
	if remaining == "" {
		rv := secret.ResourceVersion
		err = ba.Client.CoreV1().Secrets(project).Delete(ctx, secretName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}})
		if errors.IsNotFound(err) {
			err = nil
		}
	} else {
		secret.Data[basicauth.UsersKey] = []byte(remaining)
		_, err = ba.Client.CoreV1().Secrets(project).Update(ctx, secret, metav1.UpdateOptions{})
	}
	switch {
	case errors.IsConflict(err):
		respondError(w, http.StatusConflict, "the users changed while removing this one. Reload and try again")
		return
	case err != nil:
		respondError(w, http.StatusInternalServerError, "failed to update basic auth users")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "removed", "username": username})
}

// parseHtpasswdUsernames returns stored usernames, or an empty list and a
// problem message for an unsupported Secret format. A missing Secret returns
// an empty list. Other read failures return an error.
func parseHtpasswdUsernames(ctx context.Context, client kubernetes.Interface, namespace, app string) ([]string, string, error) {
	secret, err := client.CoreV1().Secrets(namespace).Get(ctx, basicauth.SecretName(app), metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		return []string{}, "", nil
	case err != nil:
		return nil, "", err
	}
	htpasswd, err := basicauth.Htpasswd(secret)
	if err != nil {
		return []string{}, err.Error(), nil //nolint:nilerr // Unsupported Secret formats are reported in the response.
	}
	if users := basicauth.Usernames(htpasswd); users != nil {
		return users, "", nil
	}
	return []string{}, "", nil
}
