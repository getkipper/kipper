// @vitest-environment happy-dom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'

import Dashboard from '../Dashboard.vue'
import * as dashboardApi from '@/api/dashboard'
import * as resourcesApi from '@/api/resources'
import type { DashboardNode } from '@/api/types'
import { useAuthStore } from '@/stores/auth'

vi.mock('@/api/dashboard')
vi.mock('@/api/resources')

function node(overrides: Partial<DashboardNode>): DashboardNode {
  return {
    name: 'node-1', status: 'Ready', cpu_usage: '250m', memory_usage: '7589888Ki', disk_usage: 'n/a',
    memory_low: false, ...overrides,
  }
}

async function mountDashboard(nodes: DashboardNode[], role: 'admin' | 'member' = 'admin') {
  setActivePinia(createPinia())
  useAuthStore().role = role
  vi.mocked(dashboardApi.fetchDashboard).mockResolvedValue({ components: [], nodes, oom_kills: [] })
  vi.mocked(dashboardApi.fetchUsageHistory).mockRejectedValue(new Error('no prometheus'))
  vi.mocked(resourcesApi.fetchClusterResourceSummary).mockRejectedValue(new Error('none'))
  const wrapper = mount(Dashboard, { attachTo: document.body, global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } } })
  await flushPromises()
  return wrapper
}

describe('Dashboard memory headroom', () => {
  it('warns about a node that is low on memory and names it', async () => {
    const wrapper = await mountDashboard([
      node({ name: 'small-node', memory_available_percent: 4, memory_low: true }),
      node({ name: 'roomy', memory_available_percent: 27 }),
    ])

    const notice = wrapper.find('[data-testid="memory-low-notice"]')
    expect(notice.exists()).toBe(true)
    expect(notice.text()).toContain('small-node (4% available)')
    expect(notice.text()).not.toContain('roomy')
    expect(notice.text()).toContain('Restarts and deploys can stall the cluster')
    wrapper.unmount()
  })

  it('shows the available share next to each node and marks the low one', async () => {
    const wrapper = await mountDashboard([
      node({ name: 'small-node', memory_available_percent: 4, memory_low: true }),
      node({ name: 'roomy', memory_available_percent: 27 }),
    ])

    const cells = wrapper.findAll('[data-testid="node-memory"]')
    expect(cells.map(c => c.text())).toEqual(['7589888Ki (4% available)', '7589888Ki (27% available)'])
    expect(cells[0].classes().join(' ')).toContain('text-amber')
    expect(cells[1].classes().join(' ')).not.toContain('text-amber')
    wrapper.unmount()
  })

  it('stays quiet when every node has room', async () => {
    const wrapper = await mountDashboard([node({ memory_available_percent: 27 })])
    expect(wrapper.find('[data-testid="memory-low-notice"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('shows the raw usage alone when the headroom is unknown', async () => {
    const wrapper = await mountDashboard([node({ memory_usage: 'n/a' })])
    expect(wrapper.find('[data-testid="node-memory"]').text()).toBe('n/a')
    expect(wrapper.find('[data-testid="memory-low-notice"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('points admins at the Platform page and leaves members with the explanation', async () => {
    const admin = await mountDashboard([node({ memory_available_percent: 4, memory_low: true })])
    expect(admin.find('[data-testid="memory-low-notice"]').text()).toContain('Platform page')
    admin.unmount()

    const member = await mountDashboard([node({ memory_available_percent: 4, memory_low: true })], 'member')
    const text = member.find('[data-testid="memory-low-notice"]').text()
    expect(text).not.toContain('Platform page')
    expect(text).toContain('Ask a cluster admin')
    member.unmount()
  })
})
