package installer

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// dexImage is digest-pinned: Dex signs the identities the whole platform and
// the Kubernetes API server trust, and a version tag is mutable where a digest
// is not. Digest of the v2.46.1 multi-arch index, verified 2026-12-22 against
// ghcr.
const dexImage = "ghcr.io/dexidp/dex:" + dexVersion + "@sha256:65b72ca0f4b0bf6d4ada84ec21da8851782563404ac7b8f926923d27ceced9ab"

const dexVersion = "v2.46.1"

// dexReadinessPath is Dex's health check on its web port. Dex serves every
// route under the issuer's path, and the issuer is always https://<host>/dex.
const dexReadinessPath = "/dex/healthz"

const dexManifestTemplate = `apiVersion: v1
kind: Namespace
metadata:
  name: dex
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: dex-config
  namespace: dex
data:
  config.yaml: |
    issuer: https://%s/dex
    storage:
      type: kubernetes
      config:
        inCluster: true
    web:
      http: 0.0.0.0:5556
    # Token lifetimes are the platform's session policy, so every value is
    # explicit. ID tokens are minutes-lived because the Kubernetes API
    # server will accept them as cluster credentials and a bearer token
    # cannot be revoked, only outlived; both the CLI and the console renew
    # silently through rotating refresh tokens. Refresh rotation stays on
    # (the default); reuseInterval absorbs near-simultaneous refreshes from
    # retried requests, concurrent tabs, and multiple machines. The idle
    # and absolute lifetimes bound how long an unused or stolen refresh
    # token stays alive.
    expiry:
      idTokens: "15m"
      authRequests: "10m"
      refreshTokens:
        reuseInterval: "30s"
        validIfNotUsedFor: "168h"
        absoluteLifetime: "720h"
    frontend:
      issuer: Kipper
      logoURL: https://%s/logo-stacked-light.svg
      theme: light
    enablePasswordDB: true
    connectors: []
    staticPasswords:
      - email: "admin@%s"
        hash: "%s"
        username: admin
    oauth2:
      skipApprovalScreen: true
    staticClients:
      - id: kipper-console
        name: Kipper Console
        redirectURIs:
          - https://%s/callback
        secretEnv: DEX_CLIENT_SECRET
      - id: kipper-cli
        name: Kipper CLI
        public: true
        redirectURIs:
          - http://localhost:18741/callback
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: dex
  namespace: dex
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: dex
rules:
  - apiGroups: ["dex.coreos.com"]
    resources: ["*"]
    verbs: ["*"]
  - apiGroups: ["apiextensions.k8s.io"]
    resources: ["customresourcedefinitions"]
    verbs: ["create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: dex
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: dex
subjects:
  - kind: ServiceAccount
    name: dex
    namespace: dex
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: dex
  namespace: dex
spec:
  replicas: 1
  selector:
    matchLabels:
      app: dex
  template:
    metadata:
      labels:
        app: dex
    spec:
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      serviceAccountName: dex
      containers:
        - name: dex
          image: ` + dexImage + `
          command: ["dex", "serve", "/etc/dex/config.yaml"]
          env:
            # Dex expands secretEnv (staticClients[0].secretEnv) from this. The
            # Secret is created before this Deployment, and Dex reads it with an
            # unchecked os.Getenv, so an empty value silently breaks the console
            # OAuth flow — the Secret must exist and be non-empty first.
            - name: DEX_CLIENT_SECRET
              valueFrom:
                secretKeyRef:
                  name: dex-oidc-client
                  key: secret
          # Dex expands environment variable references in connector configs
          # using the SSO client secrets stored by the console.
          envFrom:
            - secretRef:
                name: dex-connector-secrets
                optional: true
          ports:
            - containerPort: 5556
          readinessProbe:
            httpGet:
              path: ` + dexReadinessPath + `
              port: 5556
          volumeMounts:
            - name: config
              mountPath: /etc/dex
      volumes:
        - name: config
          configMap:
            name: dex-config
---
apiVersion: v1
kind: Service
metadata:
  name: dex
  namespace: dex
spec:
  selector:
    app: dex
  ports:
    - port: 5556
      targetPort: 5556
`

// dexOIDCClientSecretName is the Secret holding the kipper-console OAuth client
// secret. It lives in both the dex namespace (Dex expands it via secretEnv) and
// kipper-system (console-api mounts it via secretKeyRef), so the render never
// generates the secret and a reconfigure never regenerates it.
const dexOIDCClientSecretName = "dex-oidc-client" //nolint:gosec // G101: a Secret object name, not a credential

