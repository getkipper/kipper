import client from './client'
import type { ResourceDetail } from './resources'
import type { App, CreateAppPayload, SecretKeyInfo } from './types'

export async function fetchApps(project: string): Promise<App[]> {
  const { data } = await client.get<App[]>(`/projects/${project}/apps`)
  return data
}

export async function createApp(project: string, payload: CreateAppPayload): Promise<App> {
  const { data } = await client.post<App>(`/projects/${project}/apps`, payload)
  return data
}

export async function deleteApp(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}`)
}

export async function restartApp(project: string, app: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/restart`)
}

export async function stopApp(project: string, app: string, reason: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/stop`, { reason })
}

/**
 * Starts a stopped app with its replica count and autoscaling.
 * @returns the status, and a note when the app will run no pods
 */
export async function startApp(project: string, app: string): Promise<{ status: string; note?: string }> {
  const { data } = await client.post<{ status: string; note?: string }>(`/projects/${project}/apps/${app}/start`)
  return data
}

export async function scaleApp(project: string, app: string, replicas: number): Promise<void> {
  await client.put(`/projects/${project}/apps/${app}/scale`, { replicas })
}

// The Env tab serialises its writes, so one request that neither answers nor
// fails would stop every later edit to that app. These six take part in that
// queue and are bounded for it; the rest of the client is not, because
// `addEnvironment` is given 60 seconds by its own handler and copies resources
// under it.
const envQueueTimeout = { timeout: 30_000 }

export async function fetchEnv(project: string, app: string): Promise<Record<string, string>> {
  const { data } = await client.get<Record<string, string>>(`/projects/${project}/apps/${app}/env`, envQueueTimeout)
  return data
}

/**
 * EnvPreview is what the Env tab shows beyond the raw map: what each template
 * resolves to, where each reference came from, and what an operator may refer
 * to.
 *
 * This is what the next render will produce, not what a running pod holds. The
 * two come apart whenever a source has changed and the reconciler has not
 * republished yet, and the restart banner cannot close that window because it
 * compares the last published environment against the pods, not against the
 * sources this is read from. So the tab says "resolves to" rather than claiming
 * a value is live.
 *
 * Deployer-only. The plain env GET returns the templates as written, which hold
 * no credential; this returns what they resolve to, so a viewer is refused it.
 * Secret-derived substitutions arrive already masked — the server never sends
 * the credential and the console never has one to hide.
 */
export interface EnvPreviewReference {
  name: string
  /** Which kind of source answered: spec.env, secrets, binding, link, runtime. */
  origin?: string
  /** The Secret or Service it came from. */
  source?: string
  resolved: boolean
  /** The value was masked rather than shown. */
  secret: boolean
  /**
   * Names another spec.env entry that is itself a template. Resolution is a
   * single pass, so the inner reference survives into the resolved value.
   */
  transitive: boolean
}

export interface EnvPreviewVariable {
  key: string
  /** The value as written on the CR, references and all. */
  template: string
  /**
   * What the next render will produce, masked. Read it with isTemplate rather
   * than by testing it for content: a template resolving to the empty string is
   * a real result.
   */
  resolved: string
  isTemplate: boolean
  references?: EnvPreviewReference[]
  /** $(NAME) references, which nothing expands and which reach the app as written. */
  shellStyle?: string[]
  /** The source that sets this key too and wins, so the pod never sees this one. */
  shadowedBy?: string
}

export interface EnvPreviewName {
  name: string
  origin: string
  source?: string
  secret: boolean
}

export interface EnvPreviewSnippet {
  service: string
  type: string
  key: string
  value: string
}

export interface EnvPreview {
  variables: EnvPreviewVariable[]
  available: EnvPreviewName[]
  snippets?: EnvPreviewSnippet[]
  /**
   * Bindings whose credentials this app may not read. Their variables are
   * absent from everything above, so a reference to one reads as unresolved.
   * That is what the next render will make of it, and not what pods already
   * running on the last published environment receive.
   */
  refused?: string[]
}

export async function fetchEnvPreview(project: string, app: string): Promise<EnvPreview> {
  const { data } = await client.get<EnvPreview>(`/projects/${project}/apps/${app}/env/preview`)
  return data
}

// AppLink is one dependency this app declares, with the address it currently
// resolves to. The address is derived by the reconciler rather than stored, so
// it comes from the server and is never posted back.
export interface AppLink {
  app: string
  namespace: string
  envVar: string
  url?: string
  // open is whether the link resolves: the target project consents, the target
  // exists and serves a port, and no other link claims its variable.
  open: boolean
  // reason says why a link that does not resolve does not.
  reason?: string
  // injected is whether the address has reached the workload yet. A link can
  // resolve before the pods carrying it have rolled.
  injected: boolean
}

export async function fetchLinks(project: string, app: string): Promise<AppLink[]> {
  const { data } = await client.get<AppLink[]>(`/projects/${project}/apps/${app}/links`)
  return data
}

// Returns what was stored, which is not always what was sent: an address a link
// supersedes is dropped on the way in. Callers should adopt the result rather
// than keep their own copy, or the next edit resends a key the app no longer has.
export async function updateEnv(project: string, app: string, env: Record<string, string>): Promise<Record<string, string>> {
  const { data } = await client.put<Record<string, string>>(`/projects/${project}/apps/${app}/env`, env, envQueueTimeout)
  return data ?? env
}

// fetchEnvRestartPending reports whether the running pods still hold env from
// before the last change. The console shows a "restart to apply" banner when
// this is true, since env is only read at pod startup.
export async function fetchEnvRestartPending(project: string, app: string): Promise<boolean> {
  const { data } = await client.get<{ restartPending: boolean }>(`/projects/${project}/apps/${app}/env/status`)
  return data.restartPending
}

export async function updateImage(project: string, app: string, image: string): Promise<void> {
  await client.put(`/projects/${project}/apps/${app}/image`, { image })
}

export async function fetchEnvConflicts(project: string, app: string): Promise<string[]> {
  const { data } = await client.get<string[]>(`/projects/${project}/apps/${app}/env/conflicts`)
  return data
}

export async function removeEnvConflicts(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}/env/conflicts`)
}

