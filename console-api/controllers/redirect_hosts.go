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
)

// redirectFromType labels the redirect middlewares of redirectFrom hosts.
const redirectFromType = "redirect-from"

// RedirectHostsIngressName returns the name of the Ingress that serves a
// route's redirectFrom hosts. No app's own Ingress can have this name, because
// the Service of an app cannot have a dot in its name.
func RedirectHostsIngressName(app string) string { return app + ".redirect-hosts" }

// redirectToMiddlewareName names a redirect middleware by its target. The
// middleware never changes, so an Ingress that still refers to it after a host
// change does not start to redirect a host to itself, which would serve the app.
func redirectToMiddlewareName(app, host string) string {
	sum := sha256.Sum256([]byte(host))
	return app + "-redirect-to-" + hex.EncodeToString(sum[:])[:12]
}

// stripPrefixMiddlewareName names a strip-prefix middleware by its prefix, so
// that an Ingress changes its paths and the prefix in one write. A shared one
// would let refused paths through while the two differ.
func stripPrefixMiddlewareName(app, path string) string {
	sum := sha256.Sum256([]byte(path))
	return app + "-strip-prefix-" + hex.EncodeToString(sum[:])[:12]
}

// stripPrefixMiddlewareFor returns the name of the app's strip-prefix middleware
// for path. Releases up to v0.48.0 had one per app, which stays in use while its
// prefix fits. Traefik can load an Ingress before a middleware that is new to
// it, and an app at the root would get the requests until then.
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
				"labels": map[string]interface{}{
					"app":                        app.Name,
					kipperLabel:                  kipperValue,
					"kipper.run/middleware-type": redirectFromType,
				},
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

// routeMiddlewaresInUse returns the references to middlewares in the app's live
// Ingresses.
func (r *AppReconciler) routeMiddlewaresInUse(ctx context.Context, app *kipperv1.App) ([]string, error) {
	var used []string
	for _, name := range []string{app.Name, RedirectHostsIngressName(app.Name), PublicPathsIngressName(app.Name)} {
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

// reconcileRedirectHostsIngress serves the redirectFrom hosts in tls from an
// Ingress of their own, whose last middleware redirects every request to host.
// Without hosts, the Ingress is deleted.
//
// The app's Ingress has no rule for these hosts, so no spelling of one can get
// past the redirect to the app. It does request their certificates.
func (r *AppReconciler) reconcileRedirectHostsIngress(ctx context.Context, app *kipperv1.App, host string,
	tls []networkingv1.IngressTLS, backend networkingv1.IngressBackend, rateLimitRef string) error {

	name := RedirectHostsIngressName(app.Name)
	// The API server refuses the app's Ingress for an invalid host. With a port,
	// the redirect could lead back to the redirect host and serve the app there.
	if len(tls) == 0 || len(validation.IsDNS1123Subdomain(host)) > 0 {
		return r.deleteOwnedIngressNamed(ctx, app, name)
	}
	redirect := redirectToMiddleware(app, host)
	if err := r.applyOwnedMiddleware(ctx, app, redirect); err != nil {
		return fmt.Errorf("reconciling the redirect to %q: %w", host, err)
	}

	// The app's own Ingress already publishes this backend, so the redirects add
	// no route name that has to be checked first.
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
	var chain []string
	if !app.Spec.Route.NoSecurityHeaders {
		chain = append(chain, middlewareRef(app, app.Name+"-security"))
	}
	chain = append(chain, rateLimitRef, middlewareRef(app, redirect.GetName()))
	// Without a priority annotation, a certificate challenge for one of these
	// hosts wins with its longer rule.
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
