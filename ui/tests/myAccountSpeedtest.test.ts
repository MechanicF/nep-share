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

const mockMeasure = vi.hoisted(() => ({
  fn: vi.fn(),
  progressCb: null as ((received: number, mbps: number) => void) | null,
}))

vi.mock('@/api', () => ({
  meApi: mockMeApi,
  speedtestApi: mockSpeedtestApi,
}))

vi.mock('@/utils/directSpeedtest', () => ({
  measureDirectDownload: (_url: string, opts: { onProgress?: (received: number, mbps: number) => void }) => mockMeasure.fn(_url, opts),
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

const masterTarget = {
  node_id: 0,
  name: '主机',
  is_master: true,
  online: true,
  scheme: 'https',
  stream_url: '/api/speedtest/direct-stream?bytes=33554432',
  supports_popup: true,
  size_bytes: 33554432,
}

function findButton(wrapper: ReturnType<typeof mount>, label: string) {
  const btn = wrapper.findAll('button').find(b => b.text().includes(label))
  if (!btn) throw new Error('button not found: ' + label)
  return btn
}

describe('MyAccountView 节点测速', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockMeasure.progressCb = null
    mockSpeedtestApi.directTargets.mockResolvedValue({ targets: [masterTarget], isp_group: 'other', isp_label: '其他', blocked_reason: '' })
  })

  it('点停止后仪表盘回到 0.0 / 待测速', async () => {
    mockMeApi.get.mockResolvedValue(mePayload())
    mockMeasure.fn.mockImplementation((_url: string, opts: { onProgress?: (received: number, mbps: number) => void }) => {
      if (opts.onProgress) {
        mockMeasure.progressCb = opts.onProgress
        opts.onProgress(1024 * 1024, 45.2)
      }
      return new Promise(() => {})
    })
    const wrapper = mount(MyAccountView)
    await flushPromises()
    await findButton(wrapper, '开始测速').trigger('click')
    await flushPromises()
    // 进度回调已把速度推到 45.2，停止后应清零而不是留着上次的速度。
    await findButton(wrapper, '停止').trigger('click')
    await flushPromises()
    expect(wrapper.find('.big-num').text()).toBe('0.0')
    expect(wrapper.find('.note').text()).toContain('待测速')
    wrapper.unmount()
  })

  it('被禁用户预取测速目标时页面直接显示被禁原因', async () => {
    mockMeApi.get.mockResolvedValue(mePayload())
    mockSpeedtestApi.directTargets.mockResolvedValue({ targets: [], isp_group: '', isp_label: '', blocked_reason: '已禁止连接（非中国大陆）' })
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('已禁止连接（非中国大陆）')
    expect(text).not.toContain('点“开始测速”测一下')
    wrapper.unmount()
  })
})
