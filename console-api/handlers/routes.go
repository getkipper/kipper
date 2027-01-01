package handlers

import (
	"context"
	"net/http"
	"sort"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/console-api/controllers"
	"github.com/getkipper/kipper/console-api/domain"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
)

// Routes serves the cluster-wide list of configured public routes.
//
// The list is built from App.Spec.Route across all Kipper-managed
// namespaces — the same field the Settings tab on an app reads — so the
// two views can never disagree about which routes are configured.
// Whether a route is actually serving traffic (Ingress reconciled, TLS
// certificate issued) is reported separately via the shared routeHealth
// helper.
type Routes struct {
	Client   kubernetes.Interface
	CRClient crclient.Client
	// Domain is the cluster's CLUSTER_DOMAIN. It is used to derive the
	// host for App routes that leave Spec.Route.Host empty — matching
	// what the App reconciler does so those routes still appear in the
	// listing.
	Domain string
}

type routeEntry struct {
	Path          string                    `json:"path"`
	Service       string                    `json:"service"`
	Port          int32                     `json:"port"`
	App           string                    `json:"app"`
	Health        RouteHealth               `json:"health"`
	RefusedPaths  []string                  `json:"refused_paths"`
	PublicPaths   []string                  `json:"public_paths"`
	NoAuthPaths   []internalpath.NoAuthPath `json:"no_auth_paths"`
	BasicAuth     bool                      `json:"basic_auth,omitempty"`
	RequireAPIKey bool                      `json:"require_api_key,omitempty"`
	Closed        bool                      `json:"closed,omitempty"`
	RefusalReady  bool                      `json:"refusal_ready"`
	NoAuthUnread  bool                      `json:"no_auth_unread,omitempty"`
	Leftover      bool                      `json:"leftover,omitempty"`

	stopped     bool
	unpublished *RouteHealth
}

type routeGroupResponse struct {
	Name        string       `json:"name"`
	Namespace   string       `json:"namespace"`
	Host        string       `json:"host"`
	TLS         bool         `json:"tls"`
	Project     string       `json:"project"`
	Environment string       `json:"environment"`
	Routes      []routeEntry `json:"routes"`
	RouteGuard  bool         `json:"route_guard"`
	Health      RouteHealth  `json:"health"`
}

// List groups the caller's routes by host, with one entry per app and the
// root path first. App.Spec.Route supplies the configuration and routeHealth
// checks live Ingress and TLS status. If withdrawal failed, the response can
// include a read-only entry for an app that no longer has a route.
//
// GET /api/v1/routes
func (rt *Routes) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var appList kipperv1.AppList
	if err := rt.CRClient.List(ctx, &appList); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to list apps")
		return
	}

	// Use one guard setting snapshot for the whole listing.
	guardOn, err := controllers.RouteGuardEnabled(ctx, rt.CRClient)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to read the platform config")
		return
	}

	// Namespace labels are used only to decorate the response with
	// project/environment fields. We don't gate inclusion on the namespace
	// being kipper-labeled because the default namespace (and any user
	// namespace that pre-existed Kipper) won't carry the label even
	// though its App CRs and Ingresses do. The App CR is the source of
	// truth for which routes belong to the platform.
	namespaces, _ := rt.Client.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	nsLabels := make(map[string]map[string]string)
	for _, ns := range namespaces.Items {
		nsLabels[ns.Name] = ns.Labels
	}

	type groupKey struct{ namespace, host string }
	grouped := make(map[groupKey]*routeGroupResponse)
	var order []groupKey

	for i := range appList.Items {
		app := &appList.Items[i]
		route := app.Spec.Route
		// Only show routes in projects the caller belongs to.
		if !canAccessNamespace(r, app.Namespace) {
			continue
		}
		labels := nsLabels[app.Namespace]

		host := ""
		if route != nil {
			host = rt.resolveRouteHost(app, route, labels)
		}
		var noAuth *networkingv1.Ingress
		leftover, readable := host == "", true
		if leftover {
			// Keep lingering unauthenticated paths visible after route removal.
			if noAuth = rt.leftoverNoAuthIngress(ctx, app); noAuth == nil {
				continue
			}
			host = noAuth.Spec.Rules[0].Host
			route = &kipperv1.AppRoute{Closed: true}
		} else {
			noAuth, readable = rt.liveIngress(ctx, app.Namespace, controllers.NoAuthPathsIngressName(app.Name))
		}

		key := groupKey{app.Namespace, host}
		path := route.Path
		if path == "" {
			path = "/"
		}

		group, exists := grouped[key]
		if !exists {
			group = &routeGroupResponse{
				RouteGuard:  guardOn,
				Name:        app.Name,
				Namespace:   app.Namespace,
				Host:        host,
				TLS:         true,
				Project:     labels["kipper.run/project"],
				Environment: labels["kipper.run/environment"],
			}
			grouped[key] = group
			order = append(order, key)
		}

		entry := routeEntry{
			Path:          path,
			Service:       app.Name,
			Port:          app.Spec.Port,
			App:           app.Name,
			RefusedPaths:  controllers.RefusedRoutePaths(route, guardOn),
			PublicPaths:   controllers.ReopenedRoutePaths(route, guardOn),
			BasicAuth:     route.BasicAuth,
			RequireAPIKey: route.RequireAPIKey,
			Closed:        route.Closed,
			Leftover:      leftover,
			NoAuthUnread:  !readable,
			stopped:       app.Spec.Stopped != nil,
		}
		entry.NoAuthPaths = controllers.NoAuthPathStates(app, noAuth, host)
		if !readable {
			for i := range entry.NoAuthPaths {
				entry.NoAuthPaths[i].State = internalpath.NoAuthUnknown
			}
		}
		entry.RefusalReady = readable && rt.refusalInstalled(ctx, app, noAuth, host, guardOn)
		if h, ok := unpublishedHealth(ctx, rt.Client, app); ok {
			entry.unpublished = &h
		}
		group.Routes = append(group.Routes, entry)
	}

	// Keep the primary app first and the remaining paths in lexical order.
	for _, g := range grouped {
		sort.SliceStable(g.Routes, func(i, j int) bool {
			if g.Routes[i].Path == "/" {
				return true
			}
			if g.Routes[j].Path == "/" {
				return false
			}
			return g.Routes[i].Path < g.Routes[j].Path
		})
	}

	groups := make([]routeGroupResponse, 0, len(order))
	for _, key := range order {
		g := grouped[key]
		for i := range g.Routes {
			if g.Routes[i].unpublished != nil {
				g.Routes[i].Health = *g.Routes[i].unpublished
				continue
			}
			g.Routes[i].Health = routeHealth(ctx, rt.Client, key.namespace, g.Routes[i].App, key.host)
			if g.Routes[i].stopped {
				g.Routes[i].Health = stoppedRouteHealth(g.Routes[i].Health)
			}
		}
		g.Health = aggregateRouteHealth(g.Routes)
		groups = append(groups, *g)
	}

	respondJSON(w, http.StatusOK, groups)
}

