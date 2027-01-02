// Package serving renders a cluster's serving identity — the three Ingresses
// (console, console-api, Dex), the console-api OIDC env family, and the Dex
// config — from one desired Spec, so the installer and the reconciler produce
// identical resources instead of two hand-maintained templates. Render is a
// pure function of the Spec and the live state it cannot recompute (Carry), and
// every phase of a host transition is a fixed point: re-applying the same phase
// changes nothing.
package serving

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/getkipper/kipper/controller/pkg/dexcfg"
	"github.com/getkipper/kipper/controller/pkg/hostnames"
)

const (
	consolePrefix    = "console"
	consoleAPIPrefix = "console-api"
	dexPrefix        = "dex"

	kipperSystemNS = "kipper-system"
	dexNS          = "dex"

	clusterIssuerAnnotation = "cert-manager.io/cluster-issuer"
	clusterIssuer           = "letsencrypt-prod"
	ingressClass            = "traefik"

	// dexOIDCClientSecret is the Secret console-api reads the Dex client secret
	// from, replacing the value baked into env at install time.
	dexOIDCClientSecretName = "dex-oidc-client" //nolint:gosec // G101: the Secret's name, not its value
	dexOIDCClientSecretKey  = "secret"
)

// Overrides pins a per-service host (a custom domain). Empty means derive from
// the cluster domain by convention.
type Overrides struct {
	Console    string
	ConsoleAPI string
	Dex        string
}

// HostSet is a resolved trio of serving hosts. The OIDC issuer and console
// callback are derived from it so they can never disagree with the Dex host.
type HostSet struct {
	Console    string
	ConsoleAPI string
	Dex        string
}

// Issuer is the OIDC issuer URL for this host set (every JWT's iss claim).
func (h HostSet) Issuer() string { return "https://" + h.Dex + "/dex" }

// ConsoleCallback is the OAuth redirect URI back to the console.
func (h HostSet) ConsoleCallback() string { return "https://" + h.Console + "/callback" }

// LogoURL is the console-hosted Dex login logo.
func (h HostSet) LogoURL() string { return "https://" + h.Console + "/logo-stacked-light.svg" }

// Phase is the stage of a host transition, mirroring the ClusterIdentity CR
// status. The empty phase is steady state (no transition in flight).
type Phase string

const (
	PhaseSteady           Phase = ""
	PhaseDualServe        Phase = "DualServe"
	PhaseAwaitingApproval Phase = "AwaitingApproval"
	PhaseCuttingOver      Phase = "CuttingOver"
	PhaseVerifying        Phase = "Verifying"
	PhaseContracting      Phase = "Contracting"
)

// Transition carries the from/to host sets of an in-flight host change.
type Transition struct {
	Phase Phase
	From  HostSet
	To    HostSet
	// FromDomain and ToDomain are the base domains of the two identities, for
	// hosts derived from the domain rather than carried in the host sets.
	FromDomain string
	ToDomain   string
}

// Spec is the desired serving identity plus any in-flight transition.
type Spec struct {
	Domain    string    // the cluster's base domain (bare kipper.run label or custom domain)
	Overrides Overrides // per-service host pins
	// KipperRunDomain is the original *.kipper.run domain, retained so the
	// gateway heartbeat can address the subdomain even after a custom-domain
	// move overwrites Domain. Equal to Domain for a fresh kipper.run cluster.
	KipperRunDomain string
	ClusterHost     string // CLUSTER_HOST: the public IP the gateway routes to
	// GatewayDisabled is the CR's explicit opt-out (gateway.register: false). It
	// is the one case where the render clears the gateway env instead of leaving
	// an unknown value alone: refusing to register is a decision, and it has to
	// reach the running cluster.
	GatewayDisabled  bool
	RequireTwoFactor bool
	Transition       *Transition // nil in steady state
}

// Carry is live state Render cannot recompute and must preserve verbatim.
type Carry struct {
	// ExistingDexConfig is the current dex-config.yaml; Render merges its edits
	// onto it so SSO connectors, the client secret, and the admin bcrypt hash
	// survive. Empty means there is nothing to merge (base generation is the
	// installer's job until it adopts this package).
	ExistingDexConfig string
}

