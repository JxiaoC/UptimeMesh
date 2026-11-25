<script setup lang="ts">
import { computed, onMounted, onUnmounted, provide, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { http, TOKEN_KEY } from '../api/http'
import { connected, connectionId, onRealtime } from '../api/realtime'
import LocaleSwitch from '../components/LocaleSwitch.vue'
import UmIcon, { type IconName } from '../components/UmIcon.vue'
import MonitorDetailDialog from '../views/MonitorDetailDialog.vue'
import { setFaviconAlertCount } from '../utils/favicon'

const { t } = useI18n()
const router = useRouter()
const route = useRoute()
// 详情页(/monitors/:id)高亮「监控」菜单项
const activeMenu = computed(() =>
  route.path.startsWith('/monitors') ? '/monitors' : route.path,
)
function logout() {
  localStorage.removeItem(TOKEN_KEY)
  router.push({ name: 'login' })
}

// 节点变更失效计数(票 10):节点页订阅后在变更时自动重拉。
const agentsVersion = ref(0)
let off: (() => void) | undefined
onMounted(() => {
  off = onRealtime('agent_changed', () => agentsVersion.value++)
})
onUnmounted(() => off?.())
provide('agentsVersion', agentsVersion)

interface MonitorStatus { enabled: boolean; displayState: string }
const alertCount = ref(0)
let alertTimer: number | undefined
let alertPollTimer: number | undefined
let alertRefreshPending = false
let alertRefreshRunning = false
let alertRefreshAgain = false
let alertSequence = 0

function updateFavicon() {
  setFaviconAlertCount(alertCount.value)
}

async function refreshAlertCount() {
  if (alertRefreshRunning) {
    alertRefreshAgain = true
    return
  }
  alertRefreshRunning = true
  const sequence = ++alertSequence
  try {
    const monitors = (await http.get('/overview')) as MonitorStatus[]
    if (sequence === alertSequence) {
      alertCount.value = monitors.filter((m) => m.enabled && m.displayState === 'DOWN').length
      updateFavicon()
    }
  } catch {
    // Keep the last known count during transient API failures.
  } finally {
    alertRefreshRunning = false
    if (alertRefreshAgain) {
      alertRefreshAgain = false
      scheduleAlertRefresh()
    }
  }
}

function scheduleAlertRefresh() {
  if (alertRefreshPending) return
  alertRefreshPending = true
  alertTimer = window.setTimeout(() => {
    alertRefreshPending = false
    void refreshAlertCount()
  }, 400)
}

function startAlertPolling(live: boolean) {
  if (alertPollTimer !== undefined) clearInterval(alertPollTimer)
  alertPollTimer = window.setInterval(() => void refreshAlertCount(), live ? 30000 : 5000)
}

const alertEvents = [
  'round_finalized',
  'monitor_flipped',
  'monitor_changed',
  'monitors_changed',
  'monitor_deleted',
  'monitors_deleted',
]
let alertOffs: (() => void)[] = []
onMounted(() => {
  void refreshAlertCount()
  alertOffs = alertEvents.map((event) => onRealtime(event, scheduleAlertRefresh))
  startAlertPolling(connected.value)
})
watch(connected, (live) => {
  startAlertPolling(live)
  if (live) scheduleAlertRefresh()
})
watch(connectionId, (next, previous) => {
  if (previous > 0 && next !== previous) scheduleAlertRefresh()
})
watch(alertCount, updateFavicon)
onUnmounted(() => {
  alertOffs.forEach((offFn) => offFn())
  if (alertTimer !== undefined) clearTimeout(alertTimer)
  if (alertPollTimer !== undefined) clearInterval(alertPollTimer)
  alertSequence++
  setFaviconAlertCount(0)
})

// 导航项放 computed:切语言后 t() 重新求值,菜单文案立即跟着变
// (写成模块级常量只会在加载时求值一次)。
const menu = computed<{ index: string; label: string; icon: IconName }[]>(() => [
  { index: '/', label: t('nav.overview'), icon: 'overview' },
  { index: '/monitors', label: t('nav.monitors'), icon: 'monitors' },
  { index: '/agents', label: t('nav.agents'), icon: 'agents' },
  { index: '/channels', label: t('nav.channels'), icon: 'channels' },
  { index: '/notifications', label: t('nav.notifications'), icon: 'notifications' },
  { index: '/settings', label: t('nav.settings'), icon: 'settings' },
])

const currentNavLabel = computed(() => {
  if (route.name === 'monitorDetail') return t('monitorDetail.title')
  return menu.value.find((m) => m.index === activeMenu.value)?.label ?? t('app.brand')
})
</script>

<template>
  <el-container class="um-shell">
    <el-aside width="232px" class="um-sidebar">
      <div class="brand" @click="router.push('/')">
        <div class="brand-mark">
          <img src="/uptimemesh-mark.svg" alt="UptimeMesh" />
        </div>
        <div class="brand-text">
          <span class="brand-name">{{ t('app.brand') }}</span>
          <span class="brand-sub">{{ t('app.subtitle') }}</span>
        </div>
      </div>

      <!-- index 必须用绝对路径:相对路径在 /monitors/:id 下会被解析成 /monitors/xxx 导致导航失效 -->
      <el-menu :default-active="activeMenu" router class="um-nav">
        <el-menu-item v-for="m in menu" :key="m.index" :index="m.index">
          <UmIcon :name="m.icon" :size="17" class="nav-icon" />
          <span class="nav-label">{{ m.label }}</span>
          <!-- 报警角标:数量与 favicon 角标同源(alertCount,已启用且 DOWN 的监控数) -->
          <span
            v-if="m.index === '/monitors' && alertCount > 0"
            class="nav-alert-badge um-tabular"
          >{{ alertCount > 99 ? '99+' : alertCount }}</span>
        </el-menu-item>
      </el-menu>

      <div class="sidebar-foot">
        <div class="conn-card" :class="connected ? 'is-live' : 'is-poll'">
          <span class="conn-dot" />
          <span class="conn-text">{{ connected ? t('common.live') : t('common.polling') }}</span>
        </div>
      </div>
    </el-aside>

    <el-container class="um-main-wrap">
      <el-header height="56px" class="topbar">
        <div class="topbar-left">
          <span class="crumb-root">{{ t('app.brand') }}</span>
          <span class="crumb-sep">/</span>
          <span class="crumb-cur">{{ currentNavLabel }}</span>
          <button
            v-if="alertCount > 0"
            type="button"
            class="topbar-alert-pill um-tabular"
            @click="router.push('/monitors')"
          >
            <span class="topbar-alert-dot" />
            <span>{{ t('status.DOWN') }} · {{ alertCount > 99 ? '99+' : alertCount }}</span>
          </button>
        </div>

        <div class="topbar-right">
          <div class="live-pill" :class="connected ? 'is-live' : 'is-poll'">
            <span class="live-dot" />
            <span>{{ connected ? t('common.live') : t('common.polling') }}</span>
          </div>
          <!-- 语言切换固定在右上角(需求);切换即时生效,无需刷新 -->
          <LocaleSwitch />
          <span class="topbar-divider" />
          <button type="button" class="logout-btn" @click="logout">
            <UmIcon name="logout" :size="14" />
            <span>{{ t('common.logout') }}</span>
          </button>
        </div>
      </el-header>

      <el-main class="um-main">
        <!-- 只缓存监控列表页(include 按组件名匹配,见 MonitorsView 的 defineOptions):
             从监控详情页返回、或在菜单间来回切换时,列表页不再被卸载重建,
             于是回来的一瞬间就是上次那份数据与筛选/勾选,不再空表 + 转圈;
             新数据由页面自己的 onActivated 静默拉取(见 MonitorsView)。
             详情页必须留在缓存之外:它带 :id 路由参数,缓存住会让 /monitors/a 的实例
             被 /monitors/b 复用,页面还停在旧监控上。 -->
        <router-view v-slot="{ Component }">
          <keep-alive :include="['MonitorsView']">
            <component :is="Component" />
          </keep-alive>
        </router-view>
      </el-main>
    </el-container>

    <!-- 监控详情弹窗:挂**唯一一份**在路由之外(见 utils/monitorDetailDialog)。
         列表页点监控名、总览页点变动记录/卡片都打开它,不再跳独立详情页;
         组件自己按 detailMonitorId 决定显隐,没打开时连面板都不渲染。 -->
    <MonitorDetailDialog />
  </el-container>
</template>

<style scoped>
.um-shell {
  height: 100vh;
  width: 100%;
  overflow: hidden;
  background: var(--um-bg-canvas);
}

.um-sidebar {
  display: flex;
  flex-direction: column;
  background: linear-gradient(180deg, var(--um-sidebar-top) 0%, var(--um-sidebar-bottom) 100%);
  border-right: 1px solid #0f172a;
  user-select: none;
  overflow-x: hidden;
}

.brand {
  display: flex;
  align-items: center;
  gap: 11px;
  padding: 18px 16px 16px;
  margin-bottom: 6px;
  border-bottom: 1px solid var(--um-sidebar-border);
  cursor: pointer;
}

.brand-mark {
  width: 36px;
  height: 36px;
  border-radius: 10px;
  background: rgba(37, 99, 235, 0.16);
  border: 1px solid rgba(96, 165, 250, 0.25);
  box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.1);
  display: flex;
  align-items: center;
  justify-content: center;
  flex: none;
}

