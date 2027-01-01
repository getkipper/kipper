package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/internalpath"
	"github.com/getkipper/kipper/controller/pkg/labels"
)

const (
	// noAuthPriority outranks the app's refusals and its public exceptions.
	noAuthPriority = "300000"

	// noAuthSettingsAnnotation ties the Ingress to the settings used to build it.
	noAuthSettingsAnnotation = "kipper.run/no-auth-settings"

	reasonPathStillWithoutAuth = "PathStillWithoutAuth"
	reasonNoAuthPathNotOpen    = "NoAuthPathNotOpen"
)

// NoAuthPathsIngressName returns the name used for the app's noAuthPaths Ingress.
func NoAuthPathsIngressName(app string) string { return app + "-no-auth-paths" }

func noAuthHeadersName(app string) string { return app + "-no-auth-headers" }

func usableNoAuthPaths(route *kipperv1.AppRoute) []string {
	if route == nil {
		return nil
	}
	return internalpath.UsableNoAuth(route.Path, route.NoAuthPaths)
}

// NoAuthPathStates lists configured paths in order, then closing paths in
// lexical order. A nil Ingress or one controlled by another app counts as
// absent. Paths still served on a different host include that host.
func NoAuthPathStates(app *kipperv1.App, live *networkingv1.Ingress, host string) []internalpath.NoAuthPath {
	var open []string
	if live != nil && metav1.IsControlledBy(live, app) {
		for _, rule := range live.Spec.Rules {
			if rule.HTTP == nil {
				continue
			}
			for _, p := range rule.HTTP.Paths {
				if rule.Host != host {
					p.Path = rule.Host + p.Path
				}
				open = append(open, p.Path)
			}
		}
	}
	route := app.Spec.Route
	if route == nil {
		route = &kipperv1.AppRoute{}
	}
	return internalpath.NoAuthStates(route.Path, route.NoAuthPaths, open)
}

// PathMayStillSkipAuth reports whether the last pass failed to close a path
// that skips authentication.
func PathMayStillSkipAuth(app *kipperv1.App) bool {
	ready := apimeta.FindStatusCondition(app.Status.Conditions, kipperv1.ConditionRouteReady)
	return ready != nil && ready.Reason == reasonPathStillWithoutAuth
}

// noAuthSettings fingerprints the destination, authentication requirements,
// and path list so a change to any of them invalidates the Ingress.
func noAuthSettings(app *kipperv1.App, host string) string {
	route := app.Spec.Route
	// All inputs are JSON-compatible scalars or slices of strings.
	data, _ := json.Marshal([]any{host, route.Path, app.Spec.Port, route.BasicAuth, route.RequireAPIKey, route.NoAuthPaths})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// withdrawStaleNoAuthPaths removes the app's Ingress if its settings changed,
// its main route disappeared, or another app took over a path. Run this early
// so unrelated reconciliation failures cannot keep a revoked path open.
func (r *AppReconciler) withdrawStaleNoAuthPaths(ctx context.Context, app *kipperv1.App) error {
	name := NoAuthPathsIngressName(app.Name)
	live, err := r.liveIngress(ctx, app, name)
	if err != nil || live == nil || !ownedByWorkload(live, appOwner(app)) {
		return err
	}
	current, err := r.noAuthPathsCurrent(ctx, app, live)
	if err != nil || current {
		return err
	}
	return r.withdrawIngress(ctx, app, name)
}

func (r *AppReconciler) noAuthPathsCurrent(ctx context.Context, app *kipperv1.App, live *networkingv1.Ingress) (bool, error) {
	if !app.DeletionTimestamp.IsZero() || len(usableNoAuthPaths(app.Spec.Route)) == 0 {
		return false, nil
	}
	// Compare against the host it serves first, so a failed Namespace read
	// cannot keep a revoked path open.
	if len(live.Spec.Rules) != 1 {
		return false, nil
	}
	host := live.Spec.Rules[0].Host
	if live.Annotations[noAuthSettingsAnnotation] != noAuthSettings(app, host) {
		return false, nil
	}
	env, err := resolveNamespaceEnvironment(ctx, r.hostReader(), app.Namespace)
	if err != nil {
		return false, err
	}
	if appRouteHost(app, r.Domain, env) != host {
		return false, nil
	}
	main, err := r.liveIngress(ctx, app, app.Name)
	if err != nil {
		return false, err
	}
	if main == nil || !ownedByWorkload(main, appOwner(app)) || len(main.Spec.Rules) == 0 || main.Spec.Rules[0].Host != host {
		return false, nil
	}
	own, _, err := r.ownNoAuthPaths(ctx, app, host, env)
	if err != nil {
		return false, err
	}
	return servesOnly(live, reopenedPathRules(app.Spec.Route.Path, own)), nil
}

// servesOnly checks path strings alone. Missing rules are safe during withdrawal.
func servesOnly(live *networkingv1.Ingress, rules []ingressPathRule) bool {
	for _, rule := range live.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			if !slices.ContainsFunc(rules, func(want ingressPathRule) bool { return want.path == p.Path }) {
				return false
			}
		}
	}
	return true
}

