<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Copy, Eye, EyeOff } from '@lucide/vue'
import UiButton from '@/components/ui/UiButton.vue'
import UiField from '@/components/ui/UiField.vue'
import PageHeader from '@/components/ui/PageHeader.vue'
import { api, shareApi, type ShareUser } from '@/api'
import { logout, session } from '@/stores/session'
import { errorMessage, toast } from '@/stores/toast'
import { copyText } from '@/utils/format'

const router = useRouter()
const created = ref('')
const form = reactive({ username: '', current: '', next: '', confirm: '' })
const saving = ref(false)
const error = ref('')

const adminWatch = ref<ShareUser | null>(null)
const loadingWatch = ref(true)
const creatingWatch = ref(false)
const revealWatchPass = ref(false)
// NEP Share: the personal entry is a complete Emby server address.
const adminWatchAddress = computed(() => {
  const url = adminWatch.value?.route_url || adminWatch.value?.route_prefix || ''
  if (!url) return ''
  return url.endsWith('/emby') ? url : `${url}/emby`
})

async function loadAdminWatch() {
  loadingWatch.value = true
  try {
    const res = await shareApi.adminOwner()
    adminWatch.value = res.configured ? res.user : null
  } catch {
    adminWatch.value = null
  } finally {
    loadingWatch.value = false
  }
}

onMounted(async () => {
  try {
    const account = await api.get<{ username: string; created_at?: string }>('/api/account')
    form.username = account.username
    created.value = account.created_at || ''
  } catch {
    form.username = session.username
  }
  loadAdminWatch()
})

const bytes = (v: string) => new TextEncoder().encode(v).length
const TRANSLATE: Record<string, string> = {
  'current password is incorrect': '当前密码不正确',
  'username must be 1-64 characters': '用户名需要 1–64 个字符',
  'password must contain at least 6 characters and at most 72 bytes': '新密码至少 10 个字符，且不超过 72 字节',
  'no account changes requested': '用户名和密码都没有修改',
}

async function save() {
  error.value = ''
  const username = form.username.trim()
  if (!username) return (error.value = '请填写用户名')
  if (!form.current) return (error.value = '请输入当前密码')
  if (form.next && ([...form.next].length < 10 || bytes(form.next) > 72)) return (error.value = '新密码至少 10 个字符，且不超过 72 字节')
  if (form.next !== form.confirm) return (error.value = '两次输入的新密码不一致')
  saving.value = true
  try {
    const result = await api.put<{ username: string }>('/api/account', { username, current_password: form.current, new_password: form.next })
    session.username = result.username || username
    Object.assign(form, { current: '', next: '', confirm: '' })
    toast.success('已保存')
  } catch (err) {
    const message = errorMessage(err, '保存失败')
    error.value = TRANSLATE[message] || message
  } finally {
    saving.value = false
  }
}

async function createAdminWatch() {
  creatingWatch.value = true
  try {
    const res = await shareApi.createAdminOwner()
    adminWatch.value = res.user
    toast.success('管理员自用观影账号已创建')
  } catch (err) {
    toast.error(errorMessage(err, '创建失败'))
  } finally {
    creatingWatch.value = false
  }
}

async function copyWatchPassword() {
  if (adminWatch.value?.password && (await copyText(adminWatch.value.password))) toast.success('独立观影密码已复制')
}

async function copyWatchInfo() {
  if (!adminWatch.value) return
  try {
    const { text } = await shareApi.text(adminWatch.value.id)
    if (await copyText(text)) toast.success('观影登录信息已复制')
  } catch (err) {
    toast.error(errorMessage(err, '复制失败'))
  }
}

function manageAdminWatch() {
  if (!adminWatch.value) return
  void router.push({ path: '/share', query: { user: String(adminWatch.value.id) } })
}
</script>

