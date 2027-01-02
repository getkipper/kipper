// @vitest-environment happy-dom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

const http = vi.hoisted(() => ({ get: vi.fn(), post: vi.fn() }))
vi.mock('axios', () => ({
  default: {
    create: () => ({ ...http, interceptors: { request: { use: vi.fn() }, response: { use: vi.fn() } } }),
  },
}))
vi.mock('qrcode', () => ({ default: { toCanvas: vi.fn().mockResolvedValue(undefined) } }))

import TwoFactorSetup from '../TwoFactorSetup.vue'

async function open() {
  const wrapper = mount(TwoFactorSetup, { global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } } })
  await flushPromises()
  return wrapper
}

const credentials = { email: 'dev@example.com', password: 'a password' }

async function fill(wrapper: Awaited<ReturnType<typeof open>>, code: string) {
  await wrapper.get('#setup-email').setValue(credentials.email)
  await wrapper.get('#setup-password').setValue(credentials.password)
  await wrapper.get('#setup-code').setValue(code)
  await wrapper.get('form').trigger('submit')
  await flushPromises()
}

describe('TwoFactorSetup', () => {
  beforeEach(() => {
    http.get.mockReset().mockResolvedValue({ data: { required: true } })
    http.post.mockReset().mockImplementation((url: string) =>
      Promise.resolve({
        data: url === '/confirm'
          ? { recovery_codes: ['AAAA-BBBB'] }
          : { otpauth_uri: 'otpauth://totp/x', secret: 'SECRET' },
      }))
  })

  it('sets up a device and then shows the recovery codes', async () => {
    const wrapper = await open()
    await fill(wrapper, 'abcd-efgh')
    expect(http.post).toHaveBeenCalledWith('/enroll', { ...credentials, bootstrap_code: 'ABCD-EFGH' })
    expect(wrapper.text()).toContain('SECRET')

    await wrapper.get('input[inputmode="numeric"]').setValue('123456')
    await wrapper.get('input[inputmode="numeric"]').trigger('keyup.enter')
    await flushPromises()
    expect(http.post).toHaveBeenLastCalledWith('/confirm', { ...credentials, code: '123456' })
    expect(wrapper.text()).toContain('AAAA-BBBB')
  })

  it('replaces a lost device with a recovery code', async () => {
    const wrapper = await open()
    await wrapper.findAll('button').find((b) => b.text() === 'I lost my device')!.trigger('click')
    await fill(wrapper, 'aaaa-bbbb')
    expect(http.post).toHaveBeenCalledWith('/recover', { ...credentials, recovery_code: 'AAAA-BBBB' })
  })

  it.each([403, 404, 410])('goes back to the form when the enrollment is over (%i)', async (status) => {
    const wrapper = await open()
    await fill(wrapper, 'abcd-efgh')
    http.post.mockRejectedValueOnce({ response: { status, data: { error: 'wrong code' } } })
    await wrapper.get('input[inputmode="numeric"]').setValue('000000')
    await wrapper.get('input[inputmode="numeric"]').trigger('keyup.enter')
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toContain('wrong code')
    expect(wrapper.find('#setup-code').exists()).toBe(true)
  })

  it('keeps the enrollment after a busy server, so that the code can be sent again', async () => {
    const wrapper = await open()
    await fill(wrapper, 'abcd-efgh')
    http.post.mockRejectedValueOnce({ response: { status: 503, data: { error: 'try again' } } })
    await wrapper.get('input[inputmode="numeric"]').setValue('123456')
    await wrapper.get('input[inputmode="numeric"]').trigger('keyup.enter')
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toContain('try again')
    expect(wrapper.text()).toContain('SECRET')
  })

  it('offers no form on a cluster that does not ask for a code', async () => {
    http.get.mockResolvedValue({ data: { required: false } })
    const wrapper = await open()
    expect(wrapper.find('form').exists()).toBe(false)
    expect(wrapper.text()).toContain('does not ask for a code')
  })
})
