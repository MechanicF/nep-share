import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import MyAccountView from '@/views/MyAccountView.vue'

const mockMeApi = vi.hoisted(() => ({
  get: vi.fn(),
  reorderSites: vi.fn(),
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

describe('MyAccountView 服务器地址 (v1.9.3-nep.27)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockSpeedtestApi.directTargets.mockResolvedValue({ targets: [], isp_group: '', isp_label: '', blocked_reason: '' })
  })

  it('单服 + 有个人路由时能看到反代地址（nep.23 回归）', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      servers: [
        {
          site_id: 1,
          name: 'EMOS',
          enabled: true,
          active: true,
          addresses: ['https://video.emos.best/'],
          route_address: 'https://emby.example.com/alice/emos',
        },
      ],
    }))

    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('服务器地址')
    expect(text).toContain('EMOS')
    expect(text).toContain('https://emby.example.com/alice/emos')
    expect(text).toContain('个人路由')
    wrapper.unmount()
  })

  it('多服 + 有个人路由时两个服的反代地址都显示', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      servers: [
        {
          site_id: 1,
          name: 'EMOS',
          enabled: true,
          active: true,
          addresses: ['https://video.emos.best/'],
          route_address: 'https://emby.example.com/alice/emos',
        },
        {
          site_id: 5,
          name: 'kamui',
          enabled: true,
          active: false,
          addresses: ['https://emby.levilde.bond/'],
          route_address: 'https://emby.example.com/alice/kamui',
        },
      ],
    }))

    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('服务器地址')
    expect(text).toContain('https://emby.example.com/alice/emos')
    expect(text).toContain('https://emby.example.com/alice/kamui')
    wrapper.unmount()
  })

  it('无个人路由时走 fallback，显示直连地址且无“个人路由”标签', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      route_prefix: '',
      route_url: '',
      servers: [
        {
          site_id: 1,
          name: 'EMOS',
          enabled: true,
          active: true,
          addresses: ['https://video.emos.best/'],
        },
      ],
    }))

    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('服务器地址')
    expect(text).toContain('https://video.emos.best/')
    expect(text).not.toContain('个人路由')
    wrapper.unmount()
  })

  it('有个人路由 + 0 个启用服时显示暂无可用服务器', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({ servers: [] }))
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('服务器地址')
    expect(text).toContain('暂无可用服务器')
    wrapper.unmount()
  })

  it('有个人路由 + 只有已停用的服时显示暂无可用服务器', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      servers: [
        { site_id: 1, name: 'EMOS', enabled: false, active: false, addresses: ['https://video.emos.best/'], route_address: 'https://emby.example.com/alice/emos' },
      ],
    }))
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('服务器地址')
    expect(text).toContain('暂无可用服务器')
    wrapper.unmount()
  })

  it('无个人路由 + 某服 addresses 为空时显示提示', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      route_prefix: '',
      route_url: '',
      servers: [
        { site_id: 1, name: 'EMOS', enabled: true, active: true, addresses: [] },
      ],
    }))
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('EMOS')
    expect(text).toContain('该服暂无可用地址，请联系分享人')
    wrapper.unmount()
  })

  it('有个人路由 + 某服 route_address 为空时显示提示', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      servers: [
        { site_id: 1, name: 'EMOS', enabled: true, active: true, addresses: ['https://video.emos.best/'], route_address: '' },
      ],
    }))
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('EMOS')
    expect(text).toContain('该服暂无可用地址，请联系分享人')
    wrapper.unmount()
  })

  it('登录设备数与已登录设备列表行数一致', async () => {
    mockMeApi.get.mockResolvedValue(mePayload({
      session_count: 1,
      sessions: [
        { session_id: 'a', site_id: 1, site_name: 'EMOS', device_name: 'Windows', client: 'WWPlayer', client_ip: '1.2.3.4', created_at: '2026-12-11T08:00:00Z', last_seen_at: '2026-12-11T08:00:00Z' },
        { session_id: 'b', site_id: 1, site_name: 'EMOS', device_name: 'Windows', client: 'WWPlayer', client_ip: '1.2.3.4', created_at: '2026-12-11T08:00:00Z', last_seen_at: '2026-12-11T08:00:00Z' },
      ],
    }))
    const wrapper = mount(MyAccountView)
    await flushPromises()
    const dds = wrapper.findAll('.pass-facts dd')
    expect(dds[1].text()).toContain('2')
    wrapper.unmount()
  })
})
