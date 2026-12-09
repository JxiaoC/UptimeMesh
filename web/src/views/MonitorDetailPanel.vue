<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { ElMessage } from 'element-plus'
import { http } from '../api/http'
import { connected, onRealtime } from '../api/realtime'
import type { AgentLatencyPoint, Round, StateChange, StatsBucket, TimelineRow } from '../api/types'
import { toKbps, fromKbps } from '../utils/speed'
import UmIcon from '../components/UmIcon.vue'
import TrendChart from './TrendChart.vue'
import RoundTimeTable from './RoundTimeTable.vue'

/**
 * MonitorDetailPanel 是监控详情的**内容本体**:趋势图 + 区间汇总 + 轮次时间线 + 状态变动记录。
 *
 * 为什么拆成组件:详情内容现在有两个出口 ——
 *   1. 列表页点监控名 / 总览页点变动记录(或卡片)弹出的**弹窗**(MonitorDetailDialog);
 *   2. 直接访问 /monitors/:id(旧书签、外链)时的独立页(MonitorDetailView)。
 * 两个出口共用这一份实现,就不存在"改了一处忘了另一处"。
 *
 * 面板只管内容:标题、状态标签与「返回」按钮由外层壳子负责 —— 弹窗用 #header 插槽,
 * 独立页用 el-page-header。monitor 通过 loaded 事件交给外壳去渲染标题与标签。
 *
 * 底部那两块表(轮次时间线 / 最近状态变动记录)在**弹窗与独立页里都是并排的两栏**,
 * 各占一半宽度:弹窗宽度是屏幕的 90%(见 MonitorDetailDialog),半幅 ≈ 45vw,
 * 在常见桌面宽度下够放「变动记录」表(实测这张表要 ~770px),窄屏下由表格自身横向滚动兜底。
 * layout 只用来区分「弹窗」这个更窄的容器,给正文补 gutter 那 16px(见下方样式说明)。
 */
const props = defineProps<{
  monitorId: string
  /**
   * 容器口径:弹窗('dialog')还是独立页('page')。
   *
   * 只影响正文根节点的左右内边距 —— el-row 的 gutter 会给行加 -8px 左右外边距,
   * 行因此比内容盒宽 16px;弹窗里父级不够宽,不补就会凭空多一条横向滚动条
   * (实测正文 1208 / scrollWidth 1216)。半幅宽度的取舍见上方注释。
   */
  layout?: 'page' | 'dialog'
}>()
const emit = defineEmits<{
  loaded: [monitor: unknown]
  loading: [value: boolean]
}>()

// 是否弹窗容器:决定正文根节点要不要补 gutter 的 16px(见 props 注释)。
const inDialog = computed(() => props.layout === 'dialog')

const { t } = useI18n()

const DAY_SEC = 86400
// 结束时间距「现在」在此范围内 ⇒ 视为实时窗口,每次刷新滚动到当前时刻。
const LIVE_SLACK_MS = 60_000
const monitor = ref<any>(null)
const rounds = ref<Round[]>([])
// 状态变动记录:只在告警状态翻转(UPDOWN)时后端才写一条,展示内容与轮次时间线同构。
const stateChanges = ref<StateChange[]>([])
const agents = ref<Record<string, { name: string; region: string }>>({})
const loading = ref(true)
// 时间段与颗粒度:默认最近 24 小时 + 5 分钟。
const range = ref<[Date, Date]>([new Date(Date.now() - DAY_SEC * 1000), new Date()])
const bucketSec = ref(300)
// 实时窗口:结束时间贴近「现在」时为 true,刷新时按原跨度滚动到当前时刻。
const liveRange = ref(true)
const stats = ref<StatsBucket[]>([])
// 分节点延时:原始结果按「节点 + 所选颗粒度桶」聚合(与 stats 同区间、同桶边界)。
const agentLatency = ref<AgentLatencyPoint[]>([])
const summary = ref<{ rate: number | null; latency: number | null; speed: number | null }>({
  rate: null, latency: null, speed: null,
})
let timer: number | undefined
let offs: (() => void)[] = []

// 下载速度监控:整个页面的判定口径从「成功率」换成「速度」——
// 摘要、区间汇总、趋势曲线与轮次时间线都按 monitor.speedUnit 展示。
const isDownload = computed(() => monitor.value?.type === 'download')
const speedUnit = computed<string>(() => monitor.value?.speedUnit || 'KB/s')
const showCertCard = computed(() => !!monitor.value?.certCheck)
const showDomainCard = computed(() => !!(monitor.value?.domainCheck || monitor.value?.type === 'domain'))
const checkingSsl = ref(false)
const checkingDomain = ref(false)
const resettingCertAlert = ref(false)
const resettingDomainAlert = ref(false)
const manualDialogVisible = ref(false)
const manualExpireDate = ref('')
const savingManualExpire = ref(false)