.brand-mark img {
  width: 24px;
  height: 24px;
  display: block;
}

.brand-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

.brand-name {
  font-size: 16px;
  font-weight: 700;
  letter-spacing: -0.01em;
  color: #f8fafc;
  line-height: 1.2;
}

.brand-sub {
  font-size: 11px;
  color: #94a3b8;
  margin-top: 2px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.um-nav {
  flex: 1 1 auto;
  border-right: none;
  background: transparent;
  padding: 6px 10px;
  --el-menu-bg-color: transparent;
  --el-menu-text-color: #94a3b8;
  --el-menu-hover-bg-color: rgba(255, 255, 255, 0.06);
  --el-menu-active-color: #ffffff;
  --el-menu-item-height: 42px;
}

.um-nav :deep(.el-menu-item) {
  position: relative;
  border-radius: 9px;
  margin-bottom: 4px;
  padding: 0 12px !important;
  font-size: 13.5px;
  font-weight: 500;
  color: #94a3b8;
  transition: background-color 0.15s ease, color 0.15s ease, box-shadow 0.15s ease;
}

.um-nav :deep(.el-menu-item:hover) {
  color: #f1f5f9;
  background-color: rgba(255, 255, 255, 0.06);
}

.um-nav :deep(.el-menu-item.is-active) {
  color: #ffffff;
  font-weight: 600;
  background: linear-gradient(135deg, #2563eb 0%, #1d4ed8 100%);
  box-shadow: 0 4px 12px rgba(37, 99, 235, 0.35), inset 0 1px 0 rgba(255, 255, 255, 0.16);
}

.nav-icon {
  margin-right: 10px;
  opacity: 0.9;
}

.nav-label {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.nav-alert-badge {
  flex: none;
  margin-left: 6px;
  min-width: 20px;
  height: 20px;
  padding: 0 6px;
  border-radius: 999px;
  background: #ef4444;
  color: #ffffff;
  font-size: 11px;
  font-weight: 700;
  line-height: 20px;
  text-align: center;
  box-shadow: 0 2px 6px rgba(239, 68, 68, 0.45);
}

.sidebar-foot {
  padding: 12px 12px 14px;
  border-top: 1px solid var(--um-sidebar-border);
}

.conn-card {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  border-radius: 8px;
  background: rgba(255, 255, 255, 0.04);
  border: 1px solid rgba(255, 255, 255, 0.07);
  font-size: 12px;
  color: #cbd5e1;
}

.conn-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex: none;
}

.conn-card.is-live .conn-dot {
  background: #10b981;
  animation: um-pulse-ring 2.2s infinite;
}

.conn-card.is-poll .conn-dot {
  background: #f59e0b;
}

.um-main-wrap {
  min-width: 0;
  display: flex;
  flex-direction: column;
  background: var(--um-bg-canvas);
}

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 0 24px;
  background: rgba(255, 255, 255, 0.88);
  backdrop-filter: blur(10px);
  border-bottom: 1px solid var(--um-border);
  z-index: 10;
  flex: none;
}

.topbar-left {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.crumb-root {
  font-size: 13px;
  font-weight: 500;
  color: var(--um-text-faint);
}

.crumb-sep {
  font-size: 13px;
  color: #cbd5e1;
}

.crumb-cur {
  font-size: 13.5px;
  font-weight: 600;
  color: var(--um-text-strong);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.topbar-alert-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin-left: 8px;
  height: 24px;
  padding: 0 9px;
  border-radius: 999px;
  border: 1px solid var(--um-down-border);
  background: var(--um-down-bg);
  color: var(--um-down-text);
  font-family: inherit;
  font-size: 11.5px;
  font-weight: 600;
  cursor: pointer;
  transition: background-color 0.15s ease;
}
.topbar-alert-pill:hover {
  background: #fee2e2;
}
.topbar-alert-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--um-down);
  animation: um-pulse-danger 2s infinite;
}

