import { reactive } from 'vue'
import { ApiError, authApi, meApi, setUnauthorizedHandler } from '@/api'

type Phase = 'checking' | 'setup' | 'login' | 'ready' | 'error'
type Role = 'admin' | 'share'

export const session = reactive({
  phase: 'checking' as Phase,
  role: 'admin' as Role,
  username: '',
  ephemeralSecret: false,
  appVersion: 'v1.9.3-nep.32-rc10',
})

export async function checkSession() {
  session.phase = 'checking'
  try {
    const status = await authApi.check()
    session.ephemeralSecret = !!status.jwt_secret_ephemeral
    if (status.app_version) session.appVersion = status.app_version
    if (status.needs_setup) {
      session.phase = 'setup'
      return
    }
    if (status.authenticated) {
      session.role = 'admin'
      session.username = status.username || ''
      session.phase = 'ready'
      return
    }
    try {
      const me = await meApi.get()
      session.role = 'share'
      session.username = me.username
      session.phase = 'ready'
    } catch {
      session.phase = 'login'
    }
  } catch {
    session.phase = 'error'
  }
}

/** One login form for both roles: share accounts first, then the administrator. */
export async function login(username: string, password: string) {
  let shareError: unknown
  try {
    const result = await meApi.login(username, password)
    session.role = 'share'
    session.username = result.username || username
    session.phase = 'ready'
    return
  } catch (error) {
    shareError = error
    // Fall through to the administrator login when the share login cannot
    // tell us this is not an admin: 404 (no such share account), 401
    // (wrong share password — an admin username may collide with a share
    // username), or 429 (share login rate-limited). Other failures (e.g.
    // 500, network) are reported as-is and never reach the admin login.
    if (!(error instanceof ApiError) || ![404, 401, 429].includes(error.status)) throw error
  }
  try {
    const result = await authApi.login(username, password)
    session.role = 'admin'
    session.username = result.username || username
    session.phase = 'ready'
  } catch (error) {
    // Both logins rejected the credentials: report the plain wrong
    // username/password error instead of a confusing share-login error.
    if (
      shareError instanceof ApiError &&
      shareError.status === 401 &&
      error instanceof ApiError &&
      error.status === 401
    ) {
      throw new ApiError('用户名或密码错误', 401)
    }
    throw error
  }
}

export async function setup(username: string, password: string, token: string) {
  await authApi.setup(username, password, token)
  await checkSession()
  if (session.phase !== 'ready') session.phase = 'login'
}

export async function logout() {
  try {
    if (session.role === 'share') await meApi.logout()
    else await authApi.logout()
  } finally {
    session.username = ''
    session.phase = 'login'
  }
}

setUnauthorizedHandler(() => {
  if (session.phase === 'ready') {
    session.username = ''
    session.phase = 'login'
  }
})