// Objects is the rendered serving surface.
type Objects struct {
	Ingresses     []networkingv1.Ingress // console, console-api, dex
	ConsoleAPIEnv []corev1.EnvVar        // the host-derived env family console-api owns
	DexConfigYAML string                 // merged dex-config (empty when Carry has none)
	// AdminEmail is the admin login email Dex presents in this phase (the old
	// email until the issuer flips, the new one after). The reconciler MUST
	// ensure it is authorized in the kipper-users role store, atomically with
	// applying DexConfigYAML and before Dex rolls — otherwise a base-domain move
	// locks the operator out: authenticated as the new email, but not yet
	// authorized. Re-seeding kipper-users only at contraction is too late.
	AdminEmail string
}

// ResolveHosts derives the serving host set for a domain and its overrides,
// applying the override-wins convention through the shared hostnames package.
// The reconciler uses it to project the CR's domain+overrides into a HostSet
// (for transition endpoints and the approval hash) through the same code the
// render uses, so resolution can never drift from what is served.
func ResolveHosts(domain string, o Overrides) HostSet {
	return Spec{Domain: domain, Overrides: o}.hosts()
}

func (s Spec) hosts() HostSet {
	return HostSet{
		Console:    hostnames.HostFor(consolePrefix, s.Overrides.Console, s.Domain),
		ConsoleAPI: hostnames.HostFor(consoleAPIPrefix, s.Overrides.ConsoleAPI, s.Domain),
		Dex:        hostnames.HostFor(dexPrefix, s.Overrides.Dex, s.Domain),
	}
}

// resolved is the phase-projected view Render builds every object from.
type resolved struct {
	consoleHosts    []string // ingress rule + tls hosts
	consoleAPIHosts []string
	dexHosts        []string
	active          HostSet  // drives the env family and DEX_ISSUER/DEX_REDIRECT_URI
	redirects       []string // Dex kipper-console client redirectURIs
}

// resolve projects the phase table: additive dual-serve, an issuer flip that
// only moves the active set, and a contraction to the new hosts.
func (s Spec) resolve() resolved {
	newHosts := s.hosts()
	if s.Transition == nil {
		return resolved{
			consoleHosts:    []string{newHosts.Console},
			consoleAPIHosts: []string{newHosts.ConsoleAPI},
			dexHosts:        []string{newHosts.Dex},
			active:          newHosts,
			redirects:       []string{newHosts.ConsoleCallback()},
		}
	}

	from, to := s.Transition.From, s.Transition.To
	r := resolved{
		consoleHosts:    union(from.Console, to.Console),
		consoleAPIHosts: union(from.ConsoleAPI, to.ConsoleAPI),
		dexHosts:        union(from.Dex, to.Dex),
		redirects:       union(from.ConsoleCallback(), to.ConsoleCallback()),
	}
	switch s.Transition.Phase {
	case PhaseCuttingOver, PhaseVerifying:
		// Old hosts still serve, but the identity is now the new one.
		r.active = to
	case PhaseContracting:
		// Old hosts and callback are pruned; only the new identity remains.
		r.consoleHosts = []string{to.Console}
		r.consoleAPIHosts = []string{to.ConsoleAPI}
		r.dexHosts = []string{to.Dex}
		r.redirects = []string{to.ConsoleCallback()}
		r.active = to
	default: // DualServe, AwaitingApproval: additive, identity unchanged.
		r.active = from
	}
	return r
}

// Render builds the console, console API, and Dex Ingresses in that order,
// along with the console API environment and admin email. Apply
// PlatformMiddlewares in each Ingress namespace.
//
// Fresh installs use admin@<domain> for both Dex and kipper-users. If c
// provides an existing Dex configuration, Render merges it and uses the
// resulting admin email. A merge error returns an empty Objects value and the
// error.
func Render(s Spec, c Carry) (Objects, error) {
	r := s.resolve()
	objs := Objects{
		Ingresses: []networkingv1.Ingress{
			s.withSecurityHeaders(consoleIngress(r.consoleHosts)),
			s.withSecurityHeaders(consoleAPIIngress(r.consoleAPIHosts)),
			s.withSecurityHeaders(dexIngress(r.dexHosts)),
		},
		ConsoleAPIEnv: s.consoleAPIEnv(r.active),
		AdminEmail:    "admin@" + s.Domain,
	}
	if s.RequireTwoFactor {
		// Apply rate limits before exposing new Dex hosts.
		objs.Ingresses = append([]networkingv1.Ingress{s.withSecurityHeaders(signInCodesIngress(r.dexHosts))}, objs.Ingresses...)
	}
	if c.ExistingDexConfig != "" {
		dex, adminEmail, err := s.mergeDexConfig(c.ExistingDexConfig, r)
		if err != nil {
			return Objects{}, err
		}
		objs.DexConfigYAML = dex
		objs.AdminEmail = adminEmail
	}
	return objs, nil
}

