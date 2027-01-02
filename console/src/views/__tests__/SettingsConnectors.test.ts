// @vitest-environment happy-dom
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, shallowMount } from '@vue/test-utils'
import Settings from '../Settings.vue'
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
    ({ data: url === '/settings/auth' ? [{ type: 'gitlab', enabled: true, has_keys: true }] : {} }))
  const wrapper = shallowMount(Settings)
  await flushPromises()
  return wrapper
}

const disable = { type: 'gitlab', enabled: false, client_id: '', client_secret: '' }

describe('Settings, sign-in providers', () => {
  beforeEach(() => vi.clearAllMocks())

  it('sends the code with a change and shows why it was refused', async () => {
    vi.mocked(client.put).mockRejectedValue({ response: { data: { error: 'invalid code' } } })
    const wrapper = await mountSettings(true)
    await wrapper.get('#connector-code').setValue('123456')
    await wrapper.findAll('button').find(b => b.text() === 'Disable')!.trigger('click')
    await flushPromises()
    expect(client.put).toHaveBeenCalledWith('/settings/auth', { ...disable, code: '123456' })
    expect(toast.error).toHaveBeenCalledWith('invalid code')
    expect((wrapper.get('#connector-code').element as HTMLInputElement).value).toBe('')
  })

  it('asks for no code on a cluster that signs in without one', async () => {
    const wrapper = await mountSettings(false)
    expect(wrapper.find('#connector-code').exists()).toBe(false)
  })
})