export interface InjectedVar {
  name: string
  service: string
  secret: boolean
  value?: string
}

export async function fetchInjectedEnv(project: string, app: string): Promise<InjectedVar[]> {
  const { data } = await client.get<InjectedVar[]>(`/projects/${project}/apps/${app}/env/injected`)
  return data || []
}

export interface LinkResponse {
  target: string
  app: string
  envVar: string
  url: string
}

export async function linkApp(target: string, app: string, namespace: string, isPublic?: boolean): Promise<LinkResponse> {
  const { data } = await client.post<LinkResponse>('/link', { target, app, namespace, public: isPublic || false }, envQueueTimeout)
  return data
}

export async function unlinkApp(target: string, app: string, namespace: string): Promise<void> {
  await client.post('/unlink', { target, app, namespace }, envQueueTimeout)
}

export async function fetchSecretKeys(project: string, app: string): Promise<SecretKeyInfo[]> {
  const { data } = await client.get<SecretKeyInfo[]>(`/projects/${project}/apps/${app}/secrets`)
  return data || []
}

export async function revealSecret(project: string, app: string, key: string): Promise<string> {
  const { data } = await client.get<{ key: string; value: string }>(`/projects/${project}/apps/${app}/secrets/${key}`)
  return data.value
}

export async function setSecrets(project: string, app: string, secrets: Record<string, string>): Promise<void> {
  await client.put(`/projects/${project}/apps/${app}/secrets`, secrets)
}