function expiryStatusMeta(st?: string): { type: 'success' | 'warning' | 'danger' | 'info'; text: string } {
  switch (st) {
    case 'OK': return { type: 'success', text: t('monitorDetail.expiryStatusOk') }
    case 'EXPIRING': return { type: 'warning', text: t('monitorDetail.expiryStatusExpiring') }
    case 'EXPIRED': return { type: 'danger', text: t('monitorDetail.expiryStatusExpired') }
    case 'ERROR': return { type: 'danger', text: t('monitorDetail.expiryStatusError') }
    default: return { type: 'info', text: t('monitorDetail.expiryStatusPending') }
  }
}

function domainSourceLabel(src?: string): string {
  switch ((src || '').toLowerCase()) {
    case 'rdap': return t('monitorDetail.sourceRdap')
    case 'whois': return t('monitorDetail.sourceWhois')
    case 'manual': return t('monitorDetail.sourceManual')
    default: return t('common.none')
  }
}

async function checkExpiryNow(kind: 'ssl' | 'domain') {
  if (!monitor.value) return
  if (kind === 'ssl') checkingSsl.value = true
  else checkingDomain.value = true
  try {
    await http.post(`/monitors/${props.monitorId}/check-expiry`, { kind })
    ElMessage.success(t('monitorDetail.expiryCheckDone'))
    await load()
  } catch { /* 拦截器已提示 */ } finally {
    if (kind === 'ssl') checkingSsl.value = false
    else checkingDomain.value = false
  }
}

async function resetExpiryAlert(kind: 'ssl' | 'domain') {
  if (kind === 'ssl') resettingCertAlert.value = true
  else resettingDomainAlert.value = true
  try {
    await http.post(`/monitors/${props.monitorId}/reset-expiry-alert`, { kind })
    ElMessage.success(t('monitorDetail.resetAlertDone'))
    await load()
  } catch { /* 拦截器已提示 */ } finally {
    if (kind === 'ssl') resettingCertAlert.value = false
    else resettingDomainAlert.value = false
  }
}

function openManualExpireDialog() {
  const raw = monitor.value?.domain?.expireAt || monitor.value?.domainManualExpireAt || ''
  manualExpireDate.value = raw ? String(raw).slice(0, 10) : ''
  manualDialogVisible.value = true
}

async function saveManualExpire(enable: boolean) {
  savingManualExpire.value = true
  try {
    await http.put(`/monitors/${props.monitorId}/domain-expire`, {
      manualExpire: enable,
      expireAt: enable ? manualExpireDate.value : '',
    })
    manualDialogVisible.value = false
    ElMessage.success(t(enable ? 'monitorDetail.manualExpireSaved' : 'monitorDetail.manualExpireCleared'))
    await load()
  } catch { /* 拦截器已提示 */ } finally {
    savingManualExpire.value = false
  }
}

// 趋势图上的阈值虚线:取监控配置里的阈值,单位与主曲线一致 ——
// 可用率监控是 %(阈值本身就是 0~100),下载速度监控是监控配置的单位
// (阈值存储单位即 SpeedUnit,主曲线的刻度也按它换算)。所以这里原样传,不做换算。
//
// push 监控不传:它的阈值是后端恒定的 PushThreshold,表单里也没有这一项,
// 每轮成功率非 0% 即 100%,画一条 100% 的线既无信息量也贴着网格顶边。传 null 不画。
const chartThreshold = computed<number | null>(() => {
  const m = monitor.value
  if (!m || m.type === 'push') return null
  const v = Number(m.threshold)
  return Number.isFinite(v) ? v : null
})

// 颗粒度下限:跨度 ≤24 小时 ⇒ 1 分钟;24 小时~3 天 ⇒ 30 分钟;更长 ⇒ 1 小时。
function minBucketOf(span: number): number {
  if (span <= DAY_SEC) return 60
  if (span <= 3 * DAY_SEC) return 1800
  return 3600
}
const spanSec = computed(() =>
  Math.max(0, Math.floor((range.value[1].getTime() - range.value[0].getTime()) / 1000)),
)
const minBucket = computed(() => minBucketOf(spanSec.value))

