package platform

import "fmt"

// Chart versions pinned for the platform layer. Bumping these requires
// re-running install or upgrade; the reconciler does not migrate releases
// between major versions on its own.
const (
	LokiChartVersion           = "6.55.0"
	PromtailChartVersion       = "6.16.6"
	KubePrometheusStackVersion = "82.10.5"
)

// Image tags set inside those charts, whose own defaults stop at the images
// each chart release shipped with.
const (
	LokiImageTag          = "3.6.24"
	LokiGatewayRepository = "nginx/nginx-unprivileged"
	LokiGatewayImageTag   = "1.31.11-alpine"
	PrometheusImageTag    = "v3.13.7"
	GrafanaImageTag       = "12.4.17"
)

// HelmChartNamespace is where helm-controller HelmChart resources live and
// where the resulting releases land. Both the installer and the reconciler
// agree on this so create/delete/patch all target the same object.
const HelmChartNamespace = "kube-system"

// Grafana admin credentials. The password is generated once into a Secret
// the chart reads via grafana.admin.existingSecret, so it is never the
// static value the chart would otherwise bake in, and it stays stable across
// reinstall, upgrade, and reconcile re-apply. The installer and the
// reconciler both provision this Secret, so its coordinates live here as the
// one definition they share. Grafana has no public ingress (reached over
// kubectl port-forward), so the password gates local access only.
const (
	// MonitoringNamespace is the target namespace for the monitoring stack.
	MonitoringNamespace = "monitoring"
	// GrafanaDeploymentName is the Grafana Deployment the chart creates.
	GrafanaDeploymentName = "kube-prometheus-stack-grafana"
	// GrafanaAuthAnnotation marks a Grafana pod template rendered with the
	// auth-proxy settings; its value is GrafanaAuthVersion. Grafana's public
	// route is published only once pods carrying it have rolled out.
	GrafanaAuthAnnotation = "kipper.run/grafana-auth"
	GrafanaAuthVersion    = "v1"
	// GrafanaServerConfigMapName holds GF_SERVER_ROOT_URL, read by Grafana through envFrom.
	GrafanaServerConfigMapName = "grafana-server"
	// GrafanaAdminSecretName is the Kipper-owned Secret holding the admin
	// credentials. Distinct from the chart's own grafana Secret so the two
	// never collide.
	GrafanaAdminSecretName = "grafana-admin"
	// GrafanaAdminUserKey and GrafanaAdminPasswordKey are the Secret keys the
	// chart's userKey/passwordKey point at.
	GrafanaAdminUserKey     = "admin-user"
	GrafanaAdminPasswordKey = "admin-password"
	// GrafanaAdminUser is the fixed admin username stored under the user key.
	GrafanaAdminUser = "admin"
)

// LokiDefaultStorage is the log volume a fresh install requests.
const LokiDefaultStorage = "5Gi"

// LokiStorageSize returns the first non-empty size from templateSize and
// claimSize, or LokiDefaultStorage if both are empty. This preserves the
// immutable StatefulSet claim template, falling back to a surviving claim.
// Callers supply valid Kubernetes storage quantities or empty strings for
// absent objects. Values are returned unchanged without validation.
func LokiStorageSize(templateSize, claimSize string) string {
	switch {
	case templateSize != "":
		return templateSize
	case claimSize != "":
		return claimSize
	default:
		return LokiDefaultStorage
	}
}

// LokiStorageClass returns the storage class the Loki chart renders. An
// existing StatefulSet keeps its template's class exactly, because claim
// templates are immutable: nil means the template names no class. Without a
// StatefulSet a surviving claim's class is kept, and otherwise the mode's
// single-copy class is used. An empty claimClass falls back to the mode's class.
func LokiStorageClass(templateFound bool, templateClass *string, claimClass, mode string) *string {
	switch {
	case templateFound:
		return templateClass
	case claimClass != "":
		return &claimClass
	default:
		class := SingleWriterClass(mode)
		return &class
	}
}