export async function deleteSecret(project: string, app: string, key: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}/secrets/${key}`)
}

export interface AppResources {
  memory_limit: string
  memory_request: string
  cpu_limit: string
  cpu_request: string
  // partial_edits permits omitting a whole CPU or memory pair.
  // Older servers require all four values on every PUT.
  memory?: ResourceDetail
  cpu?: ResourceDetail
  partial_edits?: boolean
}

export async function fetchResources(project: string, app: string): Promise<AppResources> {
  const { data } = await client.get<AppResources>(`/projects/${project}/apps/${app}/resources`)
  return data
}

export interface UpdateResourcesPayload {
  memory_request?: string
  memory_limit?: string
  cpu_request?: string
  cpu_limit?: string
}

export async function updateResources(project: string, app: string, resources: UpdateResourcesPayload): Promise<void> {
  await client.put(`/projects/${project}/apps/${app}/resources`, resources)
}

export interface AutoscaleConfig {
  enabled: boolean
  min_replicas: number
  max_replicas: number
  cpu_target: number
  memory_target: number
  current_replicas: number
  current_cpu: string
  current_memory: string
  // APIs that set capacity_api report these fields; null means unavailable.
  capacity_api?: number
  /** The stored desired count, also retained while the app is stopped. */
  replicas?: number | null
  /** The Deployment's desired count. */
  deployment_replicas?: number | null
  running_replicas?: number | null
  ready_replicas?: number | null
  conditions?: AutoscalerCondition[] | null
  last_scale_time?: string | null
  stopped?: boolean | null
  quota_blocked?: boolean | null
  /** The App's AutoscalingReady condition. */
  autoscaling_ready?: AutoscalerCondition | null
  /** The metrics automatic sizing leaves to the autoscaler. */
  tracked?: { cpu: boolean; memory: boolean } | null
  activity?: ScaleActivity[] | null
  activity_partial?: boolean
}

export interface AutoscalerCondition {
  type: string
  status: string
  reason: string
  message: string
}

/** One recent autoscaler event or scale log entry. */
export interface ScaleActivity {
  /** RFC 3339. */
  time: string
  source: string
  type?: string
  reason: string
  message: string
}

export async function fetchAutoscale(project: string, app: string): Promise<AutoscaleConfig> {
  const { data } = await client.get<AutoscaleConfig>(`/projects/${project}/apps/${app}/autoscale`)
  return data
}

/** What an autoscaling save did to the stored replica count. */
export interface AutoscaleSaveResult {
  status: string
  /** The saved count; older APIs may omit it when already disabled. */
  replicas?: number
  /** Set when the count was moved to stay within the bounds. */
  replicas_moved?: { from: number; to: number }
  warning?: string
  note?: string
}

/**
 * The body of PUT /autoscale. Leaving out enabled means true. replicas goes only
 * with enabled false, and only to an API that reports capacity_api.
 */
export interface AutoscaleRequest {
  enabled?: boolean
  replicas?: number
  min_replicas?: number
  max_replicas?: number
  cpu_target: number
  memory_target: number
}

export async function setAutoscale(project: string, app: string, config: AutoscaleRequest): Promise<AutoscaleSaveResult> {
  const { data } = await client.put<AutoscaleSaveResult>(`/projects/${project}/apps/${app}/autoscale`, config)
  return data
}

export async function disableAutoscale(project: string, app: string): Promise<AutoscaleSaveResult> {
  const { data } = await client.delete<AutoscaleSaveResult>(`/projects/${project}/apps/${app}/autoscale`)
  return data
}

export interface ResourceRecommendation {
  active: boolean
  message?: string
  recommended_profile?: string
  since?: string
}

export async function fetchRecommendation(project: string, app: string): Promise<ResourceRecommendation> {
  const { data } = await client.get<ResourceRecommendation>(`/projects/${project}/apps/${app}/recommendation`)
  return data
}

export async function dismissRecommendation(project: string, app: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/recommendation/dismiss`)
}

export async function applyRecommendation(project: string, app: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/recommendation/apply`)
}

export interface GitSource {
  configured: boolean
  url?: string
  branch?: string
  dockerfile_path?: string
  context?: string
  has_token: boolean
}

export interface UpdateGitSourcePayload {
  // Partial update — empty fields are not applied server-side. Pass
  // `token` only when rotating the PAT.
  url?: string
  branch?: string
  dockerfile_path?: string
  context?: string
  token?: string
}

export async function fetchGitSource(project: string, app: string): Promise<GitSource> {
  const { data } = await client.get<GitSource>(`/projects/${project}/apps/${app}/git`)
  return data
}

export async function updateGitSource(project: string, app: string, payload: UpdateGitSourcePayload): Promise<GitSource> {
  const { data } = await client.put<GitSource>(`/projects/${project}/apps/${app}/git`, payload)
  return data
}

export async function deleteGitSource(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}/git`)
}

