package controllers

import (
	"context"
	"slices"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/hostnames"
)

// redirectHostsMiddlewareName gives each HSTS policy a distinct name so
// switching policies leaves existing Ingress references intact.
func redirectHostsMiddlewareName(app string, wholeDomain bool) string {
	if wholeDomain {
		return app + "-security-whole-domain"
	}
	return app + "-security-max-age"
}

// securityHeaders builds the app's security middleware. Restrict
// includeSubDomains and preload to cluster hosts because a customer's
// subdomains may be served elsewhere.
func (r *AppReconciler) securityHeaders(app *kipperv1.App, name string, wholeDomain bool) *unstructured.Unstructured {
	headers := map[string]interface{}{
		"stsSeconds":              int64(31536000),
		"frameDeny":               true,
		"contentTypeNosniff":      true,
		"browserXssFilter":        true,
		"referrerPolicy":          "strict-origin-when-cross-origin",
		"contentSecurityPolicy":   r.buildCSP(app.Spec.Route.CSPAllowlist),
		"customFrameOptionsValue": "SAMEORIGIN",
		"customResponseHeaders": map[string]interface{}{
			"X-Powered-By": "",
			"Server":       "",
		},
	}
	if wholeDomain {
		headers["stsIncludeSubdomains"] = true
		headers["stsPreload"] = true
	}
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": app.Namespace,
				"labels": map[string]interface{}{
					"app":       app.Name,
					kipperLabel: kipperValue,
				},
			},
			"spec": map[string]interface{}{"headers": headers},
		},
	}
}

// canonicalHSTSCoversDomain reports whether the canonical host and all hosts
// still using the app's security middleware on the main and public path
// Ingresses qualify for domain-wide HSTS. A single response can enforce HTTPS
// on a customer's subdomains for a year.
func (r *AppReconciler) canonicalHSTSCoversDomain(ctx context.Context, app *kipperv1.App) (bool, error) {
	env, err := resolveNamespaceEnvironment(ctx, r.hostReader(), app.Namespace)
	if err != nil {
		return false, err
	}
	if !hostnames.UnderDomain(appRouteHost(app, r.Domain, env), r.Domain) {
		return false, nil
	}
	for _, name := range []string{app.Name, PublicPathsIngressName(app.Name)} {
		live, err := r.liveIngress(ctx, app, name)
		if err != nil {
			return false, err
		}
		if !sendsAppSecurity(app, live) {
			continue
		}
		for _, rule := range live.Spec.Rules {
			if !hostnames.UnderDomain(rule.Host, r.Domain) {
				return false, nil
			}
		}
	}
	return true, nil
}

// sendsAppSecurity reports whether a non-nil Ingress references the app's
// canonical security middleware.
func sendsAppSecurity(app *kipperv1.App, ing *networkingv1.Ingress) bool {
	return ing != nil && slices.Contains(strings.Split(ing.Annotations[routerMiddlewaresAnnotation], ","),
		middlewareRef(app, app.Name+"-security"))
}