// LokiHelmChart renders a Loki HelmChart with the supplied memory resources,
// storage quantity and storage class. Use ResourcesForProfile or
// EffectiveResources for res, LokiStorageSize for storage and LokiStorageClass
// for class. A nil class omits the storageClass value. A pointer to an empty
// string renders the chart's "-", an explicitly empty storageClassName.
// Values are interpolated without validation.
func LokiHelmChart(res Resources, storage string, class *string) string {
	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: loki
  namespace: %s
spec:
  repo: https://grafana.github.io/helm-charts
  chart: loki
  version: %s
  targetNamespace: monitoring
  createNamespace: true
  valuesContent: |-
    deploymentMode: SingleBinary
    loki:
      image:
        tag: "%s"
      auth_enabled: false
      analytics:
        reporting_enabled: false
      commonConfig:
        replication_factor: 1
      schemaConfig:
        configs:
          - from: "2024-01-01"
            store: tsdb
            object_store: filesystem
            schema: v13
            index:
              prefix: loki_index_
              period: 24h
      storage:
        type: filesystem
      # The compactor enforces retention_period. Its working directory keeps
      # deletion markers on the persistent volume so they survive pod restarts.
      compactor:
        working_directory: /var/loki/compactor
        retention_enabled: true
        delete_request_store: filesystem
      limits_config:
        retention_period: 72h
        # Retention also enables the deletion API by default. Disable it
        # because Loki runs without authentication.
        deletion_mode: disabled
    singleBinary:
      replicas: 1
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      resources:
        requests:
          cpu: 50m
          memory: %s
        limits:
          memory: %s
      persistence:
        enabled: true
        size: %s%s
        # Retaining the claim keeps the logs when the Helm controller
        # reinstalls a failed release. Disabling Loki deletes the claim.
        enableStatefulSetAutoDeletePVC: true
        whenDeleted: Retain
        whenScaled: Retain
    minio:
      enabled: false
    # The rules sidecar watches only Loki's namespace, so a Role there
    # provides all the Secret access it needs.
    rbac:
      namespaced: true
    gateway:
      # Allow the gateway to roll out on a single control-plane node by
      # removing the old pod before scheduling its replacement.
      deploymentStrategy:
        type: RollingUpdate
        rollingUpdate:
          maxSurge: 0
          maxUnavailable: 1
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      image:
        registry: docker.io
        repository: %s
        tag: "%s"
    read:
      replicas: 0
    write:
      replicas: 0
    backend:
      replicas: 0
    chunksCache:
      enabled: false
    resultsCache:
      enabled: false
    monitoring:
      selfMonitoring:
        enabled: false
        grafanaAgent:
          installOperator: false
    lokiCanary:
      enabled: false
    # The chart's Helm test requires the canary.
    test:
      enabled: false
`, HelmChartNamespace, LokiChartVersion, LokiImageTag, res.LokiMemoryRequest, res.LokiMemoryLimit, storage, lokiClassValue(class), LokiGatewayRepository, LokiGatewayImageTag)
}

// lokiClassValue renders the storageClass line under singleBinary.persistence.
func lokiClassValue(class *string) string {
	switch {
	case class == nil:
		return ""
	case *class == "":
		return "\n        storageClass: \"-\""
	default:
		return fmt.Sprintf("\n        storageClass: %q", *class)
	}
}

// PromtailHelmChart renders the promtail HelmChart that ships container logs
// to Loki. It is profile-independent today; promtail's footprint is small
// across all profiles.
func PromtailHelmChart() string {
	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: promtail
  namespace: %s
spec:
  repo: https://grafana.github.io/helm-charts
  chart: promtail
  version: %s
  targetNamespace: monitoring
  createNamespace: true
  valuesContent: |-
    config:
      clients:
        - url: http://loki-gateway.monitoring.svc.cluster.local/loki/api/v1/push
      snippets:
        # The Kubernetes API audit log is a host file on the server node
        # (kube-apiserver audit-log-path); shipping it into Loki is what
        # makes per-operator attribution queryable in Grafana. The mount
        # resolves to an empty directory on agent nodes, where the scrape
        # simply finds no file.
        extraScrapeConfigs: |
          - job_name: kubernetes-audit
            static_configs:
              - targets:
                  - localhost
                labels:
                  job: kubernetes-audit
                  __path__: /var/log/k3s-server/audit.log
    extraVolumes:
      - name: k3s-server-logs
        hostPath:
          path: /var/lib/rancher/k3s/server/logs
          # DirectoryOrCreate: agent nodes have no server/logs directory,
          # and a missing hostPath source would fail promtail's volume
          # setup there — dropping every container log on the node, not
          # just the audit scrape.
          type: DirectoryOrCreate
    extraVolumeMounts:
      - name: k3s-server-logs
        mountPath: /var/log/k3s-server
        readOnly: true
    # spc_t allows access to pod logs across SELinux labels.
    # Helm merges these settings with the chart's default hardening.
    # containerd ignores seLinuxOptions where k3s runs without SELinux.
    containerSecurityContext:
      seLinuxOptions:
        type: spc_t
      seccompProfile:
        type: RuntimeDefault
    resources:
      requests:
        cpu: 25m
        memory: 32Mi
      limits:
        memory: 128Mi
`, HelmChartNamespace, PromtailChartVersion)
}