// renderDexManifest renders the Dex ConfigMap, Deployment, Service, and
// Ingress. Split from InstallDex so tests exercise the exact manifest the
// installer applies.
func renderDexManifest(dexHost, consoleHost, adminEmailDomain, adminPasswordHash string) string {
	manifest := fmt.Sprintf(dexManifestTemplate, dexHost, consoleHost, adminEmailDomain, adminPasswordHash, consoleHost)
	manifest += securityHeadersMiddlewares("dex")
	manifest += platformIngress("dex", "dex", dexHost, adminEmailDomain, "dex-tls",
		ingressBackendPath("/", "dex", 5556))
	return manifest
}

// InstallDex deploys Dex as the identity provider for the cluster.
//
// dexHost and consoleHost are the resolved hostnames for Dex and the
// console (admin overrides applied). adminEmailDomain is the bare
// cluster domain used to form the admin email "admin@<adminEmailDomain>".
//
// The console OAuth client secret is provisioned into the dex-oidc-client Secret
// before the Dex Deployment, which references it through an environment variable.
// It is generated on first install and reused on every re-run to preserve the
// console's OAuth flow.
//
// passwordSent reports an attempted apply of the admin password manifest.
// An apply error can occur after the server has committed the change.
func InstallDex(client CommandRunner, dexHost, consoleHost, adminEmailDomain, adminPasswordHash string) (passwordSent bool, err error) {
	if err := ensureDexClientSecret(client); err != nil {
		return false, err
	}

	manifest := renderDexManifest(dexHost, consoleHost, adminEmailDomain, adminPasswordHash)

	// The manifest contains the admin password hash, so use stdin and omit the
	// command and captured output from errors to protect it.
	if _, err := client.RunStdin("kubectl apply -f -", strings.NewReader(manifest)); err != nil {
		return true, fmt.Errorf("applying dex manifest: %w", withoutOutput(err))
	}

	// Restart Dex so it reloads any ConfigMap changes on a re-run.
	restartCmd := "kubectl rollout restart deployment/dex -n dex"
	if _, err := client.Run(restartCmd); err != nil {
		return true, fmt.Errorf("restarting dex: %w", err)
	}

	waitCmd := "kubectl -n dex rollout status deployment/dex --timeout=120s"
	if _, err := client.Run(waitCmd); err != nil {
		return true, fmt.Errorf("waiting for dex: %w", err)
	}

	return true, nil
}

const dexStateDone = "dex-state-done"

// dexImageQuery prints the Dex Deployment's name and the image of its dex
// container, each between markers, then a completion line. A missing Dex
// prints only the completion line.
var dexImageQuery = `kubectl -n dex get deployment dex --ignore-not-found ` +
	`-o jsonpath='{"dex-deployment["}{.metadata.name}{"]dex-image["}{.spec.template.spec.containers[?(@.name=="dex")].image}{"]"}' && ` +
	`echo ` + dexStateDone

var dexImagePayload = regexp.MustCompile(`dex-deployment\[[^\]]*\]dex-image\[([^\]]*)\]`)

// dexUpgradePatch moves the dex container to dexImage and gives it the
// install manifest's readiness probe, so the rollout waits until Dex serves.
// The probe replaces any earlier one whole, since two handlers are invalid.
var dexUpgradePatch = `{"spec":{"template":{"spec":{"containers":[{"name":"dex","image":"` + dexImage +
	`","readinessProbe":{"$patch":"replace","httpGet":{"path":"` + dexReadinessPath + `","port":5556}}}]}}}}`