export interface BuildStatus {
  git_configured: boolean
  git_url?: string
  git_branch?: string
  credentials_secret?: string
  phase: string
  commit?: string
  startedAt?: string
  completedAt?: string
  message?: string
  registry_valid?: boolean
  git_credential_valid?: boolean
}

export async function fetchBuildStatus(project: string, app: string): Promise<BuildStatus> {
  const { data } = await client.get<BuildStatus>(`/projects/${project}/apps/${app}/build/status`)
  return data
}

export async function triggerRebuild(project: string, app: string, commit?: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/rebuild`, commit ? { commit } : {})
}

export async function cancelBuild(project: string, app: string): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/build/cancel`)
}

export async function streamBuildLogs(
  project: string,
  app: string,
  onChunk: (text: string) => void,
  signal: AbortSignal,
): Promise<void> {
  const token = localStorage.getItem('kipper_token')
  const baseURL = client.defaults.baseURL || ''

  const response = await fetch(`${baseURL}/projects/${project}/apps/${app}/build/logs`, {
    headers: { Authorization: `Bearer ${token}` },
    signal,
  })

  if (!response.ok) {
    const body = await response.text().catch(() => '')
    throw new Error(body || `HTTP ${response.status}`)
  }

  const reader = response.body?.getReader()
  if (!reader) {
    throw new Error('streaming not supported')
  }

  const decoder = new TextDecoder()
  let buffer = ''

  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    buffer += decoder.decode(value, { stream: true })
    const lines = buffer.split('\n')
    buffer = lines.pop() || ''
    for (const line of lines) {
      onChunk(line)
    }
  }
  if (buffer.length > 0) {
    onChunk(buffer)
  }
}

export interface LogEntry {
  timestamp: string
  line: string
  pod: string
}

export async function fetchLogs(
  project: string,
  app: string,
  opts?: { search?: string; since?: string; limit?: number }
): Promise<LogEntry[]> {
  const params = new URLSearchParams()
  if (opts?.search) params.set('search', opts.search)
  if (opts?.since) params.set('since', opts.since)
  if (opts?.limit) params.set('limit', String(opts.limit))
  const query = params.toString() ? `?${params.toString()}` : ''
  const { data } = await client.get<LogEntry[]>(`/projects/${project}/apps/${app}/logs${query}`)
  return data || []
}

export interface AppRouteHealth {
  ingress_ready: boolean
  tls_ready: boolean
  message: string
  unpublished?: boolean
}

export interface AppRoute {
  host: string
  path: string
  redirect_from: string[] | null
  url: string
  enabled: boolean
  health: AppRouteHealth
}

export async function fetchRoute(project: string, app: string): Promise<AppRoute> {
  const { data } = await client.get<AppRoute>(`/projects/${project}/apps/${app}/route`)
  return data
}

export async function setRoute(
  project: string,
  app: string,
  route: { host?: string; path?: string; redirect_from?: string[] },
): Promise<AppRoute> {
  const { data } = await client.put<AppRoute>(`/projects/${project}/apps/${app}/route`, route)
  return data
}

