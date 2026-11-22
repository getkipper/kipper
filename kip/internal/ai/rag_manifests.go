package ai

import "fmt"

// Pinned chart versions for the Phase 2 RAG bundle. Same verification
// rule as Phase 1: bump intentionally and update the snapshot tests
// when upgrading. Verify against the project's release page or the
// chart's values.yaml before bumping; do not guess.
//
// Both Qdrant and AnythingLLM ship via plain HTTPS Helm repos (not
// OCI), so spec.repo + spec.chart + spec.version is the right form for
// k3s helm-controller.
const (
	QdrantChartRepo    = "https://qdrant.github.io/qdrant-helm"
	QdrantChartName    = "qdrant"
	QdrantChartVersion = "1.17.1"

	AnythingLLMChartRepo    = "https://mintplex-labs.github.io/helm-charts/"
	AnythingLLMChartName    = "anythingllm"
	AnythingLLMChartVersion = "1.0.0"
)

// Names and ports of resources rendered into the kipper-ai namespace
// by the RAG bundle.
const (
	// QdrantServiceName is the in-cluster Service rendered by the
	// Qdrant chart. The chart's qdrant.fullname helper collapses
	// release name + chart name when one contains the other, so a
	// release named "qdrant" produces a Service named "qdrant"
	// (verified against templates/_helpers.tpl at qdrant-1.17.1).
	QdrantServiceName = "qdrant"
	// QdrantHTTPPort is the port the Qdrant Service exposes for the
	// REST API. AnythingLLM connects here.
	QdrantHTTPPort = 6333

	// AnythingLLMServiceName follows the same release-equals-chart
	// collapse pattern. Service is rendered as "anythingllm".
	AnythingLLMServiceName = "anythingllm"
	// AnythingLLMServicePort is the container and Service port
	// AnythingLLM serves on. The chart's values.yaml at 1.0.0
	// defaults probes to port 8888 (a chart bug); the actual
	// container only exposes service.port=3001, so we override
	// readinessProbe and livenessProbe to 3001.
	AnythingLLMServicePort = 3001
	// AnythingLLMDeploymentName is the rendered Deployment name. Used
	// by the installer's rollout readiness check.
	AnythingLLMDeploymentName = "anythingllm"

	// AnythingLLMCredentialsSecretName carries the boot-required
	// secrets (JWT_SECRET >= 12 chars, SIG_KEY >= 32 chars,
	// SIG_SALT >= 32 chars) and an optional QDRANT_API_KEY. Each
	// value is referenced from chart values via env: with
	// valueFrom.secretKeyRef.
	AnythingLLMCredentialsSecretName = "anythingllm-credentials"

	// DefaultEmbeddingModel is the Ollama tag pulled for embeddings.
	// nomic-embed-text is Apache 2.0, ~270 MB on disk, ~1 GiB resident
	// in Ollama including the 8K-context KV cache. Verified against
	// ollama.com/library/nomic-embed-text on 2026-05-10.
	DefaultEmbeddingModel = "nomic-embed-text:latest"
)

// componentLabel and componentValueRAG distinguish Phase 2 resources
// from Phase 1 chat resources within the same kipper-ai namespace.
// Used for label-scoped uninstall and for `kubectl get -l` queries.
const (
	componentLabel    = "app.kubernetes.io/component"
	componentValueRAG = "rag"
)

// QdrantConfig parameterizes the Qdrant HelmChart manifest.
type QdrantConfig struct {
	PVCSize       string
	MemoryRequest string
	MemoryLimit   string
	NodeName      string
	StorageClass  string
}

// AnythingLLMCredentials are the four random values AnythingLLM
// requires at boot. Verified against server/.env.example at v1.9.0:
//
//   - JWT_SECRET >= 12 chars: signs session tokens
//   - SIG_KEY    >= 32 chars: file signature key
//   - SIG_SALT   >= 32 chars: file signature salt
//   - AUTH_TOKEN: bootstrap password gating every UI request when
//     AnythingLLM runs behind a public Ingress
//
// AUTH_TOKEN closes the first-visit-admin claim race: AnythingLLM
// creates the first admin account on initial UI visit, so a
// well-known ask.<domain> URL would otherwise let any internet
// scanner claim the instance before the operator does. With
// AUTH_TOKEN set, every request must present the token before any
// page (including the setup wizard) is reachable. The installer
// prints the token after a successful install so the operator can
// log in and create the real admin account, then optionally rotate
// the token by editing the Secret and restarting the pod.
type AnythingLLMCredentials struct {
	JWTSecret string
	SigKey    string
	SigSalt   string
	AuthToken string
}

