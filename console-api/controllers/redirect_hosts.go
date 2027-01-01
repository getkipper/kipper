package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/hostnames"
)

// redirectFromType marks redirect and security middleware for cleanup when
// redirect hosts change.
const redirectFromType = "redirect-from"

// RedirectHostsIngressName returns the Ingress name for redirectFrom hosts
// outside the cluster domain. The dot keeps it distinct from app Ingress
// names, which must also be valid Service names.
func RedirectHostsIngressName(app string) string { return app + ".redirect-hosts" }

// RedirectClusterHostsIngressName returns the Ingress name for redirectFrom
// hosts in the cluster domain. When enabled, HSTS also covers their
// subdomains.
func RedirectClusterHostsIngressName(app string) string { return app + ".redirect-cluster-hosts" }

// redirectToMiddlewareName includes a hash of the target so existing Ingresses
// keep their original destination during a host swap. Redirecting a host to
// itself would let requests reach the app.
func redirectToMiddlewareName(app, host string) string {
	sum := sha256.Sum256([]byte(host))
	return app + "-redirect-to-" + hex.EncodeToString(sum[:])[:12]
}

// stripPrefixMiddlewareName includes a hash of the prefix so one Ingress
// update switches both the path rules and the prefix. Changing them separately
// could expose blocked paths.
func stripPrefixMiddlewareName(app, path string) string {
	sum := sha256.Sum256([]byte(path))
	return app + "-strip-prefix-" + hex.EncodeToString(sum[:])[:12]
}

// stripPrefixMiddlewareFor reuses the app's shared middleware from v0.48.0 and
// earlier while its prefix still matches. Otherwise, it returns a name
// specific to the path. Reusing the middleware avoids sending traffic to an
// app at the root if Traefik loads the Ingress before the new middleware.
func (r *AppReconciler) stripPrefixMiddlewareFor(ctx context.Context, app *kipperv1.App, path string) (string, error) {
	var shared unstructured.Unstructured
	shared.SetGroupVersionKind(middlewareGVK)
	err := r.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: app.Name + "-strip-prefix"}, &shared)
	if client.IgnoreNotFound(err) != nil && !apimeta.IsNoMatchError(err) {
		return "", err
	}
	prefixes, _, _ := unstructured.NestedStringSlice(shared.Object, "spec", "stripPrefix", "prefixes")
	if err == nil && ownedByWorkload(&shared, appOwner(app)) && slices.Equal(prefixes, []string{path}) {
		return shared.GetName(), nil
	}
	return stripPrefixMiddlewareName(app.Name, path), nil
}

func middlewareRef(app *kipperv1.App, name string) string {
	return app.Namespace + "-" + name + "@kubernetescrd"
}

// redirectToMiddleware builds a permanent HTTPS redirect to host that
// preserves the path and query. Use it only on redirect Ingresses because it
// matches every source host.
func redirectToMiddleware(app *kipperv1.App, host string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      redirectToMiddlewareName(app.Name, host),
				"namespace": app.Namespace,
			},
			"spec": map[string]interface{}{
				"redirectRegex": map[string]interface{}{
					"regex":       "^https?://[^/]+/?(.*)",
					"replacement": "https://" + host + "/${1}",
					"permanent":   true,
				},
			},
		},
	}
}

// routeMiddlewaresInUse collects middleware references from the app's
// publishing and redirect Ingresses.
func (r *AppReconciler) routeMiddlewaresInUse(ctx context.Context, app *kipperv1.App) ([]string, error) {
	var used []string
	for _, name := range []string{app.Name, RedirectHostsIngressName(app.Name), RedirectClusterHostsIngressName(app.Name), PublicPathsIngressName(app.Name), NoAuthPathsIngressName(app.Name)} {
		live, err := r.liveIngress(ctx, app, name)
		if err != nil {
			return nil, err
		}
		if live != nil {
			used = append(used, strings.Split(live.Annotations[routerMiddlewaresAnnotation], ",")...)
		}
	}
	return used, nil
}