export async function deleteRoute(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}/route`)
}

/**
 * DNS check outcomes. `ok` means every resolved address matches an ingress IPv4
 * address, `extra` means only some match, and `mismatch` means none match.
 * `unresolved` means the lookup failed or returned no addresses. `gateway`
 * identifies shared kipper.run routing, `wildcard` assumes cluster wildcard
 * coverage, and `disabled` means no public route hostname is configured.
 */
export type RouteDnsStatus = 'ok' | 'mismatch' | 'extra' | 'unresolved' | 'gateway' | 'wildcard' | 'disabled'

export interface RouteDnsStatusResponse {
  hostname: string
  status: RouteDnsStatus
  message: string
  expected_ips: string[] | null
  resolved_ips: string[] | null
}

/**
 * Fetches route DNS status. Gateway routes skip DNS lookup. Cluster wildcard
 * coverage is assumed unless `opts.verify` is true. Address lists are null
 * when lookup is skipped, and resolved addresses may be null if lookup fails.
 * Rejects on request failure, including when ingress IPv4 addresses are unavailable.
 */
export async function fetchRouteDnsStatus(
  project: string,
  app: string,
  opts?: { verify?: boolean },
): Promise<RouteDnsStatusResponse> {
  const query = opts?.verify ? '?verify=true' : ''
  const { data } = await client.get<RouteDnsStatusResponse>(`/projects/${project}/apps/${app}/route/dns-status${query}`)
  return data
}

/**
 * Route settings for an app. Internal paths block case-sensitive prefixes.
 * Public paths allow exact matches through those blocks. Only no_auth_paths
 * bypass basic auth and the API key check. The read-only api_key_gate_pending
 * flag means the route may still accept requests without a required key.
 */
export interface AppSettings {
  security_headers: boolean
  instance_header: boolean
  rate_limit: number
  require_api_key?: boolean
  csp_allowlist: string[]
  redirects: Array<{ source: string; target: string; permanent: boolean }>
  basic_auth: boolean
  internal_paths?: string[]
  public_paths?: string[]
  no_auth_paths?: string[]
  app_uid?: string
  route_address?: string
  path_lists_before?: { require_api_key: boolean; internal_paths: string[]; public_paths: string[]; no_auth_paths: string[] }
  api_key_gate_pending?: boolean
}

/**
 * Returns the app's settings or defaults if it has no route. A missing app yields HTTP 404.
 * The returned `route_address` combines the configured host and path, with "/" as the default path.
 * It contains only the path for a derived host and is empty when there is no route.
 */
export async function fetchSettings(project: string, app: string): Promise<AppSettings> {
  const { data } = await client.get<AppSettings>(`/projects/${project}/apps/${app}/settings`)
  return data
}

/**
 * Saves route settings and returns the resulting access policy. Omitted path
 * lists and API key requirements keep their stored values. Basic auth changes
 * use separate endpoints.
 *
 * Send the original lists in `path_lists_before` to merge additions and removals
 * with concurrent edits. Otherwise, each supplied list replaces the stored list.
 * If `require_api_key` matches the snapshot, the API keeps the current stored value.
 * The response omits the snapshot. The API returns HTTP 409 if the route is missing
 * or if the supplied `app_uid` or `route_address` differs from its current value.
 */
export async function updateSettings(project: string, app: string, settings: AppSettings): Promise<AppSettings> {
  const { data } = await client.put<AppSettings>(`/projects/${project}/apps/${app}/settings`, settings)
  return data
}

/** Readiness modes. Use auto for inference and none to disable readiness checks. */
export type HealthCheckType = 'auto' | 'http' | 'tcp' | 'none'

/**
 * Readiness settings and an independent liveness path on the app port.
 * The startup timeout also sets the time to pass the first liveness check,
 * with a minimum of 300 seconds.
 */
export interface HealthCheck {
  type: HealthCheckType
  path?: string
  port?: number
  startup_timeout_seconds?: number
  timeout_seconds?: number
  liveness_path?: string
}

/** The readiness check for new pods and how Kipper selected it. */
export interface HealthCheckStatus {
  type: 'http' | 'tcp' | 'none'
  port?: number
  path?: string
  source: 'declared' | 'applying' | 'inferred' | 'pending' | 'building'
}

/**
 * Returns the saved settings and the observed readiness check. Readiness
 * defaults to auto, and status is null until the controller reports it.
 */
export async function fetchHealthCheck(project: string, app: string): Promise<{ health: HealthCheck; status: HealthCheckStatus | null }> {
  const { data } = await client.get<{ health: HealthCheck; status: HealthCheckStatus | null }>(`/projects/${project}/apps/${app}/health-check`)
  return data
}

/**
 * Replaces readiness settings. Omit liveness_path to keep the current check
 * or send an empty string to remove it. Probe changes trigger a rollout.
 * The request can fail after saving if the cluster discards a check.
 */
export async function updateHealthCheck(project: string, app: string, health: HealthCheck): Promise<void> {
  await client.put(`/projects/${project}/apps/${app}/health-check`, health)
}

export interface BasicAuthStatus {
  enabled: boolean
  users: string[]
  problem?: string
}

/**
 * Returns the auth setting and stored users, including users retained while auth is off.
 * An unsupported Secret format returns an empty user list and a problem message.
 * A missing app returns auth disabled and an empty list. Other read failures reject.
 */
export async function fetchBasicAuth(project: string, app: string): Promise<BasicAuthStatus> {
  const { data } = await client.get<BasicAuthStatus>(`/projects/${project}/apps/${encodeURIComponent(app)}/basic-auth`)
  return data
}

/**
 * Saves a user with a hashed password, then enables basic auth.
 * Rejects invalid credentials and unsupported Secret formats. If enabling auth
 * fails after saving, the user remains saved and the request rejects.
 */
export async function setBasicAuthUser(project: string, app: string, username: string, password: string): Promise<void> {
  await client.put(`/projects/${project}/apps/${encodeURIComponent(app)}/basic-auth`, { username, password })
}

/**
 * Disables basic auth, then deletes all stored users.
 * Rejects on failure. If deletion fails, auth stays off and the users remain.
 */
export async function deleteBasicAuth(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${encodeURIComponent(app)}/basic-auth`)
}

