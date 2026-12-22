package installer

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/getkipper/kipper/controller/pkg/hopca"
)

// traefikManifestTemplate carries one %s per entrypoint for the rendered
// trustedIPs list. The web entrypoint redirects everything to websecure:
// gated routes carry API keys in headers, and a key accepted over cleartext
// HTTP would undo the hashed, reveal-once key design. Let's Encrypt HTTP-01
// follows the redirect, so certificate issuance is unaffected.
const traefikManifestTemplate = `apiVersion: v1
kind: Namespace
metadata:
  name: traefik
---
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: traefik
  namespace: kube-system
spec:
  repo: https://traefik.github.io/charts
  chart: traefik
  targetNamespace: traefik
  version: 41.0.2
  valuesContent: |-
    # Pin v3.7.23 by digest to protect this entrypoint's path-based access controls.
    # The chart defaults to v3.7.6. Versions v3.0.0 through v3.7.12 route rootless
    # HTTP/1 request targets as "/" but forward them unchanged, bypassing router
    # path rules and path-scoped forwardAuth policies (GHSA-f52w-8j3h-j724, fixed
    # in v3.7.13). Versions v3.7.18, v3.7.20, v3.7.21 and v3.7.23 fix further
    # security advisories.
    # The chart pulls repository@digest regardless of the tag. As the chart
    # documents, pair image.digest with versionOverride so version checks use
    # the running version, which the chart cannot infer from a digest.
    versionOverride: v3.7.23
    # Keep reporting disabled across chart upgrades.
    global:
      checkNewVersion: false
      sendAnonymousUsage: false
    image:
      tag: v3.7.23
      digest: sha256:b6dce0b5902ca369f049d44a97f4932856472682764e2572f760694a9e61c968
    ingressRoute:
      dashboard:
        enabled: false
    providers:
      kubernetesIngress:
        allowEmptyServices: true
    # X-Forwarded-* is honored only from the listed proxies: the kipper.run
    # gateway (resolved at install/upgrade time) and any --trusted-proxy
    # entries. An empty list means forwarded headers are ignored, which is
    # the safe default when nothing sits in front of Traefik.
    ports:
      web:
        http:
          redirections:
            entryPoint:
              to: websecure
              scheme: https
              permanent: true
        forwardedHeaders:
          trustedIPs: %s
      websecure:
        forwardedHeaders:
          trustedIPs: %s
    # Ingress runs on the server node, because that is the address everything
    # points at: the cluster's DNS records, its gateway registration, and the
    # loopback pin the API server resolves its OIDC issuer through. With
    # externalTrafficPolicy Local, kube-proxy serves the NodePort only on a node
    # that has a Traefik pod, and k3s's service LB sends :443 to its own node's
    # NodePort — so a Traefik scheduled onto a worker leaves the published
    # address answering nothing, and takes operator authentication with it,
    # because the pin resolves to a port on the server that now drops traffic.
    # One replica has to be somewhere; this makes it the somewhere the rest of
    # the system already assumes.
    nodeSelector:
      node-role.kubernetes.io/control-plane: "true"
    tolerations:
      - key: node-role.kubernetes.io/control-plane
        operator: Exists
        effect: NoSchedule
      - key: CriticalAddonsOnly
        operator: Exists
    service:
      spec:
        # Preserves the client address, which the per-app rate limits and the
        # forwarded-header trust list above both depend on. It is also why the
        # nodeSelector is required rather than merely tidy.
        externalTrafficPolicy: Local
    # Prometheus metrics are on by default in the chart; the service label
    # (namespace-app-port) is what maps request counts back to Kipper apps.
    # Router labels stay off: router names embed hosts/paths and grow
    # unbounded with custom domains. The dedicated metrics Service is a
    # plain Service (no CRD dependency); the ServiceMonitor that scrapes it
    # ships with the observability stack, which owns that CRD.
    metrics:
      prometheus:
        addServicesLabels: true
        service:
          enabled: true
`

var aliasHeaderArgs = []string{
	"--entryPoints.web.http.aliasHeadersStrategy=delete",
	"--entryPoints.websecure.http.aliasHeadersStrategy=delete",
	// Routes without an explicit entry point also use metrics within the cluster.
	"--entryPoints.metrics.http.aliasHeadersStrategy=delete",
}