// 可选颗粒度(秒)与快捷时段:都放 computed,切语言后下拉与快捷项跟着变。
const granularities = computed(() => [
  { value: 60, label: t('monitorDetail.granularity1m') },
  { value: 300, label: t('monitorDetail.granularity5m') },
  { value: 1800, label: t('monitorDetail.granularity30m') },
  { value: 3600, label: t('monitorDetail.granularity1h') },
  { value: 86400, label: t('monitorDetail.granularity1d') },
])
// 快捷时段:结束时间都是「现在」,因此查询按实时窗口滚动。
const rangeShortcuts = computed(() => [
  { text: t('monitorDetail.shortcuts.hour1'), value: () => [new Date(Date.now() - 3600 * 1000), new Date()] },
  { text: t('monitorDetail.shortcuts.day1'), value: () => [new Date(Date.now() - DAY_SEC * 1000), new Date()] },
  { text: t('monitorDetail.shortcuts.day3'), value: () => [new Date(Date.now() - 3 * DAY_SEC * 1000), new Date()] },
  { text: t('monitorDetail.shortcuts.day7'), value: () => [new Date(Date.now() - 7 * DAY_SEC * 1000), new Date()] },
  { text: t('monitorDetail.shortcuts.day30'), value: () => [new Date(Date.now() - 30 * DAY_SEC * 1000), new Date()] },
])

async function load() {
  const mid = props.monitorId
  if (loading.value) emit('loading', true)
  try {
    monitor.value = await http.get(`/monitors/${mid}`)
    // 轮次时间线与状态变动记录一起拉:两者是详情页底部并排的两块,分开拉会闪。
    const [rs, scs] = await Promise.all([
      http.get(`/monitors/${mid}/rounds?limit=50`),
      http.get(`/monitors/${mid}/state-changes?limit=20`),
    ])
    rounds.value = rs as unknown as Round[]
    stateChanges.value = scs as unknown as StateChange[]
    // includeDeleted:已删除节点的历史轮次仍回显名称
    const list = (await http.get('/agents?includeDeleted=1')) as unknown as { id: string; name: string; region: string }[]
    agents.value = Object.fromEntries(list.map((a) => [a.id, { name: a.name, region: a.region || '' }]))
    await loadStats()
    // 交给外壳渲染标题与状态标签(弹窗的 #header / 独立页的 el-page-header)。
    emit('loaded', monitor.value)
  } finally {
    loading.value = false
    emit('loading', false)
  }
}

// queryOf 拼查询串:实时窗口(结束时间贴近「现在」)按原跨度滚动到当前时刻,
// 跨度恒定,颗粒度规则不会因刷新漂移而失效;固定区间则原样查询。
function queryOf(): string {
  const start = range.value[0].getTime()
  const end = range.value[1].getTime()
  const span = Math.max(0, end - start)
  const now = Date.now()
  const live = liveRange.value
  const toMs = live ? now : end
  const fromMs = live ? now - span : start
  return `from=${Math.floor(fromMs / 1000)}&to=${Math.floor(toMs / 1000)}&bucket=${bucketSec.value}`
}

async function loadStats() {
  const mid = props.monitorId
  const q = queryOf()
  stats.value = (await http.get(`/monitors/${mid}/stats?${q}`)) as unknown as StatsBucket[]
  agentLatency.value = (await http.get(`/monitors/${mid}/agent-latency?${q}`)) as unknown as AgentLatencyPoint[]
  // 区间汇总可用率/延迟(按有效样本加权);下载速度监控额外算区间平均速度
  // (按各桶的样本数加权,单位换算回监控配置的单位)。
  let valid = 0, success = 0, lsum = 0, lcnt = 0, ssum = 0, scnt = 0
  for (const s of stats.value) {
    valid += s.valid || 0
    success += s.success || 0
    if (s.avgLatencyMs != null && s.valid > 0) {
      lsum += s.avgLatencyMs * s.valid
      lcnt += s.valid
    }
    if (s.avgSpeedKbps != null && (s.speedCount || 0) > 0) {
      ssum += s.avgSpeedKbps * (s.speedCount || 0)
      scnt += s.speedCount || 0
    }
  }
  const avgKbps = scnt > 0 ? ssum / scnt : null
  summary.value = {
    rate: valid > 0 ? +((success / valid) * 100).toFixed(2) : null,
    latency: lcnt > 0 ? +(lsum / lcnt).toFixed(2) : null,
    speed: avgKbps == null ? null : +fromKbps(avgKbps, speedUnit.value).toFixed(2),
  }
}