// AnythingLLMConfig parameterizes the AnythingLLM manifest set: a
// Secret carrying the boot credentials, the HelmChart, and a
// Kipper-owned Ingress.
type AnythingLLMConfig struct {
	Host           string
	NodeName       string
	OllamaModel    string
	EmbeddingModel string
	PVCSize        string
	MemoryRequest  string
	MemoryLimit    string
	Credentials    AnythingLLMCredentials
	StorageClass   string
}

// QdrantManifest returns the YAML for the Qdrant HelmChart resource.
// The chart is reconciled by k3s helm-controller into the kipper-ai
// namespace. Service is exposed cluster-internally only on port 6333. An empty
// StorageClass omits the chart setting, leaving the chart default in effect.
//
// The Qdrant chart renders a StatefulSet (not a Deployment) and
// hardcodes RollingUpdate as the update strategy, with no value to
// override it. With one replica and a single PVC this is functionally
// fine: the StatefulSet rolls one pod at a time anyway.
//
// The chart has no commonLabels helper. To label everything Kipper
// owns, the same label map has to be set under three separate keys:
// top-level additionalLabels (StatefulSet + pods), service.additionalLabels
// (Service), and persistence.additionalLabels (PVC). Setting only the
// top-level value silently leaves Service and PVC unlabelled.
//
// Verified against charts/qdrant/values.yaml at tag qdrant-1.17.1.
func QdrantManifest(cfg QdrantConfig) string {
	return fmt.Sprintf(`apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: qdrant
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: kipper
    app.kubernetes.io/part-of: kipper-ai
    app.kubernetes.io/component: rag
spec:
  repo: %[1]s
  chart: %[2]s
  version: %[3]s
  targetNamespace: %[4]s
  valuesContent: |-
    replicaCount: 1
    config:
      telemetry_disabled: true
    service:
      type: ClusterIP
      additionalLabels:
        app.kubernetes.io/component: rag
        app.kubernetes.io/part-of: kipper-ai
        app.kubernetes.io/managed-by: kipper
    persistence:
      size: %[5]s%[9]s
      additionalLabels:
        app.kubernetes.io/component: rag
        app.kubernetes.io/part-of: kipper-ai
        app.kubernetes.io/managed-by: kipper
    additionalLabels:
      app.kubernetes.io/component: rag
      app.kubernetes.io/part-of: kipper-ai
      app.kubernetes.io/managed-by: kipper
    resources:
      requests:
        memory: %[6]s
      limits:
        memory: %[7]s
    nodeSelector:
      kubernetes.io/hostname: %[8]s
`,
		QdrantChartRepo,    // 1
		QdrantChartName,    // 2
		QdrantChartVersion, // 3
		Namespace,          // 4
		cfg.PVCSize,        // 5
		cfg.MemoryRequest,  // 6
		cfg.MemoryLimit,    // 7
		cfg.NodeName,       // 8
		valuesLine(6, "storageClassName", cfg.StorageClass), // 9
	)
}

