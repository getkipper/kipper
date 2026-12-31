// @vitest-environment happy-dom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import Settings from '../Settings.vue'
import { getSlackSettings, testSlackSettings, updateSlackSettings } from '@/api/slack'

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), dismiss: vi.fn(), toasts: { value: [] } }
vi.mock('@/composables/useToast', () => ({ useToast: () => toast }))
vi.mock('@/api/slack', () => ({ getSlackSettings: vi.fn(), testSlackSettings: vi.fn(), updateSlackSettings: vi.fn() }))
vi.mock('@/api/client', () => ({
  default: { get: vi.fn().mockResolvedValue({ data: {} }), put: vi.fn(), post: vi.fn(), delete: vi.fn() },
}))

async function mountSettings() {
  vi.mocked(getSlackSettings).mockResolvedValue({ webhook_url: 'https://hooks.exampl****' })
  const wrapper = shallowMount(Settings)
  await flushPromises()
  // The Slack panel comes before the email panel, which has its own test button.
  const button = wrapper.findAll('button').find(b => b.text() === 'Send test')!
  const input = wrapper.find('input[placeholder^="https://hooks.slack.com"]')
  return { button, input }
}

describe('Settings, the Slack test', () => {
  beforeEach(() => vi.clearAllMocks())

  it('sends a message without saving', async () => {
    vi.mocked(testSlackSettings).mockResolvedValue()
    const { button } = await mountSettings()
    await button.trigger('click')
    await flushPromises()
    expect(testSlackSettings).toHaveBeenCalledOnce()
    expect(updateSlackSettings).not.toHaveBeenCalled()
    expect(toast.success).toHaveBeenCalledWith('Test message sent to Slack')
  })

  it('shows why Slack did not take it', async () => {
    vi.mocked(testSlackSettings).mockRejectedValue({ response: { data: { error: 'the webhook returned status 404' } } })
    const { button } = await mountSettings()
    await button.trigger('click')
    await flushPromises()
    expect(toast.success).not.toHaveBeenCalled()
    expect(toast.error).toHaveBeenCalledWith('Slack test failed: the webhook returned status 404')
  })

  it('waits until an edited webhook is saved', async () => {
    const { button, input } = await mountSettings()
    expect(button.attributes('disabled')).toBeUndefined()
    await input.setValue('https://hooks.example.com/new')
    expect(button.attributes('disabled')).toBeDefined()
  })
})
