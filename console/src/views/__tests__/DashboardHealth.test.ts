// @vitest-environment happy-dom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'

import Dashboard from '../Dashboard.vue'
import * as dashboardApi from '@/api/dashboard'
import * as resourcesApi from '@/api/resources'
import type { ComponentStatus } from '@/api/types'
import { useAuthStore } from '@/stores/auth'

vi.mock('@/api/dashboard')
vi.mock('@/api/resources')

async function mountDashboard(components: ComponentStatus[]) {
  setActivePinia(createPinia())
  useAuthStore().role = 'admin'
  vi.mocked(dashboardApi.fetchDashboard).mockResolvedValue({ components, nodes: [], oom_kills: [] })
  vi.mocked(dashboardApi.fetchUsageHistory).mockRejectedValue(new Error('no prometheus'))
  vi.mocked(resourcesApi.fetchClusterResourceSummary).mockRejectedValue(new Error('none'))
  const wrapper = mount(Dashboard, { attachTo: document.body, global: { stubs: { RouterLink: true } } })
  await flushPromises()
  return wrapper
}

describe('Dashboard cluster health', () => {
  it('names the components that make the cluster degraded', async () => {
    const wrapper = await mountDashboard([
      { name: 'Traefik', healthy: true, message: '1/1 available' },
      { name: 'Dex', healthy: false, message: 'could not be read: the API server did not answer in time' },
      { name: 'Console API', healthy: false, message: '0/1 available' },
    ])

    expect(wrapper.text()).toContain('degraded')
    expect(wrapper.find('[data-testid="unhealthy-components"]').text()).toBe('Not healthy: Dex, Console API')
    wrapper.unmount()
  })

  it('names nothing when every component is healthy', async () => {
    const wrapper = await mountDashboard([{ name: 'Traefik', healthy: true, message: '1/1 available' }])

    expect(wrapper.text()).toContain('healthy')
    expect(wrapper.find('[data-testid="unhealthy-components"]').exists()).toBe(false)
    wrapper.unmount()
  })
})