// renderTraefikManifest uses the trustedIPs YAML flow list and adds the
// file-provider settings for the hop certificate. The appended settings belong
// inside valuesContent, the HelmChart's final field, so their indentation matters.
func renderTraefikManifest(trustedIPs string) string {
	var hop strings.Builder
	hop.WriteString("    # Traefik reads its copy of the hop certificate from a file at startup, so it\n")
	hop.WriteString("    # serves the hop key before its Kubernetes provider has loaded the TLSStore. The\n")
	hop.WriteString("    # copy is optional: without it Traefik starts and serves as before.\n")
	hop.WriteString("    deployment:\n      additionalVolumes:\n        - name: kipper-hop\n          secret:\n")
	fmt.Fprintf(&hop, "            secretName: %s\n            optional: true\n", hopca.TraefikCopyName)
	hop.WriteString("    additionalVolumeMounts:\n      - name: kipper-hop\n")
	fmt.Fprintf(&hop, "        mountPath: %s\n        readOnly: true\n", hopca.TraefikMountPath)
	hop.WriteString("    additionalArguments:\n")
	for _, arg := range hopca.TraefikFileArgs {
		fmt.Fprintf(&hop, "      - %q\n", arg)
	}
	// Identity-header middleware matches dashed names. Some app runtimes treat
	// underscore spellings as the same header, so drop aliases to prevent spoofing.
	// This also drops underscore headers, as nginx does by default.
	for _, arg := range aliasHeaderArgs {
		fmt.Fprintf(&hop, "      - %q\n", arg)
	}
	return fmt.Sprintf(traefikManifestTemplate, trustedIPs, trustedIPs) + hop.String()
}

// renderTrustedIPs validates every entry as an IP or CIDR and renders the
// YAML flow list for the chart values. Bare IPs are normalized to host
// prefixes. Validation doubles as heredoc safety: only canonical prefix
// strings ever reach the manifest.
func renderTrustedIPs(proxies []string) (string, error) {
	if len(proxies) == 0 {
		return "[]", nil
	}
	rendered := make([]string, 0, len(proxies))
	seen := map[string]bool{}
	for _, p := range proxies {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(p)
		if err != nil {
			addr, addrErr := netip.ParseAddr(p)
			if addrErr != nil {
				return "", fmt.Errorf("invalid trusted proxy %q: must be an IP address or CIDR", p)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		canon := prefix.String()
		if seen[canon] {
			continue
		}
		seen[canon] = true
		rendered = append(rendered, `"`+canon+`"`)
	}
	if len(rendered) == 0 {
		return "[]", nil
	}
	return "[" + strings.Join(rendered, ", ") + "]", nil
}

// lookupIP is swapped in tests; DNS is otherwise the real resolver.
var lookupIP = net.LookupIP

// ResolveTrustedProxies returns the forwarded-header trust list for a
// cluster: the resolved addresses of its own *.kipper.run domain (the
// wildcard points at the central gateway, whose reverse proxy appends the
// real client IP) plus any operator-supplied entries. The gateway addresses
// are resolved fresh on every install and upgrade rather than persisted, so
// a gateway IP change cannot pin stale trust. Resolution failure warns and
// continues: the cluster still works, requests just carry the gateway's
// address as the client until the next upgrade resolves it.
func ResolveTrustedProxies(domain string, extras []string) []string {
	proxies := append([]string{}, extras...)
	if strings.HasSuffix(domain, ".kipper.run") {
		ips, err := lookupIP(domain)
		if err != nil {
			fmt.Printf("  ⚠  could not resolve %s to trust the kipper.run gateway for client IPs: %v\n", domain, err)
			return proxies
		}
		for _, ip := range ips {
			proxies = append(proxies, ip.String())
		}
	}
	return proxies
}

// InstallTraefik installs Traefik as the ingress controller using the
// k3s HelmChart CRD. We disable the k3s-bundled Traefik in the k3s
// config and install our own with custom settings. trustedProxies is the
// forwarded-header trust list from ResolveTrustedProxies.
func InstallTraefik(client CommandRunner, trustedProxies []string) error {
	trusted, err := renderTrustedIPs(trustedProxies)
	if err != nil {
		return err
	}
	manifest := renderTraefikManifest(trusted)

	applyCmd := fmt.Sprintf("cat <<'KIPEOF' | kubectl apply -f -\n%sKIPEOF", manifest)
	if _, err := client.Run(applyCmd); err != nil {
		return fmt.Errorf("applying traefik manifest: %w", err)
	}

	// The HelmChart controller needs time to pull the chart and create
	// the deployment. On a fresh server, downloading the chart and
	// pulling the container image can take several minutes. Wait for
	// the deployment to exist before checking rollout status.
	waitExistCmd := `for i in $(seq 1 60); do kubectl -n traefik get deployment/traefik >/dev/null 2>&1 && break; sleep 5; done`
	if _, err := client.Run(waitExistCmd); err != nil {
		return fmt.Errorf("waiting for traefik deployment to be created: %w", err)
	}

	waitCmd := "kubectl -n traefik rollout status deployment/traefik --timeout=300s"
	if _, err := client.Run(waitCmd); err != nil {
		return fmt.Errorf("waiting for traefik: %w", err)
	}

	return nil
}
