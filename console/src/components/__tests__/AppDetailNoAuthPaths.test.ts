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
  useToast().toasts.value.splice(0)
  vi.mocked(appsApi.fetchLogs).mockResolvedValue([])
  vi.mocked(appsApi.fetchAppHealth).mockResolvedValue([])
  vi.mocked(appsApi.fetchApps).mockResolvedValue([app])
  vi.mocked(appsApi.updateSettings).mockReset().mockImplementation(async (_project, _app, settings) => ({ ...stored, ...settings }))
  vi.mocked(appsApi.fetchBasicAuth).mockResolvedValue({ enabled: true, users: ['ana'] })
  vi.mocked(appsApi.fetchRoute).mockResolvedValue({ enabled: true, host: 'docs.example.com', path: '/', url: 'https://docs.example.com/' } as Awaited<ReturnType<typeof appsApi.fetchRoute>>)
})

type Settings = Awaited<ReturnType<typeof appsApi.fetchSettings>>

const stored = {
  security_headers: true, instance_header: true, rate_limit: 0, require_api_key: false, csp_allowlist: [], redirects: [],
  basic_auth: true, internal_paths: ['/admin'], public_paths: ['/health'], no_auth_paths: ['/hook'],
}

async function openSettings(settings: Partial<Settings> = stored) {
  vi.mocked(appsApi.fetchSettings).mockResolvedValue(settings as Settings)
  await openSettingsTab()
}

async function openSettingsTab() {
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

const field = (id: string) => document.body.querySelector<HTMLInputElement>(`[data-testid="${id}"]`)!

async function type(id: string, value: string) {
  field(id).value = value
  field(id).dispatchEvent(new Event('input'))
  await flushPromises()
}

async function save() {
  // Both buttons can say "Saved", and the route button comes first.
  Array.from(document.body.querySelectorAll('button')).filter(b => ['Save settings', 'Saved'].includes(b.textContent!.trim())).pop()!.click()
  await flushPromises()
}

const sent = () => vi.mocked(appsApi.updateSettings).mock.lastCall![2]

describe('AppDetail paths without authentication', () => {
  it('shows the stored paths and sends edited ones', async () => {
    await openSettings()
    expect(field('app-no-auth-paths').value).toBe('/hook')

    await type('app-no-auth-paths', '/hook, /billing/webhook')
    await save()
    expect(sent().no_auth_paths).toEqual(['/hook', '/billing/webhook'])

    await type('app-no-auth-paths', '')
    await save()
    expect(sent().no_auth_paths).toEqual([])
  })

  it('leaves out access settings that this tab did not change', async () => {
    await openSettings()
    await save()

    for (const key of ['no_auth_paths', 'internal_paths', 'public_paths']) {
      expect(sent()).not.toHaveProperty(key)
    }
  })

  it('always sends the API key switch with the value it started from', async () => {
    await openSettings({ ...stored, require_api_key: true })
    await save()

    expect(sent().require_api_key).toBe(true)
    expect(sent().path_lists_before!.require_api_key).toBe(true)
  })

  it('leaves an edit out again once it is saved', async () => {
    await openSettings()
    await type('app-no-auth-paths', '/other')
    await save()
    await save()
    expect(sent()).not.toHaveProperty('no_auth_paths')
  })

  it('sends the lists it started from and then shows what the API stored', async () => {
    await openSettings()
    vi.mocked(appsApi.updateSettings).mockResolvedValue({ ...stored, no_auth_paths: ['/added-elsewhere', '/new'] } as Settings)
    await type('app-no-auth-paths', '/new/')
    await save()

    expect(sent().path_lists_before).toMatchObject({ no_auth_paths: ['/hook'], public_paths: ['/health'], internal_paths: ['/admin'] })
    expect(sent().no_auth_paths).toEqual(['/new/'])
    expect(field('app-no-auth-paths').value).toBe('/added-elsewhere, /new')

    await type('app-no-auth-paths', '/added-elsewhere')
    await save()
    expect(sent().path_lists_before!.no_auth_paths).toEqual(['/added-elsewhere', '/new'])
  })

  it('names the app and route it read, so another one is left alone', async () => {
    await openSettings({ ...stored, app_uid: 'uid-1', route_address: 'docs.example.com/' })
    await type('app-no-auth-paths', '/new')
    await save()
    expect(sent().app_uid).toBe('uid-1')
    expect(sent().route_address).toBe('docs.example.com/')
  })

  it.each([
    ['moving', 'docs.example.com/'],
    ['creating', ''],
  ])('names the saved route after %s it', async (_change, address) => {
    await openSettings({ ...stored, route_address: address })
    vi.mocked(appsApi.setRoute).mockResolvedValue({ enabled: true, host: 'new.example.com', path: '/v2', url: 'https://new.example.com/v2', redirect_from: null } as Awaited<ReturnType<typeof appsApi.setRoute>>)
    await type('app-no-auth-paths', '/new')
    Array.from(document.body.querySelectorAll('button')).find(b => b.textContent!.trim() === 'Save route')!.click()
    await flushPromises()
    await save()

    expect(sent().route_address).toBe('new.example.com/v2')
    expect(sent().no_auth_paths).toEqual(['/new'])
  })

  it('says that it saw no route when the app had none', async () => {
    await openSettings({ ...stored, route_address: '' })
    await save()
    expect(sent().route_address).toBe('')
  })

  it('drops the settings of a route that was just removed', async () => {
    await openSettings({ ...stored, require_api_key: true })
    vi.mocked(appsApi.fetchSettings).mockResolvedValue({ ...stored, internal_paths: [], public_paths: [], no_auth_paths: [] } as Settings)
    vi.mocked(appsApi.fetchRoute).mockResolvedValue({ enabled: false, host: '', path: '', url: '' } as Awaited<ReturnType<typeof appsApi.fetchRoute>>)

    const heading = Array.from(document.body.querySelectorAll('p')).find(p => p.textContent!.includes('Expose this app via HTTPS'))!
    heading.closest('.justify-between')!.querySelector<HTMLButtonElement>(':scope > button')!.click()
    await flushPromises()
    Array.from(document.body.querySelectorAll('button')).find(b => b.textContent!.trim() === 'Remove route')!.click()
    await flushPromises()

    expect(appsApi.deleteRoute).toHaveBeenCalled()
    expect(field('app-no-auth-paths').value).toBe('')
  })

  it('sends every setting to an API that reads a missing one as off', async () => {
    await openSettings({ ...stored, no_auth_paths: undefined, require_api_key: true })
    expect(field('app-no-auth-paths')).toBeNull()
    await save()

    expect(sent()).toMatchObject({ require_api_key: true, internal_paths: ['/admin'], public_paths: ['/health'] })
    expect(sent().no_auth_paths).toBeUndefined()
  })

  it('refuses to save over settings it could not read', async () => {
    vi.mocked(appsApi.fetchSettings).mockRejectedValue(new Error('500'))
    await openSettingsTab()
    await save()

    expect(appsApi.updateSettings).not.toHaveBeenCalled()
    expect(useToast().toasts.value.map(t => t.message)).toContain("The current settings couldn't be loaded, so nothing was saved. Reload the page and try again.")
  })
})