// consoleAPIEnv is the host-derived env family console-api owns. The reconciler
// patches exactly these onto the Deployment, leaving unrelated env (SIDECAR_IMAGE
// etc.) untouched. DEX_CLIENT_SECRET is a Secret reference, not a baked value.
func (s Spec) consoleAPIEnv(active HostSet) []corev1.EnvVar {
	env := []corev1.EnvVar{
		{Name: "DEX_ISSUER", Value: active.Issuer()},
		{Name: "DEX_CLIENT_SECRET", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: dexOIDCClientSecretName},
			Key:                  dexOIDCClientSecretKey,
		}}},
		{Name: "DEX_REDIRECT_URI", Value: active.ConsoleCallback()},
		{Name: "DEX_DOMAIN", Value: active.Dex},
		{Name: "CONSOLE_DOMAIN", Value: active.Console},
		{Name: "CONSOLE_API_DOMAIN", Value: active.ConsoleAPI},
		{Name: "CLUSTER_DOMAIN", Value: s.Domain},
		{Name: "UI_DOMAIN", Value: hostnames.UIDomainFor(s.Domain)},
	}
	// The gateway pair is emitted only when the spec carries it. These two are
	// the whole switch for the kipper.run heartbeat — and with it hop pinning and
	// the registration proof — and the reconciler patches this list onto a live
	// Deployment. Emitting an empty value for one the CR cannot supply would
	// silently disable a working cluster's heartbeat, which is exactly what a
	// host transition used to do. A renderer that does not know a value leaves
	// the live one alone; a cluster that has opted out is told so explicitly.
	if s.GatewayDisabled {
		return append(env,
			corev1.EnvVar{Name: "KIPPER_RUN_DOMAIN", Value: ""},
			corev1.EnvVar{Name: "CLUSTER_HOST", Value: ""})
	}
	if s.KipperRunDomain != "" {
		env = append(env, corev1.EnvVar{Name: "KIPPER_RUN_DOMAIN", Value: s.KipperRunDomain})
	}
	if s.ClusterHost != "" {
		env = append(env, corev1.EnvVar{Name: "CLUSTER_HOST", Value: s.ClusterHost})
	}
	return env
}

// mergeDexConfig edits the live Dex config for the phase and returns the
// serialised result plus the admin login email it now carries (what the
// reconciler must authorize in kipper-users).
func (s Spec) mergeDexConfig(existing string, r resolved) (yaml string, adminEmail string, err error) {
	cfg, err := dexcfg.Load(existing)
	if err != nil {
		return "", "", err
	}
	cfg.SetIssuer(r.active.Issuer())
	if err := cfg.SetConsoleRedirectURIs(r.redirects...); err != nil {
		return "", "", err
	}
	cfg.RehostConnectors(r.active.Issuer())
	cfg.SetFrontend(r.active.LogoURL())
	if s.RequireTwoFactor {
		cfg.RequireTwoFactor(s.Domain)
	} else {
		cfg.DropTwoFactor()
	}
	// The admin login email tracks the base domain. It only changes on a
	// base-domain move (a dash migration keeps the same base label), and only
	// once the identity has flipped, so the old email keeps working during
	// dual-serve. The bcrypt hash is preserved by dexcfg.
	//
	// An entry whose email is missing or blank is repaired to the same address,
	// because the reconciler authorizes whatever this returns in kipper-users
	// and the empty string is not a login. HasAdmin is what keeps that from
	// inventing an admin on a config that has no static passwords at all.
	if wantEmail := "admin@" + s.Domain; identityIsNew(s) {
		cur, ok, aerr := cfg.AdminEmail()
		if aerr != nil {
			return "", "", aerr
		}
		if (!ok || cur != wantEmail) && cfg.HasAdmin() {
			if err := cfg.SetAdminEmail(wantEmail); err != nil {
				return "", "", err
			}
		}
	}
	email, _, err := cfg.AdminEmail()
	if err != nil {
		return "", "", err
	}
	out, err := cfg.Marshal()
	if err != nil {
		return "", "", err
	}
	return out, email, nil
}

