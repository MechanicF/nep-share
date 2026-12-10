import { createRouter, createWebHashHistory, type RouteRecordRaw } from 'vue-router'

export interface NavMeta {
  title: string
  nav?: 'main' | 'manage'
  icon?: string
  mobile?: boolean
}

const routes: RouteRecordRaw[] = [
  { path: '/', redirect: '/dashboard' },
  { path: '/dashboard', component: () => import('@/views/DashboardView.vue'), meta: { title: '仪表盘', nav: 'main', icon: 'dashboard', mobile: true } },
  { path: '/sites', component: () => import('@/views/SitesView.vue'), meta: { title: '站点', nav: 'main', icon: 'sites', mobile: true } },
  { path: '/share', component: () => import('@/views/ShareUsersView.vue'), meta: { title: '分享账号', nav: 'main', icon: 'share', mobile: true } },
  { path: '/nodes', component: () => import('@/views/EdgeNodesView.vue'), meta: { title: '节点', nav: 'main', icon: 'nodes', mobile: true } },
  { path: '/routes', component: () => import('@/views/IspRoutesView.vue'), meta: { title: '线路', nav: 'main', icon: 'routes' } },
  { path: '/logs', component: () => import('@/views/LogsView.vue'), meta: { title: '日志', nav: 'manage', icon: 'logs' } },
  { path: '/diagnostics', component: () => import('@/views/DiagnosticsView.vue'), meta: { title: '诊断', nav: 'manage', icon: 'diag' } },
  { path: '/settings', component: () => import('@/views/SettingsView.vue'), meta: { title: '设置', nav: 'manage', icon: 'settings', mobile: true } },
  { path: '/account', component: () => import('@/views/AccountView.vue'), meta: { title: '账户', icon: 'account' } },
  { path: '/:pathMatch(.*)*', redirect: '/dashboard' },
]

export const router = createRouter({
  history: createWebHashHistory(),
  routes,
  scrollBehavior: () => ({ top: 0 }),
})

router.afterEach(to => {
  const title = (to.meta as unknown as NavMeta).title
  document.title = title ? `${title} · NEP Share` : 'NEP Share'
})

export const navRoutes = routes.filter(route => (route.meta as unknown as NavMeta | undefined)?.nav)