// kube-state-metrics holds every object it watches in memory, so its peak is
// not its steady state: an API server restart makes it re-list the lot at once.
// A 64Mi limit carried a 23Mi steady state comfortably and still OOM-killed the
// pod nine times over on the first control-plane restart in 141 days. The limit
// is sized for the re-list rather than for the quiet hours. It reserves
// nothing, so the headroom costs an idle cluster nothing.
const (
	kubeStateMetricsMemoryRequest = "32Mi"
	kubeStateMetricsMemoryLimit   = "192Mi"
)

// NodeExporterServerName is the name on node-exporter's serving certificate.
// Prometheus scrapes each node by its IP and verifies the certificate against
// this name, so one certificate serves every node.
const NodeExporterServerName = KubePrometheusStackRelease + "-prometheus-node-exporter." + MonitoringNamespace + ".svc"

// NodeExporterCertName names the Certificate and the Secret holding
// node-exporter's serving certificate, its key and the issuing CA's certificate.
const NodeExporterCertName = "node-exporter-tls"

// NodeExporterTLSManifests renders the CA and serving certificate resources for
// node-exporter's TLS proxy. Apply these and wait for the serving certificate
// before installing the monitoring chart, whose pods mount its Secret.
func NodeExporterTLSManifests() string {
	return `apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: node-exporter-selfsigned
  namespace: ` + MonitoringNamespace + `
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: node-exporter-ca
  namespace: ` + MonitoringNamespace + `
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  isCA: true
  commonName: kipper-node-exporter-ca
  secretName: node-exporter-ca
  duration: 87600h
  # A renewed CA keeps its key, so certificates it issued before the renewal
  # still verify. cert-manager rotates the key unless told not to.
  privateKey:
    algorithm: ECDSA
    size: 256
    rotationPolicy: Never
  issuerRef:
    name: node-exporter-selfsigned
    kind: Issuer
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: node-exporter-ca-issuer
  namespace: ` + MonitoringNamespace + `
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  ca:
    secretName: node-exporter-ca
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: ` + NodeExporterCertName + `
  namespace: ` + MonitoringNamespace + `
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  secretName: ` + NodeExporterCertName + `
  dnsNames:
    - ` + NodeExporterServerName + `
  privateKey:
    algorithm: ECDSA
    size: 256
  issuerRef:
    name: node-exporter-ca-issuer
    kind: Issuer
`
}

