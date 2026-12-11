import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import MyAccountView from '@/views/MyAccountView.vue'

const mockMeApi = vi.hoisted(() => ({
  get: vi.fn(),
  kick: vi.fn(),
  kickSession: vi.fn(),
  redeem: vi.fn(),
  password: vi.fn(),
}))

const mockSpeedtestApi = vi.hoisted(() => ({
  directTargets: vi.fn(),
}))

vi.mock('@/api', () => ({
  meApi: mockMeApi,
  speedtestApi: mockSpeedtestApi,
}))

vi.mock('@/stores/toast', () => ({
  toast: { success: vi.fn(), error: vi.fn() },
  errorMessage: (_err: unknown, fallback = 'error') => fallback,
}))

vi.mock('@/stores/confirm', () => ({
  confirm: vi.fn().mockResolvedValue(true),
}))

vi.mock('@/stores/session', () => ({
  session: { username: 'alice' },
  logout: vi.fn(),
}))

vi.mock('@/stores/theme', () => ({
  themeMode: { value: 'system' },
  cycleTheme: vi.fn(),
}))

function mePayload(overrides: Record<string, unknown> = {}) {
  return {
    id: 1,
    username: 'alice',
    route_prefix: '/alice',
    route_url: 'https://emby.example.com/alice',
    note: '',
    enabled: true,
    expires_at: '2027-01-01',
    traffic_quota: 0,
    traffic_used: 0,
    status: 'active',
    session_count: 0,
    max_devices: 0,
    speed_limit: 0,
    traffic_reset_day: 0,
    sites: [],
    servers: [],
    danmaku_sources: [],
    created_at: '',
    updated_at: '',
    ...overrides,
  }
}

async function openPasswordForm(wrapper: ReturnType<typeof mount>) {
  const btn = wrapper.findAll('button').find(b => b.text().includes('修改密码'))
  if (!btn) throw new Error('button not found: 修改密码')
  await btn.trigger('click')
  await flushPromises()
}

describe('MyAccountView 改密码', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockMeApi.password.mockResolvedValue({ changed: true })
    mockSpeedtestApi.directTargets.mockResolvedValue({ targets: [], isp_group: '', isp_label: '', blocked_reason: '' })
  })

  it('两次输入的新密码不一致时不提交', async () => {
    mockMeApi.get.mockResolvedValue(mePayload())
    const wrapper = mount(MyAccountView)
    await flushPromises()
    await openPasswordForm(wrapper)
    expect(wrapper.find('#me-confirm').exists()).toBe(true)
    await wrapper.find('#me-cur').setValue('oldpass')
    await wrapper.find('#me-new').setValue('newpass123')
    await wrapper.find('#me-confirm').setValue('different')
    await wrapper.find('form.pw').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('两次输入的新密码不一致')
    expect(mockMeApi.password).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('两次输入一致时提交新密码', async () => {
    mockMeApi.get.mockResolvedValue(mePayload())
    const wrapper = mount(MyAccountView)
    await flushPromises()
    await openPasswordForm(wrapper)
    await wrapper.find('#me-cur').setValue('oldpass')
    await wrapper.find('#me-new').setValue('newpass123')
    await wrapper.find('#me-confirm').setValue('newpass123')
    await wrapper.find('form.pw').trigger('submit')
    await flushPromises()
    expect(mockMeApi.password).toHaveBeenCalledWith('oldpass', 'newpass123')
    wrapper.unmount()
  })
})