// UpgradeDex moves the Dex Deployment to dexImage and waits for the rollout,
// also when the image is already set, so a retry after a failed rollout does
// not report success. Only the image and its readiness probe change: the
// console keeps users in Dex's ConfigMap and connector secrets in its
// environment, and the install manifest would overwrite both. A cluster
// without Dex, or with a newer or unreadable Dex release, returns
// componentSkipped and is left unchanged.
func UpgradeDex(client CommandRunner) error {
	out, err := client.Run(dexImageQuery)
	if err != nil {
		return fmt.Errorf("reading the Dex image: %w", err)
	}
	if !strings.Contains(out, dexStateDone) {
		return fmt.Errorf("unexpected output reading the Dex image: %q", strings.TrimSpace(out))
	}
	m := dexImagePayload.FindStringSubmatch(out)
	if len(m) < 2 && (strings.Contains(out, "dex-deployment[") || strings.Contains(out, "dex-image[")) {
		return fmt.Errorf("unexpected output reading the Dex image: %q", strings.TrimSpace(out))
	}
	if len(m) < 2 {
		return &componentSkipped{reason: "this cluster has no Dex Deployment"}
	}
	image := strings.TrimSpace(m[1])
	if image == "" {
		return fmt.Errorf("the dex Deployment has no dex container")
	}
	needed, err := DexUpgradeNeeded(image)
	if err != nil {
		return err
	}
	if needed {
		if _, err := client.Run("kubectl -n dex patch deployment dex --type=strategic -p '" + dexUpgradePatch + "'"); err != nil {
			return fmt.Errorf("updating the Dex image: %w", err)
		}
	}
	if _, err := client.Run("kubectl -n dex rollout status deployment/dex --timeout=180s"); err != nil {
		return fmt.Errorf("waiting for dex: %w", err)
	}
	return nil
}

// DexUpgradeNeeded reports whether UpgradeDex changes a Dex running image:
// false for dexImage itself, true for any other image of an older or equal
// release. A newer release, or an image without a release tag kip can read,
// such as a digest alone or a vendor tag, returns componentSkipped, because it
// may be newer than the pin.
func DexUpgradeNeeded(image string) (bool, error) {
	if image == dexImage {
		return false, nil
	}
	have, err := parseReleaseVersion(imageTag(image))
	if err != nil {
		shown, _, _ := strings.Cut(image, "@")
		return false, &componentSkipped{reason: fmt.Sprintf("kip cannot read a Dex release from %s, so it keeps that image", shown)}
	}
	pinned, _ := parseReleaseVersion(dexVersion)
	if pinned.less(have) {
		return false, &componentSkipped{reason: fmt.Sprintf("it runs %s, newer than %s, which this kip installs", imageTag(image), dexVersion)}
	}
	return true, nil
}

// DexImage returns the digest-pinned image this kip gives Dex.
func DexImage() string { return dexImage }

// DexTarget returns the Dex release this kip installs and upgrades to.
func DexTarget() string { return dexVersion }

// ensureDexClientSecret provisions the kipper-console client secret into the
// dex-oidc-client Secret in both the dex and kipper-system namespaces, reusing an
// existing value so a re-run preserves it. It runs before the Dex Deployment so
// the secretEnv reference resolves to a non-empty value on first boot.
func ensureDexClientSecret(client CommandRunner) error {
	// Ensure both namespaces exist; the Secret has to precede the Dex Deployment
	// that references it, and dex-oidc-client also mirrors into kipper-system for
	// console-api.
	for _, ns := range []string{"dex", "kipper-system"} {
		if _, err := client.Run(ensureNamespaceCmd(ns)); err != nil {
			return fmt.Errorf("ensuring namespace %s: %w", ns, err)
		}
	}

	value, err := readDexClientSecret(client)
	if err != nil {
		return fmt.Errorf("reading existing dex client secret: %w", err)
	}
	if value == "" {
		value, err = generateSecret(32)
		if err != nil {
			return fmt.Errorf("generating client secret: %w", err)
		}
	}

	for _, ns := range []string{"dex", "kipper-system"} {
		if _, err := client.RunStdin(applySecretCmd(ns, dexOIDCClientSecretName, "secret"), strings.NewReader(value)); err != nil {
			return fmt.Errorf("applying %s secret in %s: %w", dexOIDCClientSecretName, ns, err)
		}
	}
	return nil
}

// readDexClientSecret returns the existing client secret from either namespace,
// or empty only when the Secret is genuinely absent from both. A read that fails
// for any other reason (API unavailable, RBAC) is returned as an error so the
// caller stops rather than minting a fresh secret over a live one.
func readDexClientSecret(client CommandRunner) (string, error) {
	for _, ns := range []string{"dex", "kipper-system"} {
		value, err := readSecretValue(client, ns, dexOIDCClientSecretName, "secret")
		if err != nil {
			return "", err
		}
		if v := strings.TrimSpace(value); v != "" {
			return v, nil
		}
	}
	return "", nil
}

func generateSecret(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