// identityIsNew reports whether the active identity is the transition target
// (issuer already flipped) or steady state.
func identityIsNew(s Spec) bool {
	if s.Transition == nil {
		return true
	}
	switch s.Transition.Phase {
	case PhaseCuttingOver, PhaseVerifying, PhaseContracting:
		return true
	default:
		return false
	}
}

// --- ingress builders (match the installer's specs exactly) ---

// Each platform Ingress references one of these two namespace-scoped
// middleware variants.
const (
	securityHeadersMiddleware       = "security-headers"
	maxAgeSecurityHeadersMiddleware = "security-headers-max-age"
)

// PlatformMiddlewares returns both security middleware variants for namespace,
// first with domain-wide HSTS and then with host-only HSTS. Apply both in each
// platform Ingress namespace. Traefik drops routers with missing middleware,
// so requests to those hosts can return 404.
func PlatformMiddlewares(namespace string) []*unstructured.Unstructured {
	maxAge := SecurityHeadersMiddleware(namespace)
	maxAge.SetName(maxAgeSecurityHeadersMiddleware)
	unstructured.RemoveNestedField(maxAge.Object, "spec", "headers", "stsIncludeSubdomains")
	unstructured.RemoveNestedField(maxAge.Object, "spec", "headers", "stsPreload")
	return []*unstructured.Unstructured{SecurityHeadersMiddleware(namespace), maxAge}
}

// SecurityHeadersRef returns the Traefik middleware reference for a platform
// Ingress. It enables includeSubDomains and preload only if every host matches
// at least one cluster domain according to hostnames.UnderDomain. An empty
// host list selects domain-wide HSTS. With hosts but no domains, it selects
// host-only HSTS.
func SecurityHeadersRef(namespace string, hosts []string, domains ...string) string {
	name := securityHeadersMiddleware
	for _, host := range hosts {
		if !slices.ContainsFunc(domains, func(d string) bool { return hostnames.UnderDomain(host, d) }) {
			name = maxAgeSecurityHeadersMiddleware
		}
	}
	return fmt.Sprintf("%s-%s@kubernetescrd", namespace, name)
}

// withSecurityHeaders considers both the old and new cluster domains during an
// identity transition.
func (s Spec) withSecurityHeaders(ing networkingv1.Ingress) networkingv1.Ingress {
	domains := []string{s.Domain}
	if s.Transition != nil {
		domains = append(domains, s.Transition.FromDomain, s.Transition.ToDomain)
	}
	var hosts []string
	for _, rule := range ing.Spec.Rules {
		hosts = append(hosts, rule.Host)
	}
	ing.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = SecurityHeadersRef(ing.Namespace, hosts, domains...)
	return ing
}

// SecurityHeadersMiddleware returns the Traefik middleware for domain-wide
// HSTS, clickjacking protection, MIME sniffing protection, and referrer
// policy. The console and Dex supply their own Content-Security-Policy headers
// because overriding them here would break those services.
func SecurityHeadersMiddleware(namespace string) *unstructured.Unstructured {
	mw := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":      securityHeadersMiddleware,
			"namespace": namespace,
		},
		"spec": map[string]interface{}{
			"headers": map[string]interface{}{
				"stsSeconds":              int64(31536000),
				"stsIncludeSubdomains":    true,
				"stsPreload":              true,
				"contentTypeNosniff":      true,
				"browserXssFilter":        true,
				"referrerPolicy":          "strict-origin-when-cross-origin",
				"customFrameOptionsValue": "SAMEORIGIN",
				"customResponseHeaders": map[string]interface{}{
					"Server":       "",
					"X-Powered-By": "",
				},
			},
		},
	}}
	mw.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "traefik.io",
		Version: "v1alpha1",
		Kind:    "Middleware",
	})
	return mw
}

func ingressMeta(name, namespace string, issue bool) metav1.ObjectMeta {
	annotations := map[string]string{}
	if issue {
		annotations[clusterIssuerAnnotation] = clusterIssuer
	}
	return metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations}
}

func pathTypePrefix() *networkingv1.PathType {
	pt := networkingv1.PathTypePrefix
	return &pt
}

func backend(service string, port int32) networkingv1.IngressBackend {
	return networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
		Name: service,
		Port: networkingv1.ServiceBackendPort{Number: port},
	}}
}

