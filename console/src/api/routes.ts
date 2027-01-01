import client from './client'

export interface RouteHealth {
  ingress_ready: boolean
  tls_ready: boolean
  message: string
  unpublished?: boolean
}

/**
 * A configured or live authentication exception. Pending paths await publication.
 * Closing paths still appear in the Ingress after removal from the configuration.
 * The state is unknown if the Ingress read failed.
 */
export interface NoAuthPath {
  path: string
  state: 'open' | 'pending' | 'closing' | 'unknown'
}

/**
 * A route mapping or a read-only leftover entry for paths still served after
 * route removal. If no_auth_unread is true, the list of paths that bypass
 * authentication may be incomplete.
 */
export interface RouteEntry {
  path: string
  service: string
  port: number
  app: string
  health: RouteHealth
  refused_paths: string[]
  public_paths: string[]
  no_auth_paths?: NoAuthPath[] | null
  basic_auth?: boolean
  require_api_key?: boolean
  closed?: boolean
  leftover?: boolean
  no_auth_unread?: boolean
  refusal_ready: boolean
}

export interface RouteGroup {
  name: string
  namespace: string
  host: string
  tls: boolean
  project: string
  environment: string
  routes: RouteEntry[]
  health: RouteHealth
  route_guard: boolean
}

/** Lists accessible routes by namespace and host, with the root path first in each group. */
export async function fetchRoutes(): Promise<RouteGroup[]> {
  const { data } = await client.get<RouteGroup[]>('/routes')
  return data
}

export interface PathMapping {
  path: string
  app: string
}

export interface RouteGroupPayload {
  host?: string
  mappings: PathMapping[]
}

export interface RouteGroupResponse {
  host: string
  url: string
  mappings: PathMapping[]
}

export async function createRouteGroup(project: string, payload: RouteGroupPayload): Promise<RouteGroupResponse> {
  const { data } = await client.post<RouteGroupResponse>(`/projects/${project}/route-groups`, payload)
  return data
}

export async function updateRouteGroup(project: string, payload: RouteGroupPayload): Promise<RouteGroupResponse> {
  const { data } = await client.put<RouteGroupResponse>(`/projects/${project}/route-groups`, payload)
  return data
}

export async function deleteRouteGroup(project: string, host: string): Promise<void> {
  await client.delete(`/projects/${project}/route-groups/${encodeURIComponent(host)}`)
}