// liveIngress returns (nil, true) for a missing Ingress and (nil, false)
// when a read failure leaves the presence of stale exceptions unknown.
func (rt *Routes) liveIngress(ctx context.Context, namespace, name string) (*networkingv1.Ingress, bool) {
	if rt.Client == nil {
		return nil, false
	}
	ing, err := rt.Client.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return nil, true
	}
	if err != nil {
		return nil, false
	}
	return ing, true
}

// refusalInstalled checks both guard Ingresses against the requested policy.
// Stale public exceptions and paths without authentication take priority over
// deny rules.
func (rt *Routes) refusalInstalled(ctx context.Context, app *kipperv1.App, noAuth *networkingv1.Ingress, host string, guardOn bool) bool {
	deny, ok := rt.liveIngress(ctx, app.Namespace, controllers.InternalPathsIngressName(app.Name))
	if !ok {
		return false
	}
	allow, ok := rt.liveIngress(ctx, app.Namespace, controllers.PublicPathsIngressName(app.Name))
	if !ok {
		return false
	}
	return controllers.RefusalInstalled(deny, allow, noAuth, app, host, guardOn)
}

// leftoverNoAuthIngress returns the Ingress that still serves the app's paths
// without authentication after a failed attempt to close them, or nil.
func (rt *Routes) leftoverNoAuthIngress(ctx context.Context, app *kipperv1.App) *networkingv1.Ingress {
	if !controllers.PathMayStillSkipAuth(app) {
		return nil
	}
	live, _ := rt.liveIngress(ctx, app.Namespace, controllers.NoAuthPathsIngressName(app.Name))
	if live == nil || !metav1.IsControlledBy(live, app) || len(live.Spec.Rules) == 0 {
		return nil
	}
	return live
}

// resolveRouteHost returns the effective host for an app's route. When
// Spec.Route.Host is set explicitly that wins; otherwise the host is
// derived from CLUSTER_DOMAIN and the namespace's environment label, the
// same way the App reconciler does it — so routes with implicit hosts
// still show up in the listing.
func (rt *Routes) resolveRouteHost(app *kipperv1.App, route *kipperv1.AppRoute, nsLabels map[string]string) string {
	if route.Host != "" {
		return route.Host
	}
	if rt.Domain == "" {
		return ""
	}
	prefix := controllers.AppHostPrefix(app.Name, nsLabels["kipper.run/environment"])
	return domain.SubdomainFor(prefix, rt.Domain)
}

// aggregateRouteHealth summarizes readiness across routes that may serve traffic.
// Confirmed unpublished routes are excluded unless every route is unpublished;
// in that case, the first route supplies the group's health.
func aggregateRouteHealth(entries []routeEntry) RouteHealth {
	published := make([]routeEntry, 0, len(entries))
	for _, e := range entries {
		if !e.Health.Unpublished {
			published = append(published, e)
		}
	}
	if len(published) == 0 {
		if len(entries) == 0 {
			return RouteHealth{}
		}
		return entries[0].Health
	}
	entries = published
	out := RouteHealth{IngressReady: true, TLSReady: true}
	for _, e := range entries {
		if !e.Health.IngressReady {
			out.IngressReady = false
			if out.Message == "" {
				out.Message = e.Health.Message
			}
		}
		if !e.Health.TLSReady {
			out.TLSReady = false
			if out.Message == "" {
				out.Message = e.Health.Message
			}
		}
	}
	if out.IngressReady && out.TLSReady {
		out.Message = entries[0].Health.Message
	}
	return out
}
