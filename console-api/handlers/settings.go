package handlers

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
)

// Settings provides handlers for per-app security and configuration settings.
type Settings struct {
	Client   kubernetes.Interface
	CRClient crclient.Client
}

type appSettings struct {
	AppUID            string         `json:"app_uid,omitempty"`
	RouteAddress      *string        `json:"route_address,omitempty"`
	SecurityHeaders   bool           `json:"security_headers"`
	InstanceHeader    bool           `json:"instance_header"`
	RateLimit         int            `json:"rate_limit"`
	RequireAPIKey     *bool          `json:"require_api_key,omitempty"`
	CSPAllowlist      []string       `json:"csp_allowlist"`
	Redirects         []redirectRule `json:"redirects"`
	BasicAuth         bool           `json:"basic_auth"`
	InternalPaths     *[]string      `json:"internal_paths,omitempty"`
	PublicPaths       *[]string      `json:"public_paths,omitempty"`
	NoAuthPaths       *[]string      `json:"no_auth_paths,omitempty"`
	PathListsBefore   *pathLists     `json:"path_lists_before,omitempty"`
	APIKeyGatePending bool           `json:"api_key_gate_pending"`
}

// pathLists records the original access settings so the API can apply just
// the client's edits and preserve concurrent changes.
type pathLists struct {
	RequireAPIKey *bool    `json:"require_api_key,omitempty"`
	InternalPaths []string `json:"internal_paths"`
	PublicPaths   []string `json:"public_paths"`
	NoAuthPaths   []string `json:"no_auth_paths"`
}

// editedPaths applies additions and removals to the latest stored list and
// validates the merged size. Without a snapshot, wanted replaces the list.
func editedPaths(stored, before, wanted []string, hasBefore bool) ([]string, error) {
	wanted = internalpath.Clean(wanted)
	if !hasBefore {
		return wanted, nil
	}
	before = internalpath.Clean(before)
	var out []string
	for _, p := range internalpath.Clean(stored) {
		if !slices.Contains(before, p) || slices.Contains(wanted, p) {
			out = append(out, p)
		}
	}
	for _, p := range wanted {
		if !slices.Contains(before, p) {
			out = append(out, p)
		}
	}
	return internalpath.Clean(out), internalpath.Validate(internalpath.Clean(out))
}

// routeAddress returns the configured host and path, defaulting the path to "/".
// It returns only the path when the host is derived from the app name
// and "" when the app has no route.
func routeAddress(route *kipperv1.AppRoute) string {
	if route == nil {
		return ""
	}
	if route.Path == "" {
		return route.Host + "/"
	}
	return route.Host + route.Path
}

type redirectRule struct {
	Source    string `json:"source"`
	Target    string `json:"target"`
	Permanent bool   `json:"permanent"`
}

// Get returns route settings, defaults for an app without a route, or HTTP 404
// if the app is missing.
// GET /api/v1/projects/{name}/apps/{app}/settings
func (s *Settings) Get(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app := chi.URLParam(r, "app")

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	settings := appSettings{SecurityHeaders: true, InstanceHeader: true, RateLimit: 0, RequireAPIKey: new(bool)}

	var appCR kipperv1.App
	if err := s.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
		if errors.IsNotFound(err) {
			respondError(w, http.StatusNotFound, fmt.Sprintf("app %q not found", app))
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to get app")
		return
	}

	settings.AppUID = string(appCR.UID)
	address := routeAddress(appCR.Spec.Route)
	settings.RouteAddress = &address
	if appCR.Spec.Route != nil {
		settings.SecurityHeaders = !appCR.Spec.Route.NoSecurityHeaders
		settings.InstanceHeader = !appCR.Spec.Route.NoInstanceHeader
		settings.RateLimit = appCR.Spec.Route.RateLimit
		settings.RequireAPIKey = &appCR.Spec.Route.RequireAPIKey
		settings.CSPAllowlist = appCR.Spec.Route.CSPAllowlist
		settings.BasicAuth = appCR.Spec.Route.BasicAuth
		settings.InternalPaths = &appCR.Spec.Route.InternalPaths
		settings.PublicPaths = &appCR.Spec.Route.PublicPaths
		settings.NoAuthPaths = &appCR.Spec.Route.NoAuthPaths
		for _, r := range appCR.Spec.Route.Redirects {
			settings.Redirects = append(settings.Redirects, redirectRule{
				Source: r.Source, Target: r.Target, Permanent: r.Permanent,
			})
		}
		// The gate reconciles asynchronously, so a route can stay anonymous
		// after the toggle flips on. Flag it until the reconciler confirms the
		// forwardAuth middleware is in place.
		if *settings.RequireAPIKey {
			settings.APIKeyGatePending = !apimeta.IsStatusConditionTrue(appCR.Status.Conditions, kipperv1.ConditionAPIKeyGateReady)
		}
	}
	if settings.CSPAllowlist == nil {
		settings.CSPAllowlist = []string{}
	}
	if settings.Redirects == nil {
		settings.Redirects = []redirectRule{}
	}
	// Return the path lists as arrays for a consistent response shape.
	if settings.InternalPaths == nil || *settings.InternalPaths == nil {
		settings.InternalPaths = &[]string{}
	}
	if settings.PublicPaths == nil || *settings.PublicPaths == nil {
		settings.PublicPaths = &[]string{}
	}
	if settings.NoAuthPaths == nil || *settings.NoAuthPaths == nil {
		settings.NoAuthPaths = &[]string{}
	}

	respondJSON(w, http.StatusOK, settings)
}