// ownNoAuthPaths returns the paths this app can open on host and explains
// any conflicts with the route base or a more specific route.
func (r *AppReconciler) ownNoAuthPaths(ctx context.Context, app *kipperv1.App, host, env string) ([]string, []string, error) {
	route := app.Spec.Route
	if len(internalpath.Clean(route.NoAuthPaths)) == 0 {
		return nil, nil, nil
	}
	usable := usableNoAuthPaths(route)
	if len(usable) == 0 {
		return nil, []string{fmt.Sprintf("No path can skip authentication under %q. "+
			"Use a valid route base of at most 256 characters with only letters, digits, and . _ ~ - between slashes", route.Path)}, nil
	}

	var apps kipperv1.AppList
	if err := r.List(ctx, &apps, client.InNamespace(app.Namespace)); err != nil {
		return nil, nil, err
	}
	base := routeBase(route.Path)
	var keep, problems []string
	for _, p := range usable {
		if owner := longerRouteOwner(apps.Items, app, host, r.Domain, env, base+p); owner != "" {
			problems = append(problems, fmt.Sprintf("%s belongs to the app %q on this host, so it cannot skip authentication here", base+p, owner))
			continue
		}
		keep = append(keep, p)
	}
	return keep, problems, nil
}

// longerRouteOwner returns the first other app on this host whose longer
// route base covers path, or "" if none qualifies.
func longerRouteOwner(apps []kipperv1.App, app *kipperv1.App, host, domain, env, path string) string {
	own := routeBase(app.Spec.Route.Path)
	for i := range apps {
		other := &apps[i]
		if other.Name == app.Name || other.Spec.Route == nil ||
			canonicalRouteHost(appRouteHost(other, domain, env)) != canonicalRouteHost(host) {
			continue
		}
		if base := routeBase(other.Spec.Route.Path); len(base) > len(own) && internalpath.Covers(base, path) {
			return other.Name
		}
	}
	return ""
}

// noAuthIngress keeps the route's middleware except for basic auth and API key
// validation. When API keys are enabled, header filters still strip the key
// and any identity headers a caller could forge.
func (r *AppReconciler) noAuthIngress(app *kipperv1.App, host string, tls networkingv1.IngressTLS,
	backend networkingv1.IngressBackend, paths, appMiddlewares []string) *networkingv1.Ingress {

	gates := []string{middlewareRef(app, app.Name+"-basic-auth"), middlewareRef(app, app.Name+"-apikey")}
	chain := []string{middlewareRef(app, noAuthHeadersName(app.Name))}
	for _, ref := range appMiddlewares {
		if !slices.Contains(gates, ref) {
			chain = append(chain, ref)
		}
	}
	ing := r.guardIngress(app, NoAuthPathsIngressName(app.Name), host, []networkingv1.IngressTLS{tls}, backend,
		reopenedPathRules(app.Spec.Route.Path, paths), chain, noAuthPriority)
	// Rebuild from the restored app settings so a backup of the Ingress
	// cannot independently reopen a revoked path.
	ing.Labels[labels.ExcludeFromBackup] = "true"
	ing.Annotations[noAuthSettingsAnnotation] = noAuthSettings(app, host)
	return ing
}

// withdrawChangedNoAuthPaths removes the app's Ingress when want is nil or
// the rules or required metadata have changed. During replacement, requests
// fall back to the route's normal access rules.
func (r *AppReconciler) withdrawChangedNoAuthPaths(ctx context.Context, app *kipperv1.App, want *networkingv1.Ingress) error {
	name := NoAuthPathsIngressName(app.Name)
	live, err := r.liveIngress(ctx, app, name)
	if err != nil {
		return err
	}
	if live != nil && want != nil && sameNoAuthIngress(live, want) {
		return nil
	}
	return r.withdrawIngress(ctx, app, name)
}