<template>
  <div class="page">
    <PageHeader title="账户" :description="created ? `管理员 · 创建于 ${created.slice(0, 10)}` : '管理员'" />
    <form class="form" @submit.prevent="save">
      <UiField label="用户名" for="ac-user"><input id="ac-user" v-model="form.username" class="input" maxlength="64" autocomplete="username" /></UiField>
      <UiField label="当前密码" for="ac-cur" help="修改任何内容都需要先验证当前密码。"><input id="ac-cur" v-model="form.current" class="input" type="password" autocomplete="current-password" /></UiField>
      <div class="grid">
        <UiField label="新密码" for="ac-new" help="不修改请留空。"><input id="ac-new" v-model="form.next" class="input" type="password" autocomplete="new-password" /></UiField>
        <UiField label="确认新密码" for="ac-confirm"><input id="ac-confirm" v-model="form.confirm" class="input" type="password" autocomplete="new-password" /></UiField>
      </div>
      <p v-if="error" class="err" role="alert">{{ error }}</p>
      <div class="actions">
        <UiButton type="submit" variant="primary" :loading="saving">保存</UiButton>
      </div>
    </form>

    <section class="watch-card">
      <div class="watch-head">
        <div>
          <strong>管理员自用观影账号</strong>
          <p class="faint">使用独立观影密码登录 Emby 播放器与 /me，与后台密码隔离；修改后台密码不会踢掉已登录播放器。</p>
        </div>
        <span v-if="adminWatch?.all_sites" class="pill">全站点自动跟随</span>
      </div>
      <template v-if="loadingWatch">
        <p class="faint">读取中…</p>
      </template>
      <template v-else-if="adminWatch">
        <dl class="watch-props">
          <div><dt>观影用户名</dt><dd class="mono">{{ adminWatch.username }}</dd></div>
          <div>
            <dt>独立观影密码</dt>
            <dd class="secret">
              <span class="mono">{{ revealWatchPass ? adminWatch.password || '无法读取' : '••••••••••••' }}</span>
              <button type="button" :aria-label="revealWatchPass ? '隐藏密码' : '显示密码'" @click="revealWatchPass = !revealWatchPass">
                <EyeOff v-if="revealWatchPass" /><Eye v-else />
              </button>
              <button v-if="adminWatch.password" type="button" aria-label="复制独立观影密码" @click="copyWatchPassword"><Copy /></button>
            </dd>
          </div>
          <div v-if="adminWatchAddress">
            <dt>个人专属入口</dt>
            <dd class="mono">{{ adminWatchAddress }}</dd>
          </div>
        </dl>
        <div class="watch-actions">
          <UiButton variant="secondary" size="sm" @click="copyWatchInfo"><Copy />复制观影信息</UiButton>
          <UiButton variant="ghost" size="sm" @click="manageAdminWatch">在分享账号中管理</UiButton>
        </div>
      </template>
      <template v-else>
        <div class="watch-empty">
          <p class="faint">尚未设置管理员自用账号。可一键创建，或前往「分享账号」将你已建好的自用账号设为管理员自用。</p>
          <UiButton variant="primary" size="sm" :loading="creatingWatch" @click="createAdminWatch">一键创建管理员观影账号</UiButton>
        </div>
      </template>
    </section>

    <section class="danger">
      <div><strong>退出登录</strong><p class="faint">只退出当前设备，其他设备不受影响。</p></div>
      <UiButton @click="logout">退出</UiButton>
    </section>
  </div>
</template>

<style scoped>
.page { max-width: 620px; }
.form { display: flex; flex-direction: column; gap: 18px; padding: 24px 26px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); }
.grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
.actions { display: flex; justify-content: flex-end; }
.err { margin: 0; color: var(--bad); font-size: 13px; }
.watch-card { margin-top: 16px; padding: 20px 22px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); display: flex; flex-direction: column; gap: 14px; }
.watch-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; }
.watch-head strong { font-weight: 600; font-size: 14.5px; }
.watch-head p { margin: 4px 0 0; font-size: 12.5px; }
.pill { display: inline-flex; align-items: center; padding: 2px 9px; border-radius: 999px; background: var(--accent-soft); color: var(--accent); font-size: 11.5px; font-weight: 600; white-space: nowrap; }
.watch-props { margin: 0; display: flex; flex-direction: column; gap: 8px; padding: 10px 12px; border-radius: var(--radius); background: var(--surface-2); border: 1px solid var(--border); }
.watch-props div { display: flex; align-items: center; gap: 12px; font-size: 13px; }
.watch-props dt { flex: 0 0 88px; color: var(--text-3); font-size: 12px; }
.watch-props dd { flex: 1; margin: 0; min-width: 0; overflow-wrap: anywhere; }
.secret { display: flex; align-items: center; gap: 6px; }
.secret button { display: inline-grid; place-items: center; width: 26px; height: 26px; padding: 0; border: 0; border-radius: 6px; background: transparent; color: var(--text-2); cursor: pointer; }
.secret button:hover { background: var(--surface); color: var(--text); }
.secret button svg { width: 14px; height: 14px; }
.watch-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.watch-empty { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.watch-empty p { margin: 0; font-size: 12.5px; flex: 1; min-width: 200px; }
.danger { display: flex; align-items: center; justify-content: space-between; gap: 16px; margin-top: 16px; padding: 18px 22px; border-radius: var(--radius-lg); background: var(--surface); border: 1px solid var(--border); box-shadow: var(--shadow-card); }
.danger strong { font-weight: 600; }
.danger p { margin: 3px 0 0; font-size: 13px; }
@media (max-width: 520px) { .grid { grid-template-columns: minmax(0, 1fr); } }
</style>
