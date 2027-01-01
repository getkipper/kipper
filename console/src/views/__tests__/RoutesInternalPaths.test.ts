// @vitest-environment happy-dom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'

import Routes from '../Routes.vue'
import * as appsApi from '@/api/apps'
import * as routesApi from '@/api/routes'
import { useAuthStore } from '@/stores/auth'
import { useProjectsStore } from '@/stores/projects'

vi.mock('@/api/client', () => ({
  default: {
    get: vi.fn().mockResolvedValue({ data: {} }),
    put: vi.fn().mockResolvedValue({ data: {} }),
    post: vi.fn().mockResolvedValue({ data: {} }),
    delete: vi.fn().mockResolvedValue({ data: {} }),
  },
}))
vi.mock('@/api/apps')
vi.mock('@/api/routes')

const HEALTH = { ingress_ready: true, tls_ready: true, message: '' }

function group(routeGuard: boolean, refused: string[], publicPaths: string[] = [], refusalReady = true, closed = false) {
  return {
    name: 'shop-webapp-test',
    namespace: 'shop-test',
    host: 'shop-webapp-test.example.com',
    tls: true,
    project: 'shop',
    environment: 'test',
    health: HEALTH,
    route_guard: routeGuard,
    routes: [{
      path: '/domains-api/',
      service: 'domain-service',
      app: 'domain-service',
      port: 8080,
      health: HEALTH,
      refused_paths: refused,
      public_paths: publicPaths,
      refusal_ready: refusalReady,
      closed,
    }],
  }
}

async function mountRoutes(g: ReturnType<typeof group>, admin = false) {
  setActivePinia(createPinia())
  if (admin) useAuthStore().role = 'admin'
  useProjectsStore().globalNamespace = 'shop-test'
  vi.mocked(routesApi.fetchRoutes).mockResolvedValue([g] as never)
  vi.mocked(appsApi.fetchApps).mockResolvedValue([] as never)
  const wrapper = mount(Routes, { attachTo: document.body, global: { stubs: { RouterLink: true } } })
  await flushPromises()
  return wrapper
}