func sameNoAuthIngress(live, want *networkingv1.Ingress) bool {
	for key, value := range want.Annotations {
		if live.Annotations[key] != value {
			return false
		}
	}
	return live.Labels[labels.ExcludeFromBackup] == want.Labels[labels.ExcludeFromBackup] &&
		equality.Semantic.DeepEqual(live.Spec, want.Spec)
}

// publishNoAuthPaths installs the header filters before creating the Ingress.
// The caller must withdraw any outdated Ingress first. A nil want removes
// the filters once the route is in place.
func (r *AppReconciler) publishNoAuthPaths(ctx context.Context, app *kipperv1.App, want *networkingv1.Ingress) error {
	if want == nil {
		return r.deleteOwnedMiddleware(ctx, app, noAuthHeadersName(app.Name))
	}
	if err := r.applyOwnedMiddleware(ctx, app, noAuthHeaders(app)); err != nil {
		return err
	}
	live, err := r.liveIngress(ctx, app, want.Name)
	if err != nil {
		return err
	}
	if live != nil {
		if !ownedByWorkload(live, appOwner(app)) {
			return fmt.Errorf("the Ingress %q in %s belongs to something else, so this app cannot open a path under that name", want.Name, app.Namespace)
		}
		return nil
	}
	if routeUpdateOnly(ctx) {
		return errRouteCreateDeferred
	}
	// Leave publication to the next reconciliation if the app changed
	// while we were preparing the Ingress.
	var current kipperv1.App
	if err := r.hostReader().Get(ctx, client.ObjectKeyFromObject(app), &current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != app.UID || current.Generation != app.Generation || !current.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := controllerutil.SetControllerReference(app, want, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, want)
}

// noAuthHeaders strips URL overrides so frameworks that honor them cannot
// route an unauthenticated request to a different endpoint.
func noAuthHeaders(app *kipperv1.App) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      noAuthHeadersName(app.Name),
				"namespace": app.Namespace,
				"labels": map[string]interface{}{
					"app":       app.Name,
					kipperLabel: kipperValue,
				},
			},
			"spec": map[string]interface{}{
				"headers": map[string]interface{}{
					"customRequestHeaders": map[string]interface{}{
						"X-Original-URL": "",
						"X-Rewrite-URL":  "",
					},
				},
			},
		},
	}
}

// noAuthCovers checks for stale exceptions that could override a deny rule.
// Another app's main Ingress can share this name, so ignore foreign Ingresses
// unless they carry the priority reserved for unauthenticated paths.
func noAuthCovers(live *networkingv1.Ingress, app *kipperv1.App, host string) bool {
	if live == nil || (!metav1.IsControlledBy(live, app) && live.Annotations[routerPriorityAnnotation] != noAuthPriority) {
		return true
	}
	route := app.Spec.Route
	return guardMatches(live, app, host, reopenedPathRules(route.Path, usableNoAuthPaths(route)), noAuthPriority, false, true)
}

// addRouteProblem reports message on RouteReady without replacing a problem
// that this pass has already found.
func addRouteProblem(app *kipperv1.App, reason, message string) {
	if c := apimeta.FindStatusCondition(app.Status.Conditions, kipperv1.ConditionRouteReady); c != nil {
		reported := *c
		reported.Message += ". " + message
		apimeta.SetStatusCondition(&app.Status.Conditions, reported)
		return
	}
	apimeta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type: kipperv1.ConditionRouteReady, Status: metav1.ConditionFalse, Reason: reason, Message: message,
	})
}

// enqueueNoAuthPeers rechecks other apps with noAuthPaths in this namespace.
// A more specific route can take over a path or give it back.
func (r *AppReconciler) enqueueNoAuthPeers(ctx context.Context, obj client.Object) []reconcile.Request {
	var apps kipperv1.AppList
	if err := r.List(ctx, &apps, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "Failed to list apps with authentication exceptions", "namespace", obj.GetNamespace())
		return nil
	}
	var requests []reconcile.Request
	for i := range apps.Items {
		app := &apps.Items[i]
		if app.Name != obj.GetName() && app.Spec.Route != nil && len(app.Spec.Route.NoAuthPaths) > 0 {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(app)})
		}
	}
	return requests
}
