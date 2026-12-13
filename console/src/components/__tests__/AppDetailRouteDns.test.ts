// @vitest-environment happy-dom
import { capabilitiesForRole } from '@/utils/testCapabilities'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'

import AppDetail from '../AppDetail.vue'
import * as appsApi from '@/api/apps'
import * as projectsApi from '@/api/projects'
import { useAuthStore } from '@/stores/auth'
import { useProjectsStore } from '@/stores/projects'
import type { App } from '@/api/types'
import type { Project } from '@/api/projects'

vi.mock('@/api/client', () => ({
  default: {
    get: vi.fn().mockResolvedValue({ data: {} }),
    put: vi.fn().mockResolvedValue({ data: {} }),
    post: vi.fn().mockResolvedValue({ data: {} }),
    delete: vi.fn().mockResolvedValue({ data: {} }),
  },
}))
vi.mock('@/api/apps')
vi.mock('@/api/services')
vi.mock('@/api/database')
vi.mock('@/api/files')
vi.mock('@/api/mode')
vi.mock('@/api/projects', async importOriginal => ({
  ...(await importOriginal<typeof projectsApi>()),
  fetchProjects: vi.fn(),
}))

const app: App = { name: 'docs', status: 'running', image: 'docs:1', replicas: 1, ready: 1 }

beforeEach(() => {
  document.body.innerHTML = ''
  vi.mocked(appsApi.fetchLogs).mockResolvedValue([])
  vi.mocked(appsApi.fetchAppHealth).mockResolvedValue([])
  vi.mocked(appsApi.fetchApps).mockResolvedValue([app])
  vi.mocked(appsApi.fetchSettings).mockResolvedValue({ basic_auth: true } as Awaited<ReturnType<typeof appsApi.fetchSettings>>)
  vi.mocked(appsApi.fetchRoute).mockResolvedValue({ enabled: true, host: 'docs.example.com', path: '/', url: 'https://docs.example.com/' } as Awaited<ReturnType<typeof appsApi.fetchRoute>>)
})

async function openSettings() {
  setActivePinia(createPinia())
  useAuthStore().role = 'admin'
  useProjectsStore().projects = [{
    name: 'shop', role: 'owner', capabilities: capabilitiesForRole('owner'), env_limit: 3,
    environments: [{ name: 'test', namespace: 'shop-test', apps: [], status: 'active', order: '0', owned: true }],
  } as Project]
  mount(AppDetail, {
    props: { appName: 'docs', namespace: 'shop-test' },
    attachTo: document.body,
    global: { stubs: { RouterLink: true } },
  })
  await flushPromises()
  const tab = Array.from(document.body.querySelectorAll('button')).find(b => b.textContent?.trim() === 'Settings')
  tab!.click()
  await flushPromises()
}

const MESSAGE = 'docs.example.com resolves to this cluster and also to 192.0.2.80, 2001:db8::14. Browsers and Let\'s Encrypt may connect to any resolved address. At your DNS provider, delete the A or AAAA records pointing to the extra addresses listed above.'

const dnsCallout = () => Array.from(document.body.querySelectorAll('div.rounded-lg.border')).filter(el => el.textContent?.includes(MESSAGE)).pop() as HTMLElement | undefined

describe('AppDetail route DNS check', () => {
  it('warns when the hostname also resolves to addresses outside the cluster', async () => {
    vi.mocked(appsApi.fetchRouteDnsStatus).mockResolvedValue({
      hostname: 'docs.example.com',
      status: 'extra',
      message: MESSAGE,
      expected_ips: ['203.0.113.42'],
      resolved_ips: ['203.0.113.42', '192.0.2.80', '2001:db8::14'],
    })

    await openSettings()

    const callout = dnsCallout()
    expect(callout, 'the DNS callout shows the message').toBeTruthy()
    expect(callout!.className).toContain('bg-amber-50')
    expect(callout!.textContent).toContain('Point your A record to:203.0.113.42')
    expect(callout!.textContent).toContain('Currently resolves to:203.0.113.42, 192.0.2.80, 2001:db8::14')
  })
})
