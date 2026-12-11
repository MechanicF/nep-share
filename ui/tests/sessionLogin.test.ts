import { describe, expect, it, vi, beforeEach } from 'vitest'

const { mocks, FakeApiError } = vi.hoisted(() => {
  class FakeApiError extends Error {
    status: number
    constructor(message: string, status: number) {
      super(message)
      this.status = status
    }
  }
  return {
    FakeApiError,
    mocks: {
      meLogin: vi.fn(),
      authLogin: vi.fn(),
      meGet: vi.fn(),
      authCheck: vi.fn(),
    },
  }
})

vi.mock('@/api', () => ({
  ApiError: FakeApiError,
  meApi: { login: mocks.meLogin, get: mocks.meGet },
  authApi: { login: mocks.authLogin, check: mocks.authCheck },
  setUnauthorizedHandler: vi.fn(),
}))

import { login, session } from '@/stores/session'

describe('login 管理员/分享账号回退 (P0 #6)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    session.phase = 'login'
    session.role = 'admin'
    session.username = ''
  })

  it('分享登录 401（管理员用户名与分享账号重名）时回退到管理员登录', async () => {
    mocks.meLogin.mockRejectedValueOnce(new FakeApiError('用户名或密码错误', 401))
    mocks.authLogin.mockResolvedValueOnce({ username: 'admin' })
    await login('admin', 'admin-pass')
    expect(mocks.authLogin).toHaveBeenCalledWith('admin', 'admin-pass')
    expect(session.role).toBe('admin')
    expect(session.phase).toBe('ready')
  })

  it('分享登录 429（限流）时回退到管理员登录', async () => {
    mocks.meLogin.mockRejectedValueOnce(new FakeApiError('登录失败次数过多，请稍后再试', 429))
    mocks.authLogin.mockResolvedValueOnce({ username: 'admin' })
    await login('admin', 'admin-pass')
    expect(mocks.authLogin).toHaveBeenCalledWith('admin', 'admin-pass')
    expect(session.role).toBe('admin')
    expect(session.phase).toBe('ready')
  })

  it('分享登录 404 时回退到管理员登录（原有行为）', async () => {
    mocks.meLogin.mockRejectedValueOnce(new FakeApiError('not a share account', 404))
    mocks.authLogin.mockResolvedValueOnce({ username: 'admin' })
    await login('admin', 'admin-pass')
    expect(mocks.authLogin).toHaveBeenCalled()
    expect(session.role).toBe('admin')
    expect(session.phase).toBe('ready')
  })

  it('两次都 401 时报“用户名或密码错误”', async () => {
    mocks.meLogin.mockRejectedValueOnce(new FakeApiError('用户名或密码错误', 401))
    mocks.authLogin.mockRejectedValueOnce(new FakeApiError('用户名或密码错误', 401))
    await expect(login('someone', 'wrong')).rejects.toMatchObject({
      message: '用户名或密码错误',
      status: 401,
    })
    expect(session.phase).toBe('login')
  })

  it('分享登录 500 时不回退，直接报错', async () => {
    mocks.meLogin.mockRejectedValueOnce(new FakeApiError('登录暂时不可用', 500))
    await expect(login('someone', 'pass')).rejects.toMatchObject({ status: 500 })
    expect(mocks.authLogin).not.toHaveBeenCalled()
  })

  it('分享登录成功时不走管理员登录', async () => {
    mocks.meLogin.mockResolvedValueOnce({ username: 'alice' })
    await login('alice', 'alice-pass')
    expect(mocks.authLogin).not.toHaveBeenCalled()
    expect(session.role).toBe('share')
    expect(session.phase).toBe('ready')
  })
})