// 时间段变化:颗粒度若低于新跨度允许的下限则抬到下限,再重新查询。
function onRangeChange() {
  if (!range.value) range.value = [new Date(Date.now() - DAY_SEC * 1000), new Date()]
  // 结束时间贴近「现在」⇒ 实时窗口(快捷时段都属于这种);否则为固定区间。
  liveRange.value = Date.now() - range.value[1].getTime() <= LIVE_SLACK_MS
  if (bucketSec.value < minBucket.value) bucketSec.value = minBucket.value
  loadStats()
}
onMounted(() => {
  const mid = props.monitorId
  load()
  offs = [
    onRealtime('round_finalized', (data) => {
      const d = data as { monitorId?: string }
      if (d?.monitorId === mid) load()
    }),
    onRealtime('monitor_flipped', () => load()),
    onRealtime('cert_flipped', (data) => {
      const d = data as { monitorId?: string }
      if (d?.monitorId === mid) load()
    }),
    onRealtime('domain_flipped', (data) => {
      const d = data as { monitorIds?: string[]; rootDomain?: string }
      if (d?.monitorIds?.includes(mid) || (monitor.value?.rootDomain && d?.rootDomain === monitor.value.rootDomain)) {
        load()
      }
    }),
  ]
  timer = window.setInterval(load, 30000) // 兜底;WS 掉线时恢复 5s
})
watch(connected, (live) => {
  if (timer) clearInterval(timer)
  timer = window.setInterval(load, live ? 30000 : 5000)
})
onUnmounted(() => {
  if (timer) clearInterval(timer)
  offs.forEach((f) => f())
})

// agentName 解析节点名;节点已被删除、或结果来自外部上报时回退成可读文本。
const agentName = (id: string) =>
  agents.value[id]?.name || (id === 'external' ? t('type.push') : id.slice(0, 8))
const agentRegion = (id: string) => agents.value[id]?.region || ''

// pushFullUrl 外部上报地址的完整形态(后端回的是相对路径)。
const pushFullUrl = computed(() =>
  monitor.value?.pushUrl ? window.location.origin + monitor.value.pushUrl : '',
)

// copyPushUrl 复制上报地址(剪贴板 API 不可用时提示手动复制)。
async function copyPushUrl() {
  try {
    await navigator.clipboard.writeText(pushFullUrl.value)
    ElMessage.success(t('common.pushUrlCopied'))
  } catch {
    ElMessage.warning(t('common.copyFailedManual'))
  }
}

// agentSeries 把分节点曲线对齐到主桶轴(按桶起点匹配,缺失桶留 null 断线)。
// 口径随监控类型:下载速度监控取各节点速度(KB/s),其余取各节点延时(ms)——
// 与趋势图主曲线的口径一致(见 TrendChart 的 metric)。速度的展示单位换算在
// TrendChart 里做(只有它知道 speedUnit),这里一律给接口原样的 KB/s。
const agentSeries = computed(() => {
  if (!agentLatency.value.length) return []
  const isSpeed = isDownload.value
  const byAgent = new Map<string, Map<number, number>>()
  for (const p of agentLatency.value) {
    // 速度口径下 0 是真实观测(这个桶里这个节点一个字节都没下下来),不是缺值:
    // 与延时口径的"没有样本"(null)区分开 —— 后者断线,前者画在 0 上。
    const v = isSpeed ? p.avgSpeedKbps : p.avgLatencyMs
    const m = byAgent.get(p.agentId) ?? new Map<number, number>()
    m.set(p.bucketAt, v)
    byAgent.set(p.agentId, m)
  }
  const axis = stats.value.map((s) => s.bucketAt)
  return [...byAgent.entries()].map(([id, m]) => ({
    name: agentName(id),
    region: agentRegion(id), // 图例/悬浮提示里显示国旗
    data: axis.map((at) => m.get(at) ?? null),
  }))
})

// stateTag 轮次状态标签:与列表页/状态条同一口径(UNKNOWN 单独一色,
// 其余按本轮判定值与当前阈值比)。两块表共用,保证同轮在两处的显示一致。
// 判定值随监控类型而变:成功率监控比 successRate,下载速度监控比平均速度
// (阈值换算成 KB/s 后比较,与后端 thresholdOf 同口径)。
function stateTag(r: TimelineRow) {
  if (r.state === 'UNKNOWN') return { type: 'info' as const, text: t('status.UNKNOWN') }
  const threshold = toKbps(monitor.value?.threshold ?? 80, speedUnit.value)
  const value = isDownload.value ? (r.avgSpeedKbps ?? 0) : r.successRate
  if (value >= threshold) return { type: 'success' as const, text: t('status.UP') }
  return { type: 'danger' as const, text: t('status.DOWN') }
}
</script>