func rulesFor(hosts []string, paths []networkingv1.HTTPIngressPath) []networkingv1.IngressRule {
	rules := make([]networkingv1.IngressRule, 0, len(hosts))
	for _, h := range hosts {
		rules = append(rules, networkingv1.IngressRule{
			Host:             h,
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths}},
		})
	}
	return rules
}

// ingressTLS splits hosts into per-issuance TLS entries. Custom-domain hosts
// share one entry carrying the cert-manager secretName. Gateway-fronted
// *.kipper.run hosts get an entry with no secretName: Traefik still needs the
// TLS router for the SNI, but the certificate served must be the default-store
// hop certificate the gateway pins (see console-api/internal/hopcert) — a
// cert-manager cert is unissuable there anyway, since the HTTP-01 challenge
// 404s at the gateway. A transition Ingress can carry both kinds at once.
func ingressTLS(hosts []string, tlsSecret string) []networkingv1.IngressTLS {
	var custom, gateway []string
	for _, h := range hosts {
		if hostnames.IsKipperRun(h) {
			gateway = append(gateway, h)
		} else {
			custom = append(custom, h)
		}
	}
	var entries []networkingv1.IngressTLS
	if len(custom) > 0 {
		entries = append(entries, networkingv1.IngressTLS{Hosts: custom, SecretName: tlsSecret})
	}
	if len(gateway) > 0 {
		entries = append(entries, networkingv1.IngressTLS{Hosts: gateway})
	}
	return entries
}

// needsIssuer reports whether any host requires a cert-manager certificate;
// the cluster-issuer annotation is only rendered then.
func needsIssuer(hosts []string) bool {
	for _, h := range hosts {
		if !hostnames.IsKipperRun(h) {
			return true
		}
	}
	return false
}

func ingress(name, namespace, tlsSecret string, hosts []string, paths []networkingv1.HTTPIngressPath) networkingv1.Ingress {
	class := ingressClass
	return networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: ingressMeta(name, namespace, needsIssuer(hosts)),
		Spec: networkingv1.IngressSpec{
			IngressClassName: &class,
			TLS:              ingressTLS(hosts, tlsSecret),
			Rules:            rulesFor(hosts, paths),
		},
	}
}

func consoleIngress(hosts []string) networkingv1.Ingress {
	return ingress("console", kipperSystemNS, "console-tls", hosts, []networkingv1.HTTPIngressPath{
		{Path: "/", PathType: pathTypePrefix(), Backend: backend("console", 80)},
		{Path: "/api", PathType: pathTypePrefix(), Backend: backend("console-api", 8080)},
		{Path: "/auth", PathType: pathTypePrefix(), Backend: backend("console-api", 8080)},
	})
}

func consoleAPIIngress(hosts []string) networkingv1.Ingress {
	return ingress("console-api", kipperSystemNS, "console-api-tls", hosts, []networkingv1.HTTPIngressPath{
		{Path: "/", PathType: pathTypePrefix(), Backend: backend("console-api", 8080)},
	})
}

func dexIngress(hosts []string) networkingv1.Ingress {
	return ingress("dex", dexNS, "dex-tls", hosts, []networkingv1.HTTPIngressPath{
		{Path: "/", PathType: pathTypePrefix(), Backend: backend("dex", 5556)},
	})
}

const (
	// SignInCodesIngressName identifies the Ingress that routes Dex password
	// and code forms through console-api for account checks and rate
	// limiting.
	SignInCodesIngressName = "sign-in-codes"
	// SignInCodesPath is where Dex asks for a second factor.
	SignInCodesPath = "/dex/mfa"
	// SignInFormPath is Dex's password form.
	SignInFormPath = "/dex/auth/local/login"
)

// signInCodesIngress relies on Traefik to serve the Dex Ingress certificate
// for the same hosts.
func signInCodesIngress(hosts []string) networkingv1.Ingress {
	ing := ingress(SignInCodesIngressName, kipperSystemNS, "", hosts, []networkingv1.HTTPIngressPath{
		{Path: SignInCodesPath, PathType: pathTypePrefix(), Backend: backend("console-api", 8080)},
		{Path: SignInFormPath, PathType: pathTypePrefix(), Backend: backend("console-api", 8080)},
	})
	ing.ObjectMeta = ingressMeta(SignInCodesIngressName, kipperSystemNS, false)
	ing.Spec.TLS = []networkingv1.IngressTLS{{Hosts: hosts}}
	return ing
}

func union(a, b string) []string {
	if a == b {
		return []string{a}
	}
	return []string{a, b}
}