// deleteUnusedRouteMiddlewares removes unused redirect and strip-prefix
// middleware. It keeps references from before this pass because Traefik may
// still be using the old Ingress rules. It also keeps the current path's
// middleware because each pass would recreate it.
func (r *AppReconciler) deleteUnusedRouteMiddlewares(ctx context.Context, app *kipperv1.App, usedBefore []string) error {
	used, err := r.routeMiddlewaresInUse(ctx, app)
	if err != nil {
		return err
	}
	used = append(used, usedBefore...)
	if route := app.Spec.Route; route != nil {
		name, err := r.stripPrefixMiddlewareFor(ctx, app, route.Path)
		if err != nil {
			return err
		}
		used = append(used, middlewareRef(app, name))
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(middlewareGVK.GroupVersion().WithKind("MiddlewareList"))
	err = r.List(ctx, &list, client.InNamespace(app.Namespace), client.MatchingLabels{"app": app.Name})
	if apimeta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, mw := range list.Items {
		replaceable := mw.GetLabels()["kipper.run/middleware-type"] == redirectFromType ||
			strings.HasPrefix(mw.GetName(), app.Name+"-strip-prefix")
		if !replaceable || slices.Contains(used, middlewareRef(app, mw.GetName())) {
			continue
		}
		if err := r.deleteOwnedMiddleware(ctx, app, mw.GetName()); err != nil {
			return err
		}
	}
	return nil
}

// reconcileRedirectHostsIngresses groups redirectFrom hosts by HSTS policy and
// removes each group's Ingress when it has no hosts. The last middleware in
// each group redirects all requests to the canonical host.
//
// The main Ingress requests certificates for redirect hosts but routes only
// the canonical host. This keeps alternate spellings of a redirect host from
// bypassing the redirect and reaching the app.
func (r *AppReconciler) reconcileRedirectHostsIngresses(ctx context.Context, app *kipperv1.App, host string,
	tls []networkingv1.IngressTLS, backend networkingv1.IngressBackend, rateLimitRef string) error {

	// Update the new canonical host's group first to avoid a redirect loop
	// when two hosts swap roles.
	ownKind := hostnames.UnderDomain(host, r.Domain)
	for _, wholeDomain := range []bool{ownKind, !ownKind} {
		name := RedirectHostsIngressName(app.Name)
		if wholeDomain {
			name = RedirectClusterHostsIngressName(app.Name)
		}
		var entries []networkingv1.IngressTLS
		for _, entry := range tls {
			if hostnames.UnderDomain(entry.Hosts[0], r.Domain) == wholeDomain {
				entries = append(entries, entry)
			}
		}
		if err := r.reconcileRedirectHostsIngress(ctx, app, name, host, entries, backend, wholeDomain, rateLimitRef); err != nil {
			return err
		}
	}
	return nil
}

func (r *AppReconciler) reconcileRedirectHostsIngress(ctx context.Context, app *kipperv1.App, name, host string,
	tls []networkingv1.IngressTLS, backend networkingv1.IngressBackend, wholeDomain bool, rateLimitRef string) error {

	// The API server rejects invalid Ingress hosts. A target with a port
	// could redirect a request to itself and let it reach the app.
	if len(tls) == 0 || len(validation.IsDNS1123Subdomain(host)) > 0 {
		return r.deleteOwnedIngressNamed(ctx, app, name)
	}
	redirect := redirectToMiddleware(app, host)
	middlewares := []*unstructured.Unstructured{redirect}
	chain := []string{rateLimitRef, middlewareRef(app, redirect.GetName())}
	if !app.Spec.Route.NoSecurityHeaders {
		security := r.securityHeaders(app, redirectHostsMiddlewareName(app.Name, wholeDomain), wholeDomain)
		middlewares = append(middlewares, security)
		chain = append([]string{middlewareRef(app, security.GetName())}, chain...)
	}
	for _, mw := range middlewares {
		mw.SetLabels(map[string]string{"app": app.Name, kipperLabel: kipperValue, "kipper.run/middleware-type": redirectFromType})
		if err := r.applyOwnedMiddleware(ctx, app, mw); err != nil {
			return fmt.Errorf("reconciling the redirect to %q: %w", host, err)
		}
	}

	// An existing app Ingress already publishes this backend, so adding
	// redirects requires no new route name check.
	if routeUpdateOnly(ctx) {
		main, err := r.liveIngress(ctx, app, app.Name)
		if err != nil {
			return err
		}
		if main != nil && ownedByWorkload(main, appOwner(app)) {
			ctx = context.WithValue(ctx, routeUpdateOnlyKey{}, false)
		}
	}

	prefix := networkingv1.PathTypePrefix
	var rules []networkingv1.IngressRule
	for _, entry := range tls {
		rules = append(rules, networkingv1.IngressRule{
			Host: entry.Hosts[0],
			IngressRuleValue: networkingv1.IngressRuleValue{
				HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{Path: "/", PathType: &prefix, Backend: backend}},
				},
			},
		})
	}
	// Use Traefik's default priority so the longer certificate challenge rule
	// takes precedence.
	return r.applyOwnedIngress(ctx, app, &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   app.Namespace,
			Labels:      map[string]string{"app": app.Name, kipperLabel: kipperValue},
			Annotations: map[string]string{routerMiddlewaresAnnotation: strings.Join(chain, ",")},
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: strPtr(routeIngressClass),
			TLS:              tls,
			Rules:            rules,
		},
	})
}