// Update saves settings for an existing route and returns the stored access
// policy. It returns HTTP 409 if the route is missing, the supplied app UID
// differs from the current UID, or the supplied route address has changed.
// PUT /api/v1/projects/{name}/apps/{app}/settings
func (s *Settings) Update(w http.ResponseWriter, r *http.Request) {
	project := chi.URLParam(r, "name")
	app := chi.URLParam(r, "app")

	var req appSettings
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.InternalPaths != nil {
		if err := internalpath.Validate(*req.InternalPaths); err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("internal path: %s", err))
			return
		}
	}
	if req.PublicPaths != nil {
		if err := internalpath.Validate(*req.PublicPaths); err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("public path: %s", err))
			return
		}
	}
	if req.NoAuthPaths != nil {
		if err := internalpath.Validate(*req.NoAuthPaths); err != nil {
			respondError(w, http.StatusBadRequest, fmt.Sprintf("path without authentication: %s", err))
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var appCR kipperv1.App
	if err := s.CRClient.Get(ctx, crclient.ObjectKey{Namespace: project, Name: app}, &appCR); err != nil {
		if errors.IsNotFound(err) {
			respondError(w, http.StatusNotFound, fmt.Sprintf("app %q not found", app))
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to get app")
		return
	}

	if req.AppUID != "" && req.AppUID != string(appCR.UID) {
		respondError(w, http.StatusConflict, "The app was deleted and created again after you loaded these settings. Nothing was saved. Reload the page to see the new app.")
		return
	}
	// Creating a route here would publish the app without the authentication
	// that a removed route had.
	if appCR.Spec.Route == nil {
		respondError(w, http.StatusConflict, fmt.Sprintf("App %q has no route. Add a route before saving these settings.", app))
		return
	}

	address := routeAddress(appCR.Spec.Route)
	if req.RouteAddress != nil && *req.RouteAddress != address {
		respondError(w, http.StatusConflict, "The route address changed after you loaded these settings. Nothing was saved. Reload the page to see the current route.")
		return
	}

	before := pathLists{}
	if req.PathListsBefore != nil {
		before = *req.PathListsBefore
	}
	appCR.Spec.Route.NoSecurityHeaders = !req.SecurityHeaders
	appCR.Spec.Route.NoInstanceHeader = !req.InstanceHeader
	appCR.Spec.Route.RateLimit = req.RateLimit
	// A stale tab can send the original API key requirement even after
	// someone else has enabled or disabled it.
	if req.RequireAPIKey != nil && (before.RequireAPIKey == nil || *before.RequireAPIKey != *req.RequireAPIKey) {
		appCR.Spec.Route.RequireAPIKey = *req.RequireAPIKey
	}
	appCR.Spec.Route.CSPAllowlist = req.CSPAllowlist
	// Validate before cleaning so invalid entries surface as errors. Older
	// clients may omit lists to preserve them. With a snapshot, an empty
	// list removes only the paths the client originally saw.
	for _, list := range []struct {
		stored *[]string
		wanted *[]string
		before []string
	}{
		{&appCR.Spec.Route.InternalPaths, req.InternalPaths, before.InternalPaths},
		{&appCR.Spec.Route.PublicPaths, req.PublicPaths, before.PublicPaths},
		{&appCR.Spec.Route.NoAuthPaths, req.NoAuthPaths, before.NoAuthPaths},
	} {
		if list.wanted == nil {
			continue
		}
		paths, err := editedPaths(*list.stored, list.before, *list.wanted, req.PathListsBefore != nil)
		if err != nil {
			respondError(w, http.StatusBadRequest, err.Error())
			return
		}
		*list.stored = paths
	}

	appCR.Spec.Route.Redirects = nil
	for _, r := range req.Redirects {
		appCR.Spec.Route.Redirects = append(appCR.Spec.Route.Redirects, kipperv1.RedirectRule{
			Source: r.Source, Target: r.Target, Permanent: r.Permanent,
		})
	}

	if err := s.CRClient.Update(ctx, &appCR); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to update settings")
		return
	}

	// Return the stored access settings, which can differ from the request.
	// The basic-auth endpoints own BasicAuth.
	req.RouteAddress = &address
	req.BasicAuth = appCR.Spec.Route.BasicAuth
	req.RequireAPIKey = &appCR.Spec.Route.RequireAPIKey
	req.InternalPaths = &appCR.Spec.Route.InternalPaths
	req.PublicPaths = &appCR.Spec.Route.PublicPaths
	req.NoAuthPaths = &appCR.Spec.Route.NoAuthPaths
	req.PathListsBefore = nil
	respondJSON(w, http.StatusOK, req)
}

// ingressReferencesApp checks if an Ingress matches an app by label or backend service name.
func ingressReferencesApp(ing networkingv1.Ingress, app string) bool {
	if ing.Labels["app"] == app {
		return true
	}
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			if path.Backend.Service != nil && path.Backend.Service.Name == app {
				return true
			}
		}
	}
	return false
}