// AnythingLLMManifest renders credentials, an Ollama/Qdrant-connected HelmChart,
// and a Kipper-managed TLS Ingress. AUTH_TOKEN protects initial setup. An empty
// StorageClass omits the chart setting, leaving the chart default in effect.
// An empty EmbeddingModel uses DefaultEmbeddingModel.
//
// The strategy value is null to omit the invalid pod spec field rendered by
// chart 1.0.0. InstallRAG sets Recreate on the Deployment after the chart job.
// Probes use /api/ping on port 3001, and cfg determines the PVC size.
// Plain environment variables use config, and credentials use env secretKeyRef
// entries. OLLAMA_BASE_PATH and EMBEDDING_BASE_PATH use the bare origin because
// the application adds its API paths. An empty EmbeddingModel uses
// DefaultEmbeddingModel.
func AnythingLLMManifest(cfg AnythingLLMConfig) string {
	embeddingModel := cfg.EmbeddingModel
	if embeddingModel == "" {
		embeddingModel = DefaultEmbeddingModel
	}
	ollamaURL := fmt.Sprintf("http://ollama.%s.svc.cluster.local:11434", Namespace)
	qdrantURL := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", QdrantServiceName, Namespace, QdrantHTTPPort)
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %[2]s
  namespace: %[1]s
  labels:
    app.kubernetes.io/managed-by: kipper
    app.kubernetes.io/part-of: kipper-ai
    app.kubernetes.io/component: rag
type: Opaque
stringData:
  JWT_SECRET: %[3]q
  SIG_KEY: %[4]q
  SIG_SALT: %[5]q
  AUTH_TOKEN: %[20]q
  QDRANT_API_KEY: ""
---
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: anythingllm
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: kipper
    app.kubernetes.io/part-of: kipper-ai
    app.kubernetes.io/component: rag
spec:
  repo: %[6]s
  chart: %[7]s
  version: %[8]s
  targetNamespace: %[1]s
  valuesContent: |-
    replicaCount: 1
    strategy: null
    service:
      type: ClusterIP
      port: %[9]d
    nodeSelector:
      kubernetes.io/hostname: %[10]s
    resources:
      requests:
        memory: %[11]s
      limits:
        memory: %[12]s
    podLabels:
      app.kubernetes.io/component: rag
      app.kubernetes.io/part-of: kipper-ai
      app.kubernetes.io/managed-by: kipper
    persistentVolume:
      enabled: true
      size: %[13]s%[21]s
      mountPath: /app/server/storage
      # Keeps workspaces and documents when the Helm controller reinstalls a failed release.
      annotations:
        helm.sh/resource-policy: keep
      labels:
        app.kubernetes.io/component: rag
        app.kubernetes.io/part-of: kipper-ai
        app.kubernetes.io/managed-by: kipper
    readinessProbe:
      httpGet:
        path: /api/ping
        port: %[9]d
      initialDelaySeconds: 15
    livenessProbe:
      httpGet:
        path: /api/ping
        port: %[9]d
      initialDelaySeconds: 15
    ingress:
      enabled: false
    config:
      STORAGE_DIR: /app/server/storage
      DISABLE_TELEMETRY: "true"
      LLM_PROVIDER: ollama
      OLLAMA_BASE_PATH: %[14]q
      OLLAMA_MODEL_PREF: %[15]q
      OLLAMA_MODEL_TOKEN_LIMIT: "4096"
      EMBEDDING_ENGINE: ollama
      EMBEDDING_BASE_PATH: %[14]q
      EMBEDDING_MODEL_PREF: %[16]q
      EMBEDDING_MODEL_MAX_CHUNK_LENGTH: "2048"
      VECTOR_DB: qdrant
      QDRANT_ENDPOINT: %[17]q
    env:
      - name: JWT_SECRET
        valueFrom:
          secretKeyRef:
            name: %[2]s
            key: JWT_SECRET
      - name: SIG_KEY
        valueFrom:
          secretKeyRef:
            name: %[2]s
            key: SIG_KEY
      - name: SIG_SALT
        valueFrom:
          secretKeyRef:
            name: %[2]s
            key: SIG_SALT
      - name: QDRANT_API_KEY
        valueFrom:
          secretKeyRef:
            name: %[2]s
            key: QDRANT_API_KEY
      - name: AUTH_TOKEN
        valueFrom:
          secretKeyRef:
            name: %[2]s
            key: AUTH_TOKEN
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: anythingllm
  namespace: %[1]s
  labels:
    app.kubernetes.io/managed-by: kipper
    app.kubernetes.io/part-of: kipper-ai
    app.kubernetes.io/component: rag
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
spec:
  ingressClassName: traefik
  tls:
    - hosts:
        - %[18]q
      secretName: anythingllm-tls
  rules:
    - host: %[18]q
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: %[19]s
                port:
                  number: %[9]d
`,
		Namespace,                        // 1
		AnythingLLMCredentialsSecretName, // 2
		cfg.Credentials.JWTSecret,        // 3
		cfg.Credentials.SigKey,           // 4
		cfg.Credentials.SigSalt,          // 5
		AnythingLLMChartRepo,             // 6
		AnythingLLMChartName,             // 7
		AnythingLLMChartVersion,          // 8
		AnythingLLMServicePort,           // 9
		cfg.NodeName,                     // 10
		cfg.MemoryRequest,                // 11
		cfg.MemoryLimit,                  // 12
		cfg.PVCSize,                      // 13
		ollamaURL,                        // 14
		cfg.OllamaModel,                  // 15
		embeddingModel,                   // 16
		qdrantURL,                        // 17
		cfg.Host,                         // 18
		AnythingLLMServiceName,           // 19
		cfg.Credentials.AuthToken,        // 20
		valuesLine(6, "storageClass", cfg.StorageClass), // 21
	)
}
