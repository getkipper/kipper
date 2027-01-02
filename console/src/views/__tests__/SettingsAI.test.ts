// @vitest-environment happy-dom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import Settings from '../Settings.vue'
import SaveButton from '@/components/SaveButton.vue'
import client from '@/api/client'
import { getTwoFactorStatus } from '@/api/twofa'

const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), dismiss: vi.fn(), toasts: { value: [] } }
vi.mock('@/composables/useToast', () => ({ useToast: () => toast }))
vi.mock('@/api/twofa', () => ({ getTwoFactorStatus: vi.fn() }))
vi.mock('@/api/client', () => ({
  default: { get: vi.fn(), put: vi.fn(), post: vi.fn(), delete: vi.fn() },
}))

async function mountSettings(asksForCode: boolean) {
  vi.mocked(getTwoFactorStatus).mockResolvedValue({ state: 'active', min_age_days: 7, required_at_sign_in: asksForCode })
  vi.mocked(client.get).mockImplementation(async (url: string) =>
    ({ data: url === '/settings/auth' ? [] : {} }))
  const wrapper = shallowMount(Settings)
  await flushPromises()
  return wrapper
}

// The AI section's SaveButton is the first one on the page.
async function clickAISave(wrapper: Awaited<ReturnType<typeof mountSettings>>) {
  await wrapper.findAllComponents(SaveButton)[0].vm.$emit('click')
  await flushPromises()
}

describe('Settings, AI provider', () => {
  beforeEach(() => vi.clearAllMocks())

  it('sends the authenticator code when saving AI settings while two-factor sign-in is on', async () => {
    vi.mocked(client.put).mockResolvedValue({ data: { status: 'saved' } })
    const wrapper = await mountSettings(true)
    await wrapper.get('#ai-code').setValue('123456')
    await clickAISave(wrapper)
    expect(client.put).toHaveBeenCalledWith('/settings/ai', expect.objectContaining({ code: '123456' }))
    expect((wrapper.get('#ai-code').element as HTMLInputElement).value).toBe('')
  })

  it('explains a refusal from the code gate', async () => {
    vi.mocked(client.put).mockRejectedValue({ response: { status: 403 } })
    const wrapper = await mountSettings(true)
    await wrapper.get('#ai-code').setValue('000000')
    await clickAISave(wrapper)
    expect(toast.error).toHaveBeenCalledWith('Enter a current code from your authenticator app to save AI settings.')
  })

  it('shows no code field when the cluster signs in without a code', async () => {
    const wrapper = await mountSettings(false)
    expect(wrapper.find('#ai-code').exists()).toBe(false)
  })
})