/**
 * Removes a user while preserving the auth setting. With auth enabled, removing
 * the last user locks the route until a user is added or auth is disabled.
 * Rejects missing users, unsupported Secret formats, and failed writes.
 */
export async function deleteBasicAuthUser(project: string, app: string, username: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${encodeURIComponent(app)}/basic-auth/${encodeURIComponent(username)}`)
}

export interface DeployEntry {
  revision: number
  image: string
  commit: string
  trigger: string
  timestamp: string
}

export async function fetchDeployHistory(project: string, app: string): Promise<DeployEntry[]> {
  const { data } = await client.get<DeployEntry[]>(`/projects/${project}/apps/${app}/history`)
  return data
}

export async function rollbackApp(project: string, app: string, revision?: number): Promise<void> {
  await client.post(`/projects/${project}/apps/${app}/rollback`, { revision: revision || 0 })
}

export async function fetchPods(project: string, app: string): Promise<string[]> {
  const { data } = await client.get<{ pods: string[] }>(`/projects/${project}/apps/${app}/pods`)
  return data.pods
}

export interface ContainerTermination {
  reason?: string
  exit_code: number
  message?: string
  finished_at?: string
}

export interface ContainerHealth {
  name: string
  ready: boolean
  restarts: number
  state: 'running' | 'waiting' | 'terminated' | 'unknown'
  reason?: string
  message?: string
  exit_code?: number
  last_termination?: ContainerTermination
  log?: string
}

export interface PodHealth {
  name: string
  phase: string
  // The scheduler's explanation when a pod has not been scheduled.
  message?: string
  init_containers: ContainerHealth[]
  containers: ContainerHealth[]
}

export async function fetchAppHealth(project: string, app: string): Promise<PodHealth[]> {
  const { data } = await client.get<{ pods: PodHealth[] }>(`/projects/${project}/apps/${app}/health`)
  return data.pods
}

export interface WebhookConfig {
  enabled: boolean
  token?: string
}

export async function fetchWebhookConfig(project: string, app: string): Promise<WebhookConfig> {
  const { data } = await client.get<WebhookConfig>(`/projects/${project}/apps/${app}/webhook`)
  return data
}

export async function generateWebhookToken(project: string, app: string): Promise<{ token: string }> {
  const { data } = await client.post<{ token: string }>(`/projects/${project}/apps/${app}/webhook`)
  return data
}

export async function deleteWebhook(project: string, app: string): Promise<void> {
  await client.delete(`/projects/${project}/apps/${app}/webhook`)
}