.topbar-right {
  display: flex;
  align-items: center;
  gap: 10px;
}

.live-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 30px;
  padding: 0 10px;
  border-radius: 999px;
  font-size: 12px;
  font-weight: 600;
  border: 1px solid transparent;
}
.live-pill.is-live {
  background: var(--um-up-bg);
  border-color: var(--um-up-border);
  color: var(--um-up-text);
}
.live-pill.is-poll {
  background: var(--um-breach-bg);
  border-color: var(--um-breach-border);
  color: var(--um-breach-text);
}
.live-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
}
.live-pill.is-live .live-dot {
  background: var(--um-up);
  animation: um-pulse-ring 2.2s infinite;
}
.live-pill.is-poll .live-dot {
  background: var(--um-breach);
}

.topbar-divider {
  width: 1px;
  height: 18px;
  background: var(--um-border);
}

.logout-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 11px;
  border-radius: 8px;
  border: 1px solid transparent;
  background: transparent;
  font-family: inherit;
  font-size: 12.5px;
  font-weight: 500;
  color: var(--um-text-muted);
  cursor: pointer;
  transition: all 0.15s ease;
}
.logout-btn:hover {
  background: #fef2f2;
  border-color: #fecaca;
  color: #dc2626;
}

.um-main {
  padding: 22px 26px 28px;
  overflow-y: auto;
}
</style>