<template>
  <div v-loading="loading" class="detail-panel" :class="{ 'detail-panel--dialog': inDialog }">
    <el-alert
      v-if="monitor && monitor.type === 'push'"
      type="info" show-icon :closable="false" class="push-alert"
      :title="t('monitorDetail.pushDriven')"
    >
      <div class="push-box">
        <div class="push-url-row">
          <span class="push-url-label">{{ t('monitorDetail.pushUrlLabel') }}</span>
          <code class="um-mono">{{ pushFullUrl }}</code>
          <el-button size="small" @click="copyPushUrl">
            <UmIcon name="copy" :size="13" />
            <span>{{ t('common.copy') }}</span>
          </el-button>
        </div>
        <i18n-t keypath="monitorDetail.pushTip" tag="div" scope="global" class="push-tip">
          <template #statusCode><code class="um-mono">status=up|down</code></template>
          <template #msg><code class="um-mono">{{ t('common.pushParamMsg') }}</code></template>
          <template #ping><code class="um-mono">{{ t('common.pushParamPing') }}</code></template>
          <template #period>{{ monitor.period }}</template>
          <template #consecutive>{{ monitor.consecutive }}</template>
          <template #lastPush>{{ monitor.lastPushAt || t('common.neverReported') }}</template>
        </i18n-t>
      </div>
    </el-alert>

    <!-- SSL 证书详情与域名到期详情卡片 -->
    <el-row v-if="showCertCard || showDomainCard" :gutter="16" align="top">
      <el-col v-if="showCertCard" :xs="24" :lg="showDomainCard ? 12 : 24" class="expiry-col">
        <div class="um-surface expiry-card">
          <div class="expiry-card-head">
            <div class="section-heading">
              <h4>{{ t('monitorDetail.certCardTitle') }}</h4>
              <el-tag
                size="small"
                disable-transitions
                :type="expiryStatusMeta(monitor?.cert?.state || monitor?.certState).type"
              >
                {{ expiryStatusMeta(monitor?.cert?.state || monitor?.certState).text }}
              </el-tag>
            </div>
            <div class="expiry-actions">
              <el-button
                v-if="monitor?.cert?.alerting"
                size="small"
                :loading="resettingCertAlert"
                @click="resetExpiryAlert('ssl')"
              >
                {{ t('monitorDetail.resetAlert') }}
              </el-button>
              <el-button size="small" type="primary" plain :loading="checkingSsl" @click="checkExpiryNow('ssl')">
                {{ t('monitorDetail.checkSslNow') }}
              </el-button>
            </div>
          </div>
          <div v-if="monitor?.cert" class="expiry-grid">
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldDaysLeft') }}</span>
              <span class="expiry-val um-tabular">
                {{ monitor.cert.notAfter ? t('monitorDetail.fieldDaysValue', { days: monitor.cert.daysLeft ?? 0 }) : t('common.none') }}
              </span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldTlsVersion') }}</span>
              <span class="expiry-val um-mono">{{ monitor.cert.tlsVersion || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldNotBefore') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.cert.notBefore || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldNotAfter') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.cert.notAfter || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldSubject') }}</span>
              <span class="expiry-val um-mono">{{ monitor.cert.subject || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldIssuer') }}</span>
              <span class="expiry-val">{{ monitor.cert.issuer || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldCheckedAt') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.cert.checkedAt || t('common.none') }}</span>
            </div>
            <div v-if="monitor.cert.alertCount > 0" class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldAlertCount') }}</span>
              <span class="expiry-val um-tabular">{{ monitor.cert.alertCount }}</span>
            </div>
            <div v-if="monitor.cert.sans?.length" class="expiry-item expiry-item--full">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldSans') }}</span>
              <div class="san-list">
                <el-tag v-for="san in monitor.cert.sans" :key="san" size="small" type="info" effect="plain" class="um-mono">
                  {{ san }}
                </el-tag>
              </div>
            </div>
            <div v-if="monitor.cert.error" class="expiry-item expiry-item--full">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldError') }}</span>
              <span class="expiry-val expiry-err">{{ monitor.cert.error }}</span>
            </div>
          </div>
          <p v-else class="expiry-empty">{{ t('monitorDetail.noCertData') }}</p>
        </div>
      </el-col>

      <el-col v-if="showDomainCard" :xs="24" :lg="showCertCard ? 12 : 24" class="expiry-col">
        <div class="um-surface expiry-card">
          <div class="expiry-card-head">
            <div class="section-heading">
              <h4>{{ t('monitorDetail.domainCardTitle') }}</h4>
              <el-tag
                size="small"
                disable-transitions
                :type="expiryStatusMeta(monitor?.domain?.state).type"
              >
                {{ expiryStatusMeta(monitor?.domain?.state).text }}
              </el-tag>
            </div>
            <div class="expiry-actions">
              <el-button
                v-if="monitor?.domain?.alerting"
                size="small"
                :loading="resettingDomainAlert"
                @click="resetExpiryAlert('domain')"
              >
                {{ t('monitorDetail.resetAlert') }}
              </el-button>
              <el-button size="small" @click="openManualExpireDialog">
                {{ t('monitorDetail.setManualExpire') }}
              </el-button>
              <el-button size="small" type="primary" plain :loading="checkingDomain" @click="checkExpiryNow('domain')">
                {{ t('monitorDetail.checkDomainNow') }}
              </el-button>
            </div>
          </div>
          <div v-if="monitor?.domain && (monitor.domain.expireAt || monitor.domain.error || monitor.domain.checkedAt)" class="expiry-grid">
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldRootDomain') }}</span>
              <span class="expiry-val um-mono">{{ monitor.domain.rootDomain || monitor.rootDomain }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldDaysLeft') }}</span>
              <span class="expiry-val um-tabular">
                {{ monitor.domain.expireAt ? t('monitorDetail.fieldDaysValue', { days: monitor.domain.daysLeft ?? 0 }) : t('common.none') }}
              </span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldExpireAt') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.domain.expireAt || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldCreatedAt') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.domain.createdAt || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldRegistrar') }}</span>
              <span class="expiry-val">{{ monitor.domain.registrar || t('common.none') }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldSource') }}</span>
              <span class="expiry-val">{{ domainSourceLabel(monitor.domain.source) }}</span>
            </div>
            <div class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldCheckedAt') }}</span>
              <span class="expiry-val um-mono um-tabular">{{ monitor.domain.checkedAt || t('common.none') }}</span>
            </div>
            <div v-if="monitor.domain.alertCount > 0" class="expiry-item">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldAlertCount') }}</span>
              <span class="expiry-val um-tabular">{{ monitor.domain.alertCount }}</span>
            </div>
            <div v-if="monitor.domain.error" class="expiry-item expiry-item--full">
              <span class="expiry-lbl">{{ t('monitorDetail.fieldError') }}</span>
              <span class="expiry-val expiry-err">{{ monitor.domain.error }}</span>
            </div>
          </div>
          <p v-else class="expiry-empty">{{ t('monitorDetail.noDomainData') }}</p>
        </div>
      </el-col>
    </el-row>

    <el-dialog
      v-model="manualDialogVisible"
      :title="t('monitorDetail.manualExpireDialogTitle')"
      width="420px"
      append-to-body
    >
      <el-form label-width="auto">
        <el-form-item :label="t('monitorDetail.manualExpireDateLabel')">
          <el-date-picker
            v-model="manualExpireDate"
            type="date"
            value-format="YYYY-MM-DD"
            style="width:100%"
            :placeholder="t('monitorDetail.manualExpireDatePlaceholder')"
          />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button
          v-if="monitor?.domain?.manualExpire"
          type="warning"
          plain
          :loading="savingManualExpire"
          @click="saveManualExpire(false)"
        >
          {{ t('monitorDetail.clearManualExpire') }}
        </el-button>
        <el-button @click="manualDialogVisible = false">{{ t('common.cancel') }}</el-button>
        <el-button
          type="primary"
          :disabled="!manualExpireDate"
          :loading="savingManualExpire"
          @click="saveManualExpire(true)"
        >
          {{ t('common.save') }}
        </el-button>
      </template>
    </el-dialog>

    <div class="um-surface trend-surface">
      <div class="trend-bar">
        <div class="trend-title-group">
          <div class="section-heading">
            <UmIcon name="monitors" :size="16" class="section-ico" />
            <h4>{{ t('monitorDetail.trend') }}</h4>
          </div>
          <p class="trend-tip">
            {{ t('monitorDetail.trendTip') }}
            {{ t('monitorDetail.trendTipPoints', { count: stats.length }) }} ·
            {{ t(liveRange ? 'monitorDetail.liveWindow' : 'monitorDetail.fixedRange') }}。
          </p>
        </div>
        <div class="trend-ctl">
          <el-date-picker
            v-model="range"
            type="datetimerange"
            size="small"
            :range-separator="t('monitorDetail.rangeSeparator')"
            :start-placeholder="t('monitorDetail.startTime')"
            :end-placeholder="t('monitorDetail.endTime')"
            :shortcuts="rangeShortcuts"
            :clearable="false"
            @change="onRangeChange"
          />
          <span class="ctl-lbl">{{ t('monitorDetail.granularity') }}</span>
          <el-select v-model="bucketSec" size="small" style="width:118px" @change="loadStats">
            <el-option
              v-for="g in granularities" :key="g.value"
              :label="g.label" :value="g.value" :disabled="g.value < minBucket"
            />
          </el-select>
        </div>
      </div>

      <div class="sum-strip">
        <div class="sum-tile sum-tile--primary">
          <div class="sum-lbl">
            {{ isDownload ? t('monitorDetail.rangeAvgSpeed') : t('monitorDetail.rangeAvailability') }}
          </div>
          <div class="sum-val um-tabular">
            {{ (isDownload ? summary.speed : summary.rate) ?? '—' }}
            <span v-if="(isDownload ? summary.speed : summary.rate) != null" class="sum-unit">
              {{ isDownload ? speedUnit : '%' }}
            </span>
          </div>
        </div>
        <div class="sum-tile sum-tile--secondary">
          <div class="sum-lbl">{{ t('monitorDetail.rangeLatency') }}</div>
          <div class="sum-val um-tabular">
            {{ summary.latency ?? '—' }}
            <span v-if="summary.latency != null" class="sum-unit">ms</span>
          </div>
        </div>
      </div>

      <div class="chart-wrap">
        <!-- 下载速度监控:第一条曲线画速度(独立轴、单位随监控配置)而不是可用率。
             :threshold 画一条阈值虚线,口径与第一条曲线相同(见 chartThreshold)。 -->
        <TrendChart
          :data="stats"
          :agents="agentSeries"
          :metric="isDownload ? 'speed' : 'rate'"
          :speed-unit="speedUnit"
          :threshold="chartThreshold"
        />
      </div>
    </div>

    <!-- 两块表各占一半、同一行并排(弹窗与独立页同口径):轮次时间线在左,
         最近状态变动记录在右。窄屏(:xs)才退化成上下堆叠,免得半幅窄到无法阅读。 -->
    <el-row :gutter="16" align="top">
      <el-col :xs="24" :lg="12" class="table-col">
        <div class="um-surface table-panel">
          <div class="table-panel-head">
            <div class="section-heading">
              <UmIcon name="clock" :size="15" class="section-ico" />
              <h4>{{ t('monitorDetail.timelineTitle') }}</h4>
            </div>
            <p v-if="monitor && monitor.invertMode" class="invert-tip">
              {{ t('monitorDetail.invertPanelTip') }}
            </p>
            <p v-else class="panel-tip">{{ t('monitorDetail.roundsTip', { count: rounds.length }) }}</p>
          </div>
          <RoundTimeTable
            :rows="rounds"
            :empty-text="t('monitorDetail.roundsEmpty')"
            :state-tag="stateTag"
            :agent-name="agentName"
            :agent-region="agentRegion"
            :speed-unit="isDownload ? speedUnit : ''"
            :inverted="!!monitor?.invertMode"
          />
        </div>
      </el-col>
      <el-col :xs="24" :lg="12" class="table-col">
        <div class="um-surface table-panel">
          <div class="table-panel-head">
            <div class="section-heading">
              <UmIcon name="alert" :size="15" class="section-ico" />
              <h4>{{ t('monitorDetail.stateChangesTitle') }}</h4>
            </div>
            <p class="panel-tip">{{ t('monitorDetail.stateChangesTip') }}</p>
          </div>
          <RoundTimeTable
            :rows="stateChanges"
            :empty-text="t('monitorDetail.stateChangesEmpty')"
            :state-tag="stateTag"
            :agent-name="agentName"
            :agent-region="agentRegion"
            :speed-unit="isDownload ? speedUnit : ''"
            :inverted="!!monitor?.invertMode"
            show-change
            time-field="changedAt"
          />
        </div>
      </el-col>
    </el-row>
  </div>
</template>

<style scoped>
.detail-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
/* 弹窗里的正文左右各留 8px:el-row 的 gutter 会给行加 -8px 左右外边距(列的 8px 内边距
   靠它抵消),行本身因此比内容盒宽 16px。整页里父级够宽看不出来,弹窗里就凭空多出一条
   横向滚动条(实测正文 1208 / scrollWidth 1216)。补上这 16px 后行宽正好等于正文宽度。 */
.detail-panel--dialog {
  padding-left: 8px;
  padding-right: 8px;
}

.push-alert {
  border: 1px solid var(--um-border);
  background: var(--um-bg-surface);
}
.push-box {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 4px;
}
.push-url-row {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.push-url-label {
  font-size: 12.5px;
  color: var(--um-text-body);
}
.push-box code {
  background: var(--um-bg-muted);
  border: 1px solid var(--um-border);
  padding: 2px 7px;
  border-radius: 5px;
  font-size: 12px;
  color: var(--um-text-strong);
}
.push-tip {
  font-size: 12px;
  color: var(--um-text-muted);
  line-height: 1.7;
}

.trend-surface {
  padding: 0;
}
.trend-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px 16px;
  padding: 14px 20px 12px;
  border-bottom: 1px solid var(--um-border-subtle);
}
.trend-title-group {
  display: flex;
  flex-direction: column;
  gap: 3px;
  flex: 1 1 340px;
  min-width: 0;
}
.section-heading {
  display: flex;
  align-items: center;
  gap: 8px;
}
.section-heading h4 {
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--um-text-strong);
}
.section-ico {
  color: var(--el-color-primary);
}
.trend-ctl {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  flex: none;
}
.trend-tip {
  font-size: 12px;
  color: var(--um-text-muted);
  margin: 0;
}
.ctl-lbl {
  font-size: 12.5px;
  color: var(--um-text-muted);
  font-weight: 500;
}

.sum-strip {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(200px, 260px));
  gap: 12px;
  padding: 10px 20px 2px;
}
.sum-tile {
  padding: 9px 14px;
  border-radius: var(--um-radius-md);
  background: var(--um-bg-subtle);
  border: 1px solid var(--um-border-subtle);
  border-left-width: 3px;
}
.sum-tile--primary {
  border-left-color: var(--um-up);
}
.sum-tile--secondary {
  border-left-color: var(--el-color-primary);
}
.sum-lbl {
  font-size: 12px;
  font-weight: 500;
  color: var(--um-text-muted);
  margin-bottom: 2px;
}
.sum-val {
  font-size: 22px;
  font-weight: 700;
  color: var(--um-text-strong);
  line-height: 1.2;
}
.sum-unit {
  font-size: 12.5px;
  font-weight: 500;
  color: var(--um-text-muted);
  margin-left: 3px;
}

.chart-wrap {
  padding: 0 12px 8px;
}

.table-col {
  margin-bottom: 8px;
}
.table-panel-head {
  padding: 11px 16px 8px;
  border-bottom: 1px solid var(--um-border-subtle);
  background: #ffffff;
}
/* 提示行按两行高度占位:左右两个面板的表头始终在同一水平线上
   (有无反转模式提示、提示是否折行都不跳)。 */
.invert-tip {
  font-size: 12px;
  color: var(--um-breach-text);
  margin: 4px 0 0;
  min-height: 34px;
  line-height: 1.45;
}
.panel-tip {
  font-size: 12px;
  color: var(--um-text-muted);
  margin: 4px 0 0;
  min-height: 34px;
  line-height: 1.45;
}
.expiry-col {
  margin-bottom: 4px;
}
.expiry-card {
  padding: 14px 18px;
}
.expiry-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  padding-bottom: 10px;
  border-bottom: 1px solid var(--um-border-subtle);
}
.expiry-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.expiry-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px 16px;
  margin-top: 12px;
}
.expiry-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.expiry-item--full {
  grid-column: 1 / -1;
}
.expiry-lbl {
  font-size: 11.5px;
  color: var(--um-text-muted);
}
.expiry-val {
  font-size: 13px;
  color: var(--um-text-strong);
  word-break: break-all;
}
.expiry-err {
  color: var(--el-color-danger);
}
.san-list {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
  margin-top: 2px;
}
.expiry-empty {
  margin: 12px 0 2px;
  font-size: 12.5px;
  color: var(--um-text-muted);
}
</style>