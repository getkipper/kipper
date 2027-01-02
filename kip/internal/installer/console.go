package installer

import (
	"fmt"
	"regexp"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/getkipper/kipper/controller/pkg/hostnames"
	"github.com/getkipper/kipper/controller/pkg/serving"
)

// adminEmailPattern is a conservative email check. It rejects anything
// that is not a plain address, which also guarantees the value is safe to
// interpolate into the seed shell command and the JSON it builds (no
// quotes, semicolons, spaces, or shell metacharacters can appear).
var adminEmailPattern = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)

// ConsoleRBACManifest defines console-api's service account and cluster-wide
// and namespaced permissions. kip upgrade reapplies it so new permissions
// reach existing clusters.
const ConsoleRBACManifest = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: console-api
  namespace: kipper-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: console-api
rules:
  # Workloads, config and storage the console manages across every project namespace.
  # Pod updates let the Volume controller adopt restored holder pods by setting their owner reference.
  # They also let the Service controller update the dump-hook timeout annotation on existing Postgres pods.
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["pods/exec"]
    verbs: ["get", "create"]
  - apiGroups: [""]
    resources: ["secrets", "configmaps", "services", "persistentvolumeclaims"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  # The project reconciler projects membership onto per-namespace
  # RoleBindings. The bind verb on exactly the three staged project roles
  # lets it reference them without holding their permissions itself; RBAC's
  # escalation prevention rejects the binding writes otherwise.
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["rolebindings"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["rbac.authorization.k8s.io"]
    resources: ["clusterroles"]
    verbs: ["bind"]
    resourceNames: ["kipper:project-viewer", "kipper:project-deployer", "kipper:project-owner"]
  # The ClusterIdentity cutover gate reads the API server's active
  # authentication config hash from /metrics to confirm kip has staged the
  # new issuer before the in-cluster Dex flip.
  - nonResourceURLs: ["/metrics"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  # delete: the project reconciler removes both objects when a project
  # goes tierless.
  - apiGroups: [""]
    resources: ["resourcequotas", "limitranges"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  - apiGroups: [""]
    resources: ["nodes"]
    verbs: ["get", "list", "watch"]
  # The NotReady alert names the services stranded on a node and the nodes
  # holding a current copy of their data.
  - apiGroups: [""]
    resources: ["persistentvolumes"]
    verbs: ["get", "list"]
  - apiGroups: ["longhorn.io"]
    resources: ["replicas"]
    verbs: ["get", "list"]
  - apiGroups: [""]
    resources: ["events"]
    verbs: ["get", "list", "create", "patch"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["apps"]
    resources: ["daemonsets"]
    verbs: ["get", "list"]
  # Reading ReplicaSets and ReplicationControllers identifies pod ownership
  # and environment consumers before retirement. A selector match alone cannot
  # establish ownership, and a template can create pods later even if none exist now.
  # Deleting scaled-down ReplicaSets removes Function history whose templates
  # still contain an event poller's password as a literal value.
  - apiGroups: ["apps"]
    resources: ["replicasets"]
    verbs: ["get", "list", "delete"]
  - apiGroups: [""]
    resources: ["replicationcontrollers"]
    verbs: ["get", "list"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses", "networkpolicies"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["autoscaling"]
    resources: ["horizontalpodautoscalers"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["metrics.k8s.io"]
    resources: ["pods", "nodes"]
    verbs: ["get", "list"]
  # Kipper custom resources and their status subresources.
  - apiGroups: ["kipper.run"]
    resources: ["apps", "services", "functions", "jobs", "volumes", "projects", "datatransfers", "workloadnames", "resourcetunings"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["kipper.run"]
    resources: ["apps/status", "services/status", "functions/status", "jobs/status", "volumes/status", "projects/status", "platformconfigs/status", "datatransfers/status", "resourcetunings/status"]
    verbs: ["get", "update", "patch"]
  - apiGroups: ["kipper.run"]
    resources: ["platformconfigs"]
    verbs: ["get", "list", "watch", "update", "patch"]
  # The custom verb the kipper-storage-copies-change admission policy checks.
  - apiGroups: ["kipper.run"]
    resources: ["services", "volumes", "projects"]
    verbs: ["set-copies"]
  # The serving-identity reconciler watches the cluster-scoped ClusterIdentity
  # singleton and writes its status; the Ingress, ConfigMap, Secret and
  # Deployment rules above already grant the objects it drives at cutover
  # (dex-config, kipper-users, dex-oidc-client, the dex and console-api rollouts).
  - apiGroups: ["kipper.run"]
    resources: ["clusteridentities"]
    verbs: ["get", "list", "watch"]
  # Dex stores factors in user identities. The sign-in request identifies
  # the account for rate limiting, and session revocation requires deletion.
  - apiGroups: ["dex.coreos.com"]
    resources: ["useridentities"]
    verbs: ["get", "list", "create", "patch", "delete"]
  - apiGroups: ["dex.coreos.com"]
    resources: ["authrequests"]
    verbs: ["get", "list", "delete"]
  - apiGroups: ["dex.coreos.com"]
    resources: ["refreshtokens", "offlinesessionses", "authcodes"]
    verbs: ["list", "delete"]
  - apiGroups: ["kipper.run"]
    resources: ["clusteridentities/status"]
    verbs: ["get", "update", "patch"]
  - apiGroups: ["kipper.run"]
    resources: ["resourceadjustments"]
    verbs: ["get", "list", "watch", "create"]
  - apiGroups: ["kipper.run"]
    resources: ["usageplans", "apikeys"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  # Rollups are written by kipper-authz; the console only reads them for
  # usage views and deletes them past retention.
  - apiGroups: ["kipper.run"]
    resources: ["usagerollups"]
    verbs: ["get", "list", "watch", "delete"]
  # Backup/restore (Velero), scale-to-zero (KEDA), routing (Traefik), packaged installs (Helm).
  - apiGroups: ["velero.io"]
    resources: ["backups", "restores"]
    verbs: ["get", "list", "create", "delete"]
  - apiGroups: ["velero.io"]
    resources: ["schedules"]
    verbs: ["get", "list", "update"]
  # Cancel volume restores whose pod no longer exists.
  - apiGroups: ["velero.io"]
    resources: ["podvolumerestores"]
    verbs: ["list", "patch"]
  # Velero processes deletion requests to remove backups and their stored data.
  - apiGroups: ["velero.io"]
    resources: ["deletebackuprequests"]
    verbs: ["list", "create"]
  # Allow the console to refuse backups on read-only storage before creating them.
  - apiGroups: ["velero.io"]
    resources: ["backupstoragelocations"]
    resourceNames: ["default"]
    verbs: ["get"]
  - apiGroups: ["keda.sh"]
    resources: ["scaledobjects", "triggerauthentications"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  - apiGroups: ["http.keda.sh"]
    resources: ["httpscaledobjects"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  # "patch" covers the server-side apply the serving reconciler uses for the
  # platform security-headers Middleware.
  - apiGroups: ["traefik.io"]
    resources: ["middlewares"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  # The hop-cert reconciler owns the default TLSStore (the stable serving
  # certificate the kipper.run gateway pins) and lists every namespace for a
  # competing "default" store, which would displace the pinned certificate.
  - apiGroups: ["traefik.io"]
    resources: ["tlsstores"]
    verbs: ["get", "list", "watch", "create", "update", "patch"]
  # The console manages Postgres certificates issued by kipper-service-ca.
  - apiGroups: ["cert-manager.io"]
    resources: ["certificates"]
    verbs: ["get", "create", "update", "delete"]
  # Updating Certificate status lets the console request a new key after a restore.
  - apiGroups: ["cert-manager.io"]
    resources: ["certificates/status"]
    verbs: ["update"]
  - apiGroups: ["helm.cattle.io"]
    resources: ["helmcharts"]
    verbs: ["get", "list", "watch", "create", "update", "delete"]
  - apiGroups: ["monitoring.coreos.com"]
    resources: ["servicemonitors"]
    verbs: ["get", "list", "watch", "create", "update"]
  # Storage copies status and conversion read Longhorn's objects on a timer,
  # and Longhorn volumes are also watched. A conversion patches the volume's
  # replica count, node selector and locality, switches the revision counter
  # on for the volume, its engines and replicas, and attaches the volume on
  # the server through its attachment record. Longhorn removes the extra
  # replicas itself.
  # The rules are cluster-wide because local-path clusters have no
  # longhorn-system namespace to hold a Role.
  - apiGroups: ["longhorn.io"]
    resources: ["volumes"]
    verbs: ["get", "list", "watch", "patch"]
  - apiGroups: ["longhorn.io"]
    resources: ["engines", "replicas"]
    verbs: ["get", "list", "patch"]
  - apiGroups: ["longhorn.io"]
    resources: ["volumeattachments"]
    verbs: ["get", "patch"]
  - apiGroups: ["longhorn.io"]
    resources: ["nodes", "settings"]
    verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: console-api
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: console-api
subjects:
  - kind: ServiceAccount
    name: console-api
    namespace: kipper-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: console-api
  namespace: kipper-system
rules:
  # Leader leases coordinate the controllers, resource sizing, route-name
  # cleanup, and legacy database-state migration across console-api replicas.
  - apiGroups: ["coordination.k8s.io"]
    resources: ["leases"]
    verbs: ["get", "create", "update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: console-api
  namespace: kipper-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: console-api
subjects:
  - kind: ServiceAccount
    name: console-api
    namespace: kipper-system
`

const consoleManifestTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: console-api
  namespace: kipper-system
spec:
  replicas: 1
  selector:
    matchLabels:
      app: console-api
  template:
    metadata:
      labels:
        app: console-api
    spec:
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      serviceAccountName: console-api
      # Allows controller reconciles to drain before Lease release, followed
      # by up to 15 seconds for in-flight HTTP requests within this grace period.
      terminationGracePeriodSeconds: 60
      # console-api holds a cluster-powerful ServiceAccount, so its own pod is
      # locked down: non-root, no privilege escalation, all capabilities
      # dropped, the default seccomp profile, and a read-only root filesystem.
      # The binary reads config from env and talks to the API server; it never
      # writes to its rootfs, so the only writable mount is an ephemeral /tmp.
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: console-api
          image: ghcr.io/getkipper/kipper-console-api:latest
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
          ports:
            - containerPort: 8080
            - name: metrics
              containerPort: 8081
          volumeMounts:
            - name: tmp
              mountPath: /tmp
          env:
            - name: POD_UID
              valueFrom:
                fieldRef:
                  fieldPath: metadata.uid
            - name: DEX_ISSUER
              value: "https://%s/dex"
            - name: DEX_CLIENT_SECRET
              valueFrom:
                secretKeyRef:
                  name: dex-oidc-client
                  key: secret
            - name: DEX_REDIRECT_URI
              value: "https://%s/callback"
            - name: CLUSTER_DOMAIN
              value: "%s"
            # Base domain a post-login redirect or SSO-code mint may target,
            # beyond the console host. No cookie is scoped to it. Empty on
            # *.kipper.run clusters, where hosts are siblings under the shared
            # apex with no safe base to allow (see UIDomainFor).
            - name: UI_DOMAIN
              value: "%s"
            # Resolved hostnames for each Kipper component. These reflect
            # admin overrides set via --console-domain/--console-api-domain/
            # --dex-domain at install time, or default to the SubdomainFor
            # convention when no override was given. Handlers read these to
            # build outbound URLs without re-applying the convention.
            - name: CONSOLE_DOMAIN
              value: "%s"
            - name: CONSOLE_API_DOMAIN
              value: "%s"
            - name: DEX_DOMAIN
              value: "%s"
            # Used by the gateway heartbeat to keep the kipper.run
            # subdomain alive (see console-api/gateway_heartbeat.go).
            # CLUSTER_DOMAIN may later be overwritten with a custom
            # domain by 'kip cluster domain', so we keep the original
            # kipper.run domain in a separate env var.
            - name: KIPPER_RUN_DOMAIN
              value: "%s"
            - name: CLUSTER_HOST
              value: "%s"
            - name: SIDECAR_IMAGE
              value: "ghcr.io/getkipper/kipper-sidecar:latest"
            - name: DATAMOVER_IMAGE
              value: "ghcr.io/getkipper/kipper-datamover:latest"
            # Host-level security controls. Uncommenting requires editing
            # this Deployment on the cluster, which is exactly the point:
            # these outrank any console login.
            #
            # Refuse every outbound cluster migration from this cluster:
            # - name: KIPPER_DISABLE_OUTBOUND_MIGRATION
            #   value: "1"
            #
            # Days a newly enrolled 2FA factor waits before it can authorize
            # a migration (default 7):
            # - name: KIPPER_MIGRATION_2FA_MIN_AGE_DAYS
            #   value: "7"
            #
            # Security events (migration lifecycle, 2FA changes) additionally
            # deliver via these console-independent channels:
            # - name: KIPPER_SECURITY_WEBHOOK
            #   value: "https://hooks.slack.com/services/..."
            # - name: KIPPER_SECURITY_SMTP_HOST
            #   value: "mail.example.com"
            # - name: KIPPER_SECURITY_SMTP_TO
            #   value: "security@example.com"
            # - name: KIPPER_SECURITY_SMTP_USERNAME
            #   value: "alerts@example.com"
            # - name: KIPPER_SECURITY_SMTP_PASSWORD
            #   valueFrom:
            #     secretKeyRef:
            #       name: security-smtp
            #       key: password
      volumes:
        - name: tmp
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: console-api
  namespace: kipper-system
spec:
  selector:
    app: console-api
  ports:
    - name: http
      port: 8080
      targetPort: 8080
    - name: metrics
      port: 8081
      targetPort: metrics
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: console
  namespace: kipper-system
spec:
  replicas: 1
  selector:
    matchLabels:
      app: console
  template:
    metadata:
      labels:
        app: console
    spec:
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      containers:
        - name: console
          image: ghcr.io/getkipper/kipper-console:latest
          ports:
            - containerPort: 80
---
apiVersion: v1
kind: Service
metadata:
  name: console
  namespace: kipper-system
spec:
  selector:
    app: console
  ports:
    - port: 80
      targetPort: 80
`

// platformIngressTemplate renders one platform Ingress. The first %s pair is
// name/namespace, the third the annotation block, then the TLS host, the
// secretName fragment, the rule host, and the backend paths block.
const platformIngressTemplate = `---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: %s
  namespace: %s%s
spec:
  ingressClassName: traefik
  tls:
    - hosts:
        - "%s"%s
  rules:
    - host: "%s"
      http:
        paths:
%s`

// ingressBackendPath renders one backend path entry for platformIngress.
func ingressBackendPath(path, service string, port int) string {
	return fmt.Sprintf(`          - path: %s
            pathType: Prefix
            backend:
              service:
                name: %s
                port:
                  number: %d
`, path, service, port)
}

// DesiredConsoleAPIDeployment parses the console-api Deployment from the install
// manifest so upgrades share the installer's pod settings. It uses placeholder
// hosts because callers need the security contexts, writable /tmp mount,
// termination grace period and environment defaults. The serving reconciler
// manages serving environment variables, and kip upgrade manages image pinning.
// It returns an error if no console-api Deployment can be decoded.
func DesiredConsoleAPIDeployment() (*appsv1.Deployment, error) {
	manifest := renderConsoleManifest("dex", "console", "console-api", "example.com", "", "")
	for _, doc := range strings.Split(manifest, "\n---\n") {
		var dep appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &dep); err != nil {
			continue
		}
		if dep.Kind == "Deployment" && dep.Name == "console-api" {
			return &dep, nil
		}
	}
	return nil, fmt.Errorf("console-api Deployment not found in the rendered install manifest")
}

// renderConsoleManifest renders the console and console-api Deployments,
// Services, and Ingresses. Split from DeployConsole so tests exercise the
// exact manifest the installer applies.
func renderConsoleManifest(dexHost, consoleHost, consoleAPIHost, bareDomain, kipperRunDomain, host string) string {
	manifest := fmt.Sprintf(consoleManifestTemplate,
		dexHost, consoleHost, bareDomain, UIDomainFor(bareDomain),
		consoleHost, consoleAPIHost, dexHost,
		kipperRunDomain, host)
	// The console and console API share one set of security middleware in
	// kipper-system.
	manifest += securityHeadersMiddlewares("kipper-system")
	manifest += platformIngress("console", "kipper-system", consoleHost, bareDomain, "console-tls",
		ingressBackendPath("/", "console", 80),
		ingressBackendPath("/api", "console-api", 8080),
		ingressBackendPath("/auth", "console-api", 8080))
	manifest += platformIngress("console-api", "kipper-system", consoleAPIHost, bareDomain, "console-api-tls",
		ingressBackendPath("/", "console-api", 8080))
	return manifest
}

// platformIngress renders a platform Ingress with host-specific security
// headers and TLS settings. Custom domains use cert-manager. For *.kipper.run
// hosts, HTTP-01 challenges return 404 at the gateway. Omitting the issuer
// annotation and secretName lets Traefik serve the pinned hop certificate from
// its default store (see console-api/internal/hopcert). The spec must match
// the serving package's builders because they reapply these objects at each
// identity transition.
func platformIngress(name, namespace, host, clusterDomain, tlsSecret string, paths ...string) string {
	// Traefik resolves the middleware in the Ingress namespace using the
	// <namespace>-<name>@kubernetescrd reference from the serving package.
	annotations := []string{
		"traefik.ingress.kubernetes.io/router.middlewares: " +
			serving.SecurityHeadersRef(namespace, []string{host}, clusterDomain),
	}
	secretFragment := ""
	if !hostnames.IsKipperRun(host) {
		annotations = append(annotations, "cert-manager.io/cluster-issuer: letsencrypt-prod")
		secretFragment = "\n      secretName: " + tlsSecret
	}
	annotationBlock := "\n  annotations:"
	for _, a := range annotations {
		annotationBlock += "\n    " + a
	}
	return fmt.Sprintf(platformIngressTemplate,
		name, namespace, annotationBlock, host, secretFragment, host, strings.Join(paths, ""))
}

// securityHeadersMiddlewares renders both HSTS variants with the same
// clickjacking, MIME sniffing, and referrer protections. Sharing the
// definitions with the reconciler prevents it from overwriting the installer's
// settings on every pass.
func securityHeadersMiddlewares(namespace string) string {
	manifest := ""
	for _, mw := range serving.PlatformMiddlewares(namespace) {
		body, err := yaml.Marshal(mw.Object)
		if err != nil {
			// A marshal failure indicates a bug in the built-in middleware
			// definitions exercised by the installer tests.
			panic(fmt.Sprintf("rendering %s middleware: %v", mw.GetName(), err))
		}
		manifest += "---\n" + string(body)
	}
	return manifest
}

// DeployConsole installs the Kipper web console and its API backend
// into the kipper-system namespace with an Ingress for the console domain.
//
// dexHost / consoleHost / consoleAPIHost are the resolved component
// hostnames (admin overrides applied or SubdomainFor defaults).
// bareDomain is the cluster's serving base domain (CLUSTER_DOMAIN).
// kipperRunDomain is the registered *.kipper.run domain the gateway
// heartbeat keeps alive — after a custom-domain move it differs from
// bareDomain, so it is a separate input. host is the cluster's public IP
// or hostname.
func DeployConsole(client CommandRunner, dexHost, consoleHost, consoleAPIHost, bareDomain, kipperRunDomain, host string) error {
	applyRBACCmd := fmt.Sprintf("cat <<'KIPEOF' | kubectl apply -f -\n%sKIPEOF", ConsoleRBACManifest)
	if _, err := client.Run(applyRBACCmd); err != nil {
		return fmt.Errorf("applying console rbac: %w", err)
	}

	manifest := renderConsoleManifest(dexHost, consoleHost, consoleAPIHost, bareDomain, kipperRunDomain, host)

	applyCmd := fmt.Sprintf("cat <<'KIPEOF' | kubectl apply -f -\n%sKIPEOF", manifest)
	if _, err := client.Run(applyCmd); err != nil {
		return fmt.Errorf("applying console manifest: %w", err)
	}

	// The admin login identity is the Dex static-password account, which
	// InstallDex creates as admin@<bareDomain> from the same domain value.
	// Seed the role store with that exact address — not opts.AdminEmail,
	// which is the Let's Encrypt contact and can differ — so the admin is
	// authorized on first login instead of authenticating and getting 403.
	if err := seedAdminUser(client, "admin@"+bareDomain); err != nil {
		return err
	}

	waitCmd := "kubectl -n kipper-system rollout status deployment/console-api --timeout=120s"
	if _, err := client.Run(waitCmd); err != nil {
		return fmt.Errorf("waiting for console-api: %w", err)
	}

	waitConsoleCmd := "kubectl -n kipper-system rollout status deployment/console --timeout=120s"
	if _, err := client.Run(waitConsoleCmd); err != nil {
		return fmt.Errorf("waiting for console: %w", err)
	}

	return nil
}

// seedAdminUser creates the kipper-users ConfigMap with adminEmail as the
// sole admin, but only when it does not already exist. The console-api
// RoleStore reads this ConfigMap and fails closed for anyone not listed,
// so the admin must be seeded at install rather than auto-granted on first
// login. Create-if-absent (not apply) is deliberate: the RoleStore manages
// this ConfigMap at runtime, so a re-install or upgrade must not reset the
// user list back to just the admin.
func seedAdminUser(client CommandRunner, adminEmail string) error {
	if !adminEmailPattern.MatchString(adminEmail) {
		return fmt.Errorf("invalid admin email %q: must be a plain email address", adminEmail)
	}
	users := fmt.Sprintf(`{%q:"admin"}`, adminEmail)
	seedCmd := fmt.Sprintf(
		"kubectl -n kipper-system get configmap kipper-users >/dev/null 2>&1 || "+
			"kubectl -n kipper-system create configmap kipper-users "+
			"--from-literal=users='%s'",
		users,
	)
	if _, err := client.Run(seedCmd); err != nil {
		return fmt.Errorf("seeding admin user: %w", err)
	}
	return nil
}