describe('what a route publishes', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    document.body.innerHTML = ''
  })

  it('lists the refused prefixes next to the path they sit under', async () => {
    await mountRoutes(group(true, ['/domains-api/actuator', '/domains-api/.env']))

    const html = document.body.innerHTML
    expect(html).toContain('route-refused-paths')
    expect(html).toContain('/domains-api/actuator')
    expect(html).toContain('/domains-api/.env')
  })

  it('names the paths an opt-out put back into service', async () => {
    await mountRoutes(group(true, ['/domains-api/actuator'], ['/domains-api/actuator/prometheus']))

    expect(document.body.innerHTML).toContain('route-public-paths')
    expect(document.body.innerHTML).toContain('/domains-api/actuator/prometheus')
  })

  it('separates a refusal that is in place from one that is still pending', async () => {
    await mountRoutes(group(true, ['/domains-api/actuator'], [], false))
    expect(document.body.innerHTML).toContain('route-refusal-pending')

    document.body.innerHTML = ''
    await mountRoutes(group(true, ['/domains-api/actuator']))
    expect(document.body.innerHTML).not.toContain('route-refusal-pending')
  })

  it('says the whole prefix is published when nothing is refused', async () => {
    await mountRoutes(group(false, []))

    const html = document.body.innerHTML
    expect(html).toContain('route-publishes-everything')
    expect(html).not.toContain('route-refused-paths')
  })

  it('says a closed route publishes only its public paths', async () => {
    await mountRoutes(group(false, [], ['/domains-api/webhooks/stripe'], true, true))

    const html = document.body.innerHTML
    expect(html).toContain('route-closed')
    expect(html).toContain('/domains-api/webhooks/stripe')
    expect(html).not.toContain('route-publishes-everything')
  })

  it('says a closed route without public paths publishes nothing', async () => {
    await mountRoutes(group(false, [], [], true, true))

    expect(document.body.innerHTML).toContain('route-closed-empty')
  })

  it('separates paths without authentication from those behind it', async () => {
    const g = group(false, [], ['/domains-api/health'])
    Object.assign(g.routes[0], {
      basic_auth: true,
      require_api_key: true,
      no_auth_paths: [
        { path: '/domains-api/hook', state: 'open' },
        { path: '/domains-api/late', state: 'pending' },
        { path: '/domains-api/old', state: 'closing' },
      ],
    })
    await mountRoutes(g)

    const text = (id: string) => Array.from(document.body.querySelector(`[data-testid="${id}"]`)!.children).map(e => e.textContent?.trim()).join(' ')
    expect(text('route-public-paths')).toContain('Published behind basic auth and an API key: /domains-api/health')
    expect(text('route-no-auth-paths')).toContain('Without authentication: /domains-api/hook /domains-api/late (not open yet) /domains-api/old (still open, removal pending)')
  })

  it('does not call a closed route empty while a path without authentication is configured', async () => {
    const g = group(false, [], [], true, true)
    Object.assign(g.routes[0], { no_auth_paths: [{ path: '/domains-api/hook', state: 'open' }] })
    await mountRoutes(g)

    expect(document.body.innerHTML).not.toContain('route-closed-empty')
    expect(document.body.innerHTML).toContain('/domains-api/hook')
  })

  it('labels a host whose routes publish nothing instead of showing it as provisioning', async () => {
    const g = group(false, [], [], true, true)
    g.health = { ingress_ready: false, tls_ready: false, message: 'closed', unpublished: true } as never
    await mountRoutes(g)

    expect(document.body.textContent).toContain('Nothing published')
    expect(document.body.textContent).not.toContain('Provisioning')
  })

  it('gives the reason for a refused route beside a healthy one on the same host', async () => {
    const g = group(false, [])
    g.routes.push({ ...g.routes[0]!, app: 'blue-api', path: '/api', health: { ingress_ready: false, tls_ready: false, message: 'This name conflicts.', unpublished: true } as never })
    await mountRoutes(g)

    expect(document.body.textContent).toContain('This name conflicts.')
    expect(document.body.textContent).toContain('under /domains-api/ is published')
    expect(document.body.textContent).not.toContain('under /api is published')
  })

  it.each([['an open', false], ['a closed', true]])('does not call the public paths of %s refused route published', async (_kind, closed) => {
    const g = group(true, ['/private'], ['/private/status'], true, closed)
    g.routes[0]!.health = { ingress_ready: false, tls_ready: false, message: 'This name conflicts.', unpublished: true } as never
    await mountRoutes(g)

    expect(document.body.textContent).toContain('Not published. This name conflicts.')
    expect(document.body.innerHTML).not.toContain('route-public-paths')
    expect(document.body.innerHTML).not.toContain('route-closed')
  })
})

it('says when paths without authentication could not be checked', async () => {
  document.body.innerHTML = ''
  await mountRoutes(group(true, [], ['/hook'], false, true))
  expect(document.body.innerHTML).not.toContain('route-no-auth-unread')

  document.body.innerHTML = ''
  const g = group(true, [], ['/hook'], false, true)
  Object.assign(g.routes[0]!, { basic_auth: true, no_auth_paths: null, no_auth_unread: true })
  await mountRoutes(g)
  expect(document.body.innerHTML).toContain('route-no-auth-unread')
})

describe('a path that outlives its route', () => {
  const leftover = {
    path: '/', service: 'web', app: 'web', port: 8080, health: HEALTH, refused_paths: [], public_paths: [],
    refusal_ready: false, closed: true, leftover: true, no_auth_paths: [{ path: '/hook', state: 'closing' }],
  }

  beforeEach(() => {
    vi.clearAllMocks()
    document.body.innerHTML = ''
  })

  it('is shown but left out of a group edit', async () => {
    const g = group(true, [])
    g.routes.push(leftover)
    const wrapper = await mountRoutes(g, true)
    expect(document.body.textContent).toContain('no longer has a route on this host')
    expect(document.body.textContent).toContain('(still open, removal pending)')

    await wrapper.find('[title="Edit"]').trigger('click')
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text() === 'Update route group')!.trigger('click')
    await flushPromises()
    expect(routesApi.updateRouteGroup).toHaveBeenCalledWith('shop-test', {
      host: 'shop-webapp-test.example.com', mappings: [{ path: '/domains-api/', app: 'domain-service' }],
    })
  })

  it('cannot be edited or deleted on its own', async () => {
    const wrapper = await mountRoutes({ ...group(true, []), routes: [leftover] }, true)
    expect(document.body.textContent).toContain('/hook')
    expect(wrapper.find('[title="Edit"]').exists()).toBe(false)
    expect(wrapper.find('[title="Delete route group"]').exists()).toBe(false)
  })
})
