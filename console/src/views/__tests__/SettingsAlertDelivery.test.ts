// @vitest-environment happy-dom
import { describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import Settings from '../Settings.vue'
import { getAlertDelivery } from '@/api/alertDelivery'

vi.mock('@/api/alertDelivery', () => ({ getAlertDelivery: vi.fn() }))
vi.mock('@/api/client', () => ({
  default: { get: vi.fn().mockResolvedValue({ data: {} }), put: vi.fn(), post: vi.fn(), delete: vi.fn() },
}))

const banner = '[data-testid="alert-delivery-failure"]'

async function mountSettings(delivery: Awaited<ReturnType<typeof getAlertDelivery>>) {
  vi.mocked(getAlertDelivery).mockResolvedValue(delivery)
  const wrapper = shallowMount(Settings)
  await flushPromises()
  return wrapper
}

describe('Settings, the last alert delivery', () => {
  it('shows a failed delivery and what happened to the alert', async () => {
    const wrapper = await mountSettings({
      route: 'slack',
      going_nowhere: false,
      last_failure: { time: '2026-10-21T12:00:00Z', channel: 'slack', reason: 'slack returned status 404', emailed: true },
    })
    const text = wrapper.find(banner).text()
    expect(text).toContain('could not be posted to Slack')
    expect(text).toContain('slack returned status 404')
    expect(text).toContain('emailed to the cluster admins instead')
  })

  it('shows nothing while deliveries succeed', async () => {
    const wrapper = await mountSettings({ route: 'slack', going_nowhere: false })
    expect(wrapper.find(banner).exists()).toBe(false)
  })
})
