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
import { useToast } from '@/composables/useToast'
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

const byTestId = (id: string) => document.body.querySelector(`[data-testid="${id}"]`)
const removeAllButton = () => Array.from(document.body.querySelectorAll('button')).find(b => b.textContent?.trim() === 'Remove all')

describe('AppDetail basic auth notices', () => {
  it('says the route refuses every visitor when basic auth is on with no users', async () => {
    vi.mocked(appsApi.fetchBasicAuth).mockResolvedValue({ enabled: true, users: [] })
    await openSettings()

    expect(byTestId('basic-auth-no-users')).not.toBeNull()
    expect(byTestId('basic-auth-read-failed')).toBeNull()
  })

  it('never shows a failed read as an empty, locked list', async () => {
    vi.mocked(appsApi.fetchBasicAuth).mockRejectedValue(new Error('500'))
    await openSettings()

    expect(byTestId('basic-auth-read-failed')).not.toBeNull()
    expect(byTestId('basic-auth-no-users')).toBeNull()
  })

  it('names a Secret Kipper does not edit and still offers Remove all', async () => {
    vi.mocked(appsApi.fetchSettings).mockResolvedValue({ basic_auth: false } as Awaited<ReturnType<typeof appsApi.fetchSettings>>)
    vi.mocked(appsApi.fetchBasicAuth).mockResolvedValue({ enabled: false, users: [], problem: 'a Secret shape Kipper does not edit: secret docs-basic-auth has type kubernetes.io/basic-auth' })
    await openSettings()

    expect(byTestId('basic-auth-problem')?.textContent).toContain('kubernetes.io/basic-auth')
    expect(removeAllButton()).toBeDefined()
  })

  it('reloads the state the server reports after a failed Remove all and shows its message', async () => {
    vi.mocked(appsApi.fetchBasicAuth)
      .mockResolvedValueOnce({ enabled: true, users: ['ana', 'ben'] })
      .mockResolvedValue({ enabled: false, users: ['ana'] })
    vi.mocked(appsApi.deleteBasicAuth).mockRejectedValue({ response: { data: { error: 'basic auth is off, but its stored users could not be deleted' } } })
    useToast().toasts.value.splice(0)
    await openSettings()

    removeAllButton()!.click()
    await flushPromises()

    expect(document.body.textContent).not.toContain('ben')
    expect(useToast().toasts.value.map(t => t.message)).toContain('basic auth is off, but its stored users could not be deleted')
    expect(byTestId('basic-auth-stored-users')).not.toBeNull()
    expect(removeAllButton()).toBeDefined()
  })
})