// KubePrometheusStackHelmChart renders the monitoring chart with the supplied resources.
// Apply GrafanaNetworkPolicy first: Grafana trusts identity headers from Kipper's
// login gate and exposes logs and metrics across tenants.
func KubePrometheusStackHelmChart(res Resources) string {
	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: `+KubePrometheusStackRelease+`
  namespace: %s
spec:
  repo: https://prometheus-community.github.io/helm-charts
  chart: kube-prometheus-stack
  version: %s
  targetNamespace: monitoring
  createNamespace: true
  valuesContent: |-
    alertmanager:
      enabled: false
    prometheusOperator:
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      admissionWebhooks:
        patch:
          nodeSelector:
            node-role.kubernetes.io/control-plane: "true"
    kubelet:
      serviceMonitor:
        # The traffic view's CPU peaks read 30s rate windows at a 10s step.
        cAdvisorInterval: 10s
    prometheus:
      prometheusSpec:
        image:
          tag: %s
        retention: 3d
        nodeSelector:
          node-role.kubernetes.io/control-plane: "true"
        resources:
          requests:
            cpu: 100m
            memory: %s
          limits:
            memory: %s
        serviceMonitorSelectorNilUsesHelmValues: false
        podMonitorSelectorNilUsesHelmValues: false
    grafana:
      enabled: true
      image:
        tag: "%s"
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      # Avoid reserving CPU for a surge pod on a capacity-constrained node.
      deploymentStrategy:
        type: RollingUpdate
        rollingUpdate:
          maxSurge: 0
          maxUnavailable: 1
      # The admin password is generated once into the grafana-admin Secret
      # (provisioned by the installer and the PlatformConfig reconciler) and
      # read from there, so it is never a static default and stays stable
      # across upgrade and reconcile re-apply.
      admin:
        existingSecret: %s
        userKey: %s
        passwordKey: %s
      # Grafana's datasources span every tenant's logs and metrics. The chart's
      # own ingress stays off; Kipper publishes a route behind its login gate,
      # which passes the user and role in the X-WEBAUTH headers.
      ingress:
        enabled: false
      grafana.ini:
        analytics:
          reporting_enabled: false
          check_for_updates: false
          check_for_plugin_updates: false
        plugins:
          preinstall_disabled: true
          public_key_retrieval_disabled: true
        auth.proxy:
          enabled: true
          header_name: X-WEBAUTH-USER
          header_property: email
          auto_sign_up: true
          # Apply the role header on every request, so a demotion takes effect at once.
          sync_ttl: 0
          headers: "Role:X-WEBAUTH-ROLE"
          enable_login_token: false
        auth:
          disable_login_form: true
          disable_signout_menu: true
        auth.anonymous:
          enabled: false
        users:
          allow_sign_up: false
        # A long-lived WebSocket would outlive a revoked grant.
        live:
          max_connections: 0
        # The public route strips every cookie, so the Origin check must not
        # wait for a login cookie to be present.
        security:
          csrf_always_check: true
          # Keep email hashes out of Gravatar requests.
          disable_gravatar: true
      envFromConfigMaps:
        - name: `+GrafanaServerConfigMapName+`
          optional: true
      podAnnotations:
        `+GrafanaAuthAnnotation+`: `+GrafanaAuthVersion+`
      resources:
        requests:
          cpu: `+res.GrafanaCPURequest+`
          memory: 192Mi
        limits:
          memory: 512Mi
      # The dashboard and data source sidecars watch only monitoring, where
      # the stack installs all dashboards and data sources. A Role there
      # provides all the Secret access they need.
      rbac:
        namespaced: true
      sidecar:
        dashboards:
          searchNamespace: `+MonitoringNamespace+`
      additionalDataSources:
        - name: Loki
          type: loki
          access: proxy
          url: http://loki.monitoring.svc.cluster.local:3100
          jsonData:
            maxLines: 1000
    kube-state-metrics:
      # kube_pod_labels only carries name and namespace by default. The
      # usage-history queries join on the pod "app" and "app.kubernetes.io/
      # managed-by" labels to attribute container metrics to Kipper apps, so
      # those labels have to be allow-listed here or the join returns nothing.
      metricLabelsAllowlist:
        - pods=[app,app.kubernetes.io/managed-by]
      nodeSelector:
        node-role.kubernetes.io/control-plane: "true"
      resources:
        requests:
          cpu: 10m
          memory: `+kubeStateMetricsMemoryRequest+`
        limits:
          memory: `+kubeStateMetricsMemoryLimit+`
    prometheus-node-exporter:
      resources:
        requests:
          cpu: 10m
          memory: 32Mi
        limits:
          memory: 64Mi
      # Host-network metrics bypass the pod tunnel, so protect them with TLS
      # and RBAC. The chart puts the proxy on service.port and binds the
      # exporter to loopback on kubeRBACProxy.port.
      service:
        port: 9100
      kubeRBACProxy:
        enabled: true
        port: 8100
        tls:
          enabled: true
        containerSecurityContext:
          readOnlyRootFilesystem: true
          allowPrivilegeEscalation: false
        resources:
          requests:
            cpu: 10m
            memory: 16Mi
          limits:
            memory: 64Mi
      tlsSecret:
        enabled: true
        secretName: `+NodeExporterCertName+`
        volumeName: `+NodeExporterCertName+`
      prometheus:
        monitor:
          scheme: https
          bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
          tlsConfig:
            serverName: `+NodeExporterServerName+`
            ca:
              secret:
                name: `+NodeExporterCertName+`
                key: ca.crt
`, HelmChartNamespace, KubePrometheusStackVersion, PrometheusImageTag,
		res.PrometheusMemoryRequest, res.PrometheusMemoryLimit, GrafanaImageTag,
		GrafanaAdminSecretName, GrafanaAdminUserKey, GrafanaAdminPasswordKey)
}

// TraefikServiceMonitor scrapes Traefik's dedicated metrics Service (created
// by the Traefik chart when metrics.prometheus.service is enabled). It lives
// with the observability stack rather than the Traefik chart because the
// ServiceMonitor CRD only exists once kube-prometheus-stack is installed,
// and Traefik installs first. The endpoint port name keeps the selector from
// picking up Traefik's main service, which carries the same labels.
// ConsoleAPIServiceMonitor tells Prometheus to scrape the controller manager's
// own metrics, which is what makes a reconcile that fails every pass countable.
func ConsoleAPIServiceMonitor() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: console-api
  namespace: monitoring
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  namespaceSelector:
    matchNames:
      - kipper-system
  selector:
    matchLabels:
      app: console-api
  endpoints:
    - port: metrics
      interval: 30s
`
}

