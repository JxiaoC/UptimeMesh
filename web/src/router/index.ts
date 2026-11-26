import { createRouter, createWebHistory } from 'vue-router'
import { TOKEN_KEY } from '../api/http'
import MainLayout from '../layouts/MainLayout.vue'

// 路由级按需分包:避免首屏一次性加载并解析全部页面脚本与趋势图依赖。
const routes = [
  { path: '/login', name: 'login', component: () => import('../views/LoginView.vue') },
  {
    path: '/',
    component: MainLayout,
    children: [
      { path: '', name: 'overview', component: () => import('../views/OverviewView.vue') },
      // 票 11:设置
      { path: 'monitors', name: 'monitors', component: () => import('../views/MonitorsView.vue') },
      { path: 'monitors/:id', name: 'monitorDetail', component: () => import('../views/MonitorDetailView.vue') },
      { path: 'agents', name: 'agents', component: () => import('../views/AgentsView.vue') },
      { path: 'channels', name: 'channels', component: () => import('../views/ChannelsView.vue') },
      { path: 'notifications', name: 'notifications', component: () => import('../views/NotificationsView.vue') },
      { path: 'settings', name: 'settings', component: () => import('../views/SettingsView.vue') },
    ],
  },
]

export const router = createRouter({
  history: createWebHistory(),
  routes,
})

router.beforeEach((to) => {
  const authed = !!localStorage.getItem(TOKEN_KEY)
  if (to.name !== 'login' && !authed) return { name: 'login' }
  if (to.name === 'login' && authed) return { name: 'overview' }
})