// KipperControllerAlerts detects repeated reconcile errors over an hour,
// covering retries spaced by exponential backoff. A separate longest-running
// processor alert detects stuck reconciles that have already left the queue.
func KipperControllerAlerts() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: kipper-controllers
  namespace: monitoring
  labels:
    app.kubernetes.io/managed-by: kipper
    release: kube-prometheus-stack
spec:
  groups:
    - name: kipper-controllers
      rules:
        - alert: KipperReconcileFailing
          expr: sum by (controller) (increase(controller_runtime_reconcile_errors_total[1h])) >= 3
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "the {{ $labels.controller }} reconciler has recorded repeated errors in the last hour"
            description: >-
              Three or more reconcile errors landed within the last hour, counted
              across every workload this controller manages. That can be one
              workload failing over and over, or three failing once each — the
              counter carries no workload label, so telling those apart starts
              with the log. The threshold is deliberately low, because a workload
              that fails every pass leaves each step after the failing one
              unapplied and can sit that way indefinitely. Start with the controller's own errors in Loki under
              namespace="kipper-system", app="console-api". If the cause is an
              object the controller may not touch, the workload holding it
              carries a ChildrenAdopted condition set to False that names it. See
              the Observability guide, "When a reconcile keeps failing".
        - alert: KipperReconcileWedged
          expr: max by (controller) (workqueue_longest_running_processor_seconds) > 300
          for: 10m
          labels:
            severity: warning
          annotations:
            summary: "a {{ $labels.controller }} reconcile has been running for over five minutes"
            description: >-
              One pass went in and has not come out, so nothing else on that
              controller's queue is moving behind it. This is a wedge rather than
              a failure — a failing pass returns and retries — so look for a call
              with no timeout: a hanging API request, a registry read, or a
              remote host that stopped answering.
`
}

func TraefikServiceMonitor() string {
	return `apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: traefik
  namespace: monitoring
  labels:
    app.kubernetes.io/managed-by: kipper
spec:
  namespaceSelector:
    matchNames:
      - traefik
  selector:
    matchLabels:
      app.kubernetes.io/name: traefik
  endpoints:
    - port: metrics
      interval: 30s
`
}
