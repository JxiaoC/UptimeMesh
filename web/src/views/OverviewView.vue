<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { http } from '../api/http'
import { useAgentsStore } from '../stores/agents'
import { connected, onRealtime } from '../api/realtime'
import { formatSpeed, fromKbps, toKbps } from '../utils/speed'
import { formatDuration } from '../utils/duration'
import { syncAlertMonitors } from '../utils/alertSummary'
import { openMonitorDetail } from '../utils/monitorDetailDialog'
import UmIcon from '../components/UmIcon.vue'

interface AgentTile { agentId: string; ok: boolean; latencyMs: number; error: string }
interface AgentFull { id: string; name: string; status: string; online: boolean }
interface OverviewCertSummary {
  state: string
  notAfter?: string
  daysLeft: number
  issuer?: string
  thresholdDays?: number
  error?: string
}
interface OverviewDomainSummary {
  rootDomain: string
  state: string
  expireAt?: string
  daysLeft: number
  registrar?: string
  source?: string
  manualExpire?: boolean
  thresholdDays?: number
  error?: string
}
interface OverviewItem {
  id: string; name: string; type: string; enabled: boolean; url: string; period: number
  group?: string
  /** 告警阈值:成功率监控是百分比,下载速度监控是速度(单位见 speedUnit) */
  threshold: number
  /** 下载速度监控:阈值单位与"配置单位下的阈值"(KB/s 换算后的比较用 thresholdKbps) */
  speedUnit?: string
  thresholdValue?: number
  displayState: string; latencyMs: number
  availability24h: number | null; availability7d: number | null; availability30d: number | null
  lastSuccessRate?: number; lastRoundState?: string; lastRoundAt?: string
  /** 下载速度监控:最近一轮平均速度(KB/s 与配置单位两份) */
  lastSpeedKbps?: number
  lastSpeed?: number
  cert?: OverviewCertSummary
  domain?: OverviewDomainSummary
  agents: AgentTile[]
}
/** 总览页「最近状态变动记录」的一行:比详情页那张变动表轻,只带变动本身与监控身份。 */
interface OverviewChange {
  id: string; monitorId: string; monitorName: string; roundId: string
  fromState: string; toState: string; successRate: number; changedAt: string
  /** 下载速度监控:这一行展示速度而不是成功率(单位随监控配置)。 */
  monitorType?: string; speedKbps?: number; speedUnit?: string
  /** 报警持续时长(秒):只有恢复(DOWN→UP)那条有值,0/缺省表示无配对报错记录。 */
  durationSec?: number
}
/** 最近状态变动记录固定看的条数(与详情页那张表一致,后端缺省也是 20)。 */
const CHANGE_LIMIT = 20

/** round_finalized 载荷:总览卡片就地更新所需的字段(见 docs/protocol.md)。 */
interface RoundPush {
  monitorId: string
  state: string
  successRate: number
  /** 下载速度监控:本轮平均速度(KB/s);其余类型为 0。 */
  speedKbps?: number
  scheduledAt: string
  displayState: string
  /** 本轮按时回传样本的平均延时(无样本为 0):卡片的「最新延时」那一格。 */
  latencyMs: number
  /** 本轮各指派节点的展示(顺序 = 监控配置的指派列表):卡片的「节点明细」那一排。 */
  agents: AgentTile[]
}
/** monitor_flipped 载荷:状态 + 这次翻转留下的那条状态变动记录(总览流水的数据源)。 */
interface FlipPush {
  monitorId: string
  name: string
  alertState: string
  roundSuccessRate: number
  displayState: string
  roundId: string
  fromState: string
  changedAt: string
  /** 判定值按监控类型展示:速度监控是速度(单位见 speedUnit),其余是成功率。 */
  type: string
  speedUnit: string
  speedKbps: number
  /** 报警持续时长(秒):恢复那条才有值,与 /state-changes 的同名字段同源。 */
  durationSec: number
}
/** monitor_changed / monitors_changed 的载荷:与 GET /monitors 的一行同构(这里只取总览要用的)。 */
interface MonitorRowPush {
  id: string
  name: string
  type: string
  group?: string
  enabled: boolean
  period: number
  threshold: number
  speedUnit?: string
  url?: string
  method?: string
  targetHost?: string
  port?: number
  rootDomain?: string
  displayState?: string
  certCheck?: boolean
  domainCheck?: boolean
  cert?: OverviewCertSummary
  domain?: OverviewDomainSummary
}

const { t, locale: i18nLocale } = useI18n()
const agentsStore = useAgentsStore()

// 单实例虚拟触发 tooltip:200+ 监控 × 多节点会产生上千个徽章,逐个挂 el-tooltip
// 会实例化上千份 Popper/Teleport 组件导致切页与滚动掉帧;这里只挂唯一一份实例。
const tipTarget = ref<HTMLElement | null>(null)
const tipContent = ref('')
function showTip(el: EventTarget | null, text: string) {
  tipTarget.value = el as HTMLElement
  tipContent.value = text
}
function showAgentTip(el: EventTarget | null, a: AgentTile) {
  showTip(el, a.ok ? `${a.latencyMs}ms` : (a.error || t('common.failed')))
}
function hideTip() {
  tipTarget.value = null
}
// rows 保留**全部**行(含暂停):卡片只渲染 enabled 的,「已暂停 N」由总数推出 ——
// 实时推送把一条监控改成暂停时,只要就地改 enabled,卡片与计数会同时跟着变。
const rows = ref<OverviewItem[]>([])
const items = computed(() => rows.value.filter((m) => m.enabled))
// 暂停监控的数量:接口仍会为暂停监控返回一行身份信息(不含统计),
// 总览不展示它们的卡片,只把这个数量放进顶部汇总当提示。由全量行推出,
// 于是"某条监控被暂停"的推送一到,卡片消失与计数 +1 是同一件事。
const pausedCount = computed(() => rows.value.length - items.value.length)
// 最近状态变动记录:跨所有监控的变更流水(新→旧,固定 20 条)。
// 与详情页那张同名的表不同 —— 它一行只回答"谁、什么时候、从什么变成什么、
// 当时成功率多少",不带节点明细(见 .scratch/overview-sort-and-recent-changes/spec.md)。
// 初始由快照灌入,之后由 monitor_flipped 就地往表头插行。
const changes = ref<OverviewChange[]>([])
// 节点汇总口径与「节点」页一致:全部未删除节点(含待审批/已吊销),在线数按连接判定。
const allAgents = ref<AgentFull[]>([])
const loading = ref(true)
let timer: number | undefined

// ---- 实时推送:合并落地,不再"事件到了就整页重拉" ----
//
// 改动前每次 round_finalized(每个监控每个周期一次)都调 load() —— 那是 4 个 HTTP 请求
// (/overview、/state-changes、/agents、/agents?includeDeleted=1),20 个监控就是每分钟
// 80 个请求,200 个就是 800 个。现在服务端在推送里带上"卡片就地更新所需的全部字段",
// 前端只改那一行;HTTP 只留给进页面与兜底对齐的快照。
//
// 为什么要合并(而不是每条事件立刻落地):一次"全量扫描"(所有监控同一周期一起定稿)
// 会产生上百条事件,逐条写响应式状态就是逐次整页渲染。这里按 250ms 防抖 / 1s 上限
// 收口成一次同步批量写入 —— Vue 对同一批同步写入只渲染一次,与列表页 scheduleSort 同理。
const FLUSH_DEBOUNCE_MS = 250
const FLUSH_MAX_WAIT_MS = 1000
interface Push {
  kind: 'round' | 'flip' | 'upsert' | 'remove'
  round?: RoundPush
  flip?: FlipPush
  upserts?: MonitorRowPush[]
  removed?: string[]
}
const pending: Push[] = []
let flushTimer: number | undefined
let flushFirstAt = 0
// nodesDirty:节点上下线/审批变化只置脏标记,真正的重拉放在同一次 flush 里 ——
// 一批节点同时重连时(push 管理端的常见形态)只多发一次请求,而不是每个节点一次。
let nodesDirty = false

// scheduleFlush 与列表页的 scheduleSort 同款:防抖 250ms,但持续不断的事件下
// 至少每 1s 落位一次(否则一直有事件就永远不刷新)。
function scheduleFlush() {
  const now = Date.now()
  if (!flushFirstAt) flushFirstAt = now
  if (flushTimer !== undefined) clearTimeout(flushTimer)
  const wait = Math.max(0, Math.min(FLUSH_DEBOUNCE_MS, flushFirstAt + FLUSH_MAX_WAIT_MS - now))
  flushTimer = window.setTimeout(flush, wait)
}

function flush() {
  flushTimer = undefined
  flushFirstAt = 0
  const batch = pending.splice(0, pending.length)
  for (const p of batch) {
    if (p.kind === 'round' && p.round) applyRound(p.round)
    else if (p.kind === 'flip' && p.flip) applyFlip(p.flip)
    else if (p.kind === 'upsert') upsertMonitors(p.upserts || [])
    else if (p.kind === 'remove') removeMonitors(p.removed || [])
  }
  if (nodesDirty) {
    nodesDirty = false
    void loadNodes()
  }
}

// applyRound 一轮定稿:整轮一起定稿时同一监控只会留最后一条(卡片显示的就是"最近一轮"),
// 故 flush 里同 id 的多条后者覆盖前者即可 —— 不必去重,直接按顺序写,最后一条胜出。
function applyRound(p: RoundPush) {
  const row = rows.value.find((m) => m.id === p.monitorId)
  // 快照还没包含这张卡片(或它已暂停):忽略这一轮。
  // 不新建半张卡片 —— 缺身份与可用率,看起来像一条坏数据;下一次快照会补齐。
  if (!row || !row.enabled) return
  row.displayState = p.displayState || row.displayState
  row.lastSuccessRate = round2(p.successRate)
  row.latencyMs = p.latencyMs
  row.agents = p.agents || []
  // lastRoundState / lastRoundAt 卡片不展示(排序与状态标签只吃 displayState 与判定值),
  // 故不在这里写:推送的 scheduledAt 用的是服务端本地时间,而快照那份来自库里(UTC),
  // 混着写会让同一字段在同一行里出现两种口径 —— 不写就不会有歧义。
  if (row.type === 'download') {
    // 推送里的速度一律 KB/s;卡片第 4 格与"低于阈值"判定都按监控配置的单位展示。
    row.lastSpeedKbps = p.speedKbps
    row.lastSpeed = p.speedKbps == null ? undefined : round2(fromKbps(p.speedKbps, row.speedUnit || 'KB/s'))
  }
}

// applyFlip 状态翻转:改卡片状态,并把这次翻转插进变动流水表头。
function applyFlip(p: FlipPush) {
  const row = rows.value.find((m) => m.id === p.monitorId)
  if (row && row.enabled) row.displayState = p.displayState || p.alertState
  const change: OverviewChange = {
    id: p.roundId, monitorId: p.monitorId, monitorName: p.name, roundId: p.roundId,
    fromState: p.fromState, toState: p.alertState,
    successRate: round2(p.roundSuccessRate), changedAt: p.changedAt,
    monitorType: p.type, speedKbps: p.speedKbps, speedUnit: p.speedUnit,
    // 报警持续时长(恢复那条才有值):推送与 /state-changes 同源,插进来的行与
    // 快照拉回的行显示完全一致。
    durationSec: p.durationSec,
  }
  // 同一次翻转可能因重连/重复推送再来一遍(roundId 唯一),按 roundId 去重。
  const next = [change, ...changes.value.filter((c) => c.roundId !== p.roundId)]
  changes.value = next.slice(0, CHANGE_LIMIT)
}

// upsertMonitors 监控配置变化(新建/编辑/暂停恢复/批量):身份与配置字段就地合并,
// 统计字段(可用率/最近轮/节点明细)留空由下一次快照补齐 —— 新建的监控本来就还没有。
function upsertMonitors(list: MonitorRowPush[]) {
  if (!list.length) return
  const next = [...rows.value]
  for (const row of list) {
    const at = next.findIndex((m) => m.id === row.id)
    if (at < 0) {
      next.push({
        id: row.id, name: row.name, type: row.type, group: row.group, enabled: row.enabled,
        url: targetOf(row), period: row.period, threshold: row.threshold,
        speedUnit: row.speedUnit, thresholdValue: thresholdValueOf(row),
        displayState: row.displayState || 'UNKNOWN', latencyMs: 0,
        availability24h: null, availability7d: null, availability30d: null,
        cert: row.cert,
        domain: row.domain,
        agents: [],
      })
      continue
    }
    const cur = next[at]
    cur.name = row.name
    cur.type = row.type
    cur.group = row.group
    cur.enabled = row.enabled
    cur.period = row.period
    cur.threshold = row.threshold
    cur.speedUnit = row.speedUnit
    cur.thresholdValue = thresholdValueOf(row)
    cur.url = targetOf(row)
    if (row.displayState) cur.displayState = row.displayState
    if (row.cert !== undefined) cur.cert = row.cert
    else if (row.certCheck === false) cur.cert = undefined
    if (row.domain !== undefined) cur.domain = row.domain
    else if (row.domainCheck === false && row.type !== 'domain') cur.domain = undefined
  }
  rows.value = next
}

// removeMonitors 监控被删:卡片与它的变动流水一起清掉(与 /state-changes 的口径一致 ——
// 那里也会跳过监控已不存在的记录)。
function removeMonitors(ids: string[]) {
  if (!ids.length) return
  const gone = new Set(ids)
  rows.value = rows.value.filter((m) => !gone.has(m.id))
  changes.value = changes.value.filter((c) => !gone.has(c.monitorId))
}

// targetOf 列表行 → 卡片副标题的目标文本(后端 urlOf 的同口径:http/download 是 URL、
// tcp 是主机:端口、push 没有目标)。
function targetOf(row: MonitorRowPush): string {
  if (row.type === 'http' || row.type === 'download') return row.url || ''
  if (row.type === 'tcp') return `${row.targetHost || ''}:${row.port || ''}`
  if (row.type === 'ssl') return row.port && row.port !== 443 ? `${row.targetHost || ''}:${row.port}` : (row.targetHost || '')
  if (row.type === 'domain') return row.rootDomain || row.targetHost || ''
  return row.targetHost || ''
}

// thresholdValueOf 下载速度监控的阈值(换算成 KB/s):卡片按同单位与最新速度比较。
function thresholdValueOf(row: MonitorRowPush): number | undefined {
  if (row.type !== 'download') return undefined
  return round2(toKbps(row.threshold, row.speedUnit || 'KB/s'))
}

// round2 保留两位小数:与后端 round2 同口径,免得成功率显示成 66.66666666666667。
function round2(v: number): number {
  return Math.round(v * 100) / 100
}

// ---- 快照:进页面 / 刷新按钮 / 兜底轮询 / 重连对齐 ----
// 可用率窗口(24h/7d/30d)来自小时聚合,是慢变量,不在推送里 —— 它们是唯一"只能靠快照
// 刷新"的字段(见 .scratch/overview-websocket/spec.md 的非目标)。
// loadedOnce 区分"本次挂载的首次快照"与"断线重连后的对齐":WS 刚连上时 connected 由
// false 变 true,那不是重连,而是本次挂载的连接建立 —— 此时首屏快照刚要/已经发出,
// 再对齐一次就是白发的 4 个请求(实测首屏会因此翻倍)。只有首屏成功过之后,
// false→true 才意味着"断连期间可能漏了事件",那时才需要补一次。
let loadedOnce = false
async function loadSnapshot(silent = false) {
  if (!silent) loading.value = true
  try {
    // 变动流水、总览、在线节点与节点名称映射全部并行拉:四者互不依赖,避免两轮串行 RTT。
    const [overview, recent, agents] = await Promise.all([
      http.get('/overview'),
      http.get(`/state-changes?limit=${CHANGE_LIMIT}`),
      http.get('/agents'),
      agentsStore.load(),
    ])
    changes.value = recent as unknown as OverviewChange[]
    // 暂停的监控也留在 rows 里(卡片不渲染,只进「已暂停」计数)。
    const overviewRows = overview as unknown as OverviewItem[]
    rows.value = overviewRows
    syncAlertMonitors(overviewRows)
    allAgents.value = agents as unknown as AgentFull[]
    loadedOnce = true
  } catch {
    // 一次快照失败(后端重启/网络抖动)不该让页面停在半空:下一轮兜底轮询会重试,
    // 期间推送仍在驱动卡片。这里吞掉异常只为免掉"未处理的 Promise 拒绝"噪音。
  } finally {
    loading.value = false
  }
}

// loadNodes 只重拉节点汇总与名称映射(agent_changed 的合并出口)。
async function loadNodes() {
  try {
    const [agents] = await Promise.all([http.get('/agents'), agentsStore.load()])
    allAgents.value = agents as unknown as AgentFull[]
  } catch {
    /* 同上:下一轮兜底轮询会重试 */
  }
}

// 兜底轮询 + 重连对齐。推送只是"尽快",并不保证送达:服务端对慢客户端丢帧不背压
// (见 docs/protocol.md),浏览器 WS 也会重连。只靠推送的话,断连窗口里错过的轮次/
// 翻转/节点变更会让页面**永久**停在过期值,所以这条兜底必须有。
let offs: (() => void)[] = []
function startPolling(live: boolean) {
  if (timer) clearInterval(timer)
  timer = window.setInterval(() => void loadSnapshot(true), live ? 30000 : 5000)
}
onMounted(() => {
  void loadSnapshot()
  offs = [
    onRealtime('round_finalized', (d) => {
      pending.push({ kind: 'round', round: d as RoundPush })
      scheduleFlush()
    }),
    onRealtime('monitor_flipped', (d) => {
      pending.push({ kind: 'flip', flip: d as FlipPush })
      scheduleFlush()
    }),
    onRealtime('monitor_changed', (d) => {
      pending.push({ kind: 'upsert', upserts: [d as MonitorRowPush] })
      scheduleFlush()
    }),
    onRealtime('monitors_changed', (d) => {
      const rows = (d as { monitors?: MonitorRowPush[] }).monitors || []
      if (!rows.length) return
      pending.push({ kind: 'upsert', upserts: rows })
      scheduleFlush()
    }),
    onRealtime('monitor_deleted', (d) => {
      pending.push({ kind: 'remove', removed: [(d as { monitorId: string }).monitorId] })
      scheduleFlush()
    }),
    onRealtime('monitors_deleted', (d) => {
      pending.push({ kind: 'remove', removed: (d as { monitorIds?: string[] }).monitorIds || [] })
      scheduleFlush()
    }),
    onRealtime('agent_changed', () => {
      nodesDirty = true
      scheduleFlush()
    }),
    onRealtime('cert_flipped', (d) => {
      const p = d as {
        monitorId?: string
        certState?: string
        certDays?: number
        certNotAfter?: string
        issuer?: string
        certThreshold?: number
        error?: string
      }
      const row = rows.value.find((m) => m.id === p.monitorId)
      if (row) {
        row.cert = {
          state: p.certState || '',
          daysLeft: p.certDays ?? 0,
          notAfter: p.certNotAfter,
          issuer: p.issuer ?? row.cert?.issuer,
          thresholdDays: p.certThreshold ?? row.cert?.thresholdDays,
          error: p.error,
        }
      }
    }),
    onRealtime('domain_flipped', (d) => {
      const p = d as {
        rootDomain?: string
        monitorIds?: string[]
        state?: string
        daysLeft?: number
        expireAt?: string
        registrar?: string
        source?: string
        manualExpire?: boolean
        error?: string
      }
      const idSet = new Set(p.monitorIds || [])
      for (const row of rows.value) {
        if (idSet.has(row.id) || (row.domain?.rootDomain && row.domain.rootDomain === p.rootDomain)) {
          row.domain = {
            rootDomain: p.rootDomain || row.domain?.rootDomain || '',
            state: p.state || '',
            daysLeft: p.daysLeft ?? 0,
            expireAt: p.expireAt,
            registrar: p.registrar ?? row.domain?.registrar,
            source: p.source ?? row.domain?.source,
            manualExpire: p.manualExpire ?? row.domain?.manualExpire,
            thresholdDays: row.domain?.thresholdDays,
            error: p.error,
          }
        }
      }
    }),
  ]
  startPolling(connected.value)
})
watch(connected, (live) => {
  startPolling(live)
  if (live && loadedOnce) void loadSnapshot(true) // 断线期间可能漏了事件,重连后先对齐一次
})
onUnmounted(() => {
  if (timer) clearInterval(timer)
  if (flushTimer !== undefined) clearTimeout(flushTimer)
  offs.forEach((f) => f())
})

// 卡片状态标签:与列表页 MonitorStateTag 同一份 status.* 词条,故放进 computed 跟随语言。
// 比列表页多一个 BREACH(低于阈值):最后一次定稿轮没达标、但还没攒够连续轮数的黄色预警
// —— 排序把它排在 DOWN 与 UP 之间,卡片上就必须有同样看得见的标签,否则一张绿标签的卡片
// 夹在红卡与绿卡之间,顺序看起来像随机的。判据与状态条的黄色口径同源。
const stateMap = computed<
  Record<string, { type: 'success' | 'danger' | 'info' | 'warning'; text: string }>
>(() => ({
  UP: { type: 'success', text: t('status.UP') },
  DOWN: { type: 'danger', text: t('status.DOWN') },
  UNKNOWN: { type: 'info', text: t('status.UNKNOWN') },
  PAUSED: { type: 'info', text: t('status.PAUSED') },
  BREACH: { type: 'warning', text: t('status.breach') },
}))
const agentName = (id: string) => agentsStore.nameOf(id)

// isBreach 最近一轮低于阈值(还没判 DOWN):状态条上那一格是黄的,即"预警"。
// 判定值随监控类型而变:成功率监控比最近成功率,下载速度监控比最近平均速度
// (两者都在监控配置的速度单位下比较,与后端把阈值换算成 KB/s 后比较等价)。
function isBreach(m: OverviewItem): boolean {
  if (m.type === 'download') {
    return m.lastSpeed != null && m.thresholdValue != null && m.lastSpeed < m.thresholdValue
  }
  return m.lastSuccessRate != null && m.lastSuccessRate < m.threshold
}

// lastMetricText 卡片第 4 格的展示值:速度监控显示"12.34 MB/s",其余显示成功率百分比。
function lastMetricText(m: OverviewItem): string {
  if (m.type === 'download') {
    return m.lastSpeedKbps == null ? '—' : formatSpeed(m.lastSpeedKbps, m.speedUnit || 'KB/s')
  }
  return m.lastSuccessRate == null ? '—' : String(m.lastSuccessRate)
}

// changeMetricText 变动流水里的判定值展示(下载速度监控展示速度,单位随监控配置)。
function changeMetricText(row: OverviewChange): string | null {
  if (row.monitorType === 'download') {
    return row.speedKbps == null ? null : formatSpeed(row.speedKbps, row.speedUnit || 'KB/s')
  }
  return row.successRate == null ? null : `${row.successRate}%`
}

// changeDuration 该行要显示的「报警持续时长」文本;没有则返回空串。
// 与详情页那张表同一套口径:只有恢复行、且后端算出了时长才显示 —— 恢复却没有时长
// (监控开局就是 DOWN、配对记录被删)时什么都不显示,不写「持续 0 秒」。
function changeDuration(row: OverviewChange): string {
  if (row.toState === 'UP' && row.durationSec) return formatDuration(row.durationSec)
  return ''
}

// changeRowClass 给整行加状态类:左侧色条让"报错 / 恢复"在整行尺度上也一眼可辨
// (颜色与名称旁的标签、卡片上的状态点同源)。
function changeRowClass({ row }: { row: OverviewChange }): string {
  return row.toState === 'DOWN' ? 'row-down' : 'row-up'
}

// cardRank 卡片分档:DOWN > 低于阈值 > UNKNOWN > UP(越需要被看到的越靠前)。
// 档位一律以 displayState 为准(DOWN 期间最后一轮若为 UNKNOWN,DisplayState 本来就
// 返回 UNKNOWN,与列表页同款口径),只把 UP 里的"低于阈值"提出来单独一档。
function cardRank(m: OverviewItem): number {
  if (m.displayState === 'DOWN') return 0
  if (m.displayState === 'UNKNOWN') return 2
  return isBreach(m) ? 1 : 3
}

// cardState 卡片展示的状态:UP 且最近一轮低于阈值时显示为 BREACH。
function cardState(m: OverviewItem): string {
  if (m.displayState !== 'UP') return m.displayState
  return isBreach(m) ? 'BREACH' : 'UP'
}

// sortBySeverity 组内排序:先按档位,同档按 24h 可用率升序(越低越靠前);
// 没有 24h 样本(null,如刚创建)的排在该档最后 —— 没有数据不参与"谁更差"的比较。
// Array#sort 是稳定的,档位与可用率都相同的保持原有顺序。
function sortBySeverity(list: OverviewItem[]): OverviewItem[] {
  return [...list].sort((a, b) => {
    const rank = cardRank(a) - cardRank(b)
    if (rank !== 0) return rank
    const av = (m: OverviewItem) => m.availability24h ?? Number.POSITIVE_INFINITY
    return av(a) - av(b)
  })
}

// openChange 点一行变动记录打开该监控的详情弹窗(总览看不到它的卡片时尤其有用 ——
// 暂停的监控本来就没有卡片)。不再跳 /monitors/:id 独立页:弹窗读完关掉就回到总览,
// 位置与滚动都不动,看"刚刚发生了什么"时不必来回跳页。
function openChange(row: OverviewChange) {
  openMonitorDetail(row.monitorId)
}

// openDetail 从总览卡片打开监控详情弹窗(与变动记录同一条路,两处入口行为一致)。
function openDetail(id: string) {
  openMonitorDetail(id)
}

// 顶部汇总:节点总数/在线/离线,监控总数/正常/报警/未知/已暂停。
// 「共 N 个」是全部监控(含暂停),四个格子相加正好是 N;只是下方卡片列表只列在跑的那些,
// 暂停的要看「监控」页。这样总数不会因为列表过滤而变小,暂停多少个也一眼可见。
const nodeCounts = computed(() => {
  const total = allAgents.value.length
  const online = allAgents.value.filter((a) => a.online).length
  return { total, online, offline: total - online }
})
const monitorCounts = computed(() => {
  const c = {
    total: items.value.length + pausedCount.value,
    up: 0,
    down: 0,
    unknown: 0,
    paused: pausedCount.value,
  }
  for (const m of items.value) {
    if (m.displayState === 'UP') c.up++
    else if (m.displayState === 'DOWN') c.down++
    else if (m.displayState === 'UNKNOWN') c.unknown++
  }
  return c
})

// 全是暂停监控时 items 为空,此时别报「暂无监控」——监控是有的,只是都不在跑。
const emptyText = computed(() =>
  pausedCount.value > 0
    ? t('overview.emptyWithPaused', { count: pausedCount.value })
    : t('overview.empty'),
)

interface ExpiringCertRow {
  monitorId: string
  name: string
  target: string
  state: 'EXPIRED' | 'EXPIRING'
  daysLeft: number
  notAfter: string
  issuer: string
  thresholdDays?: number
}

interface ExpiringDomainRow {
  rootDomain: string
  primaryMonitorId: string
  monitors: { id: string; name: string }[]
  state: 'EXPIRED' | 'EXPIRING'
  daysLeft: number
  expireAt: string
  registrar: string
  source: string
  manualExpire: boolean
}

// 即将到期的 SSL 列表:仅统计启用中的监控,包含已过期(EXPIRED)与即将到期(EXPIRING),
// 按剩余天数升序排列(最紧急的置顶)。
const expiringCerts = computed<ExpiringCertRow[]>(() => {
  const list: ExpiringCertRow[] = []
  for (const m of items.value) {
    const c = m.cert
    if (!c || (c.state !== 'EXPIRED' && c.state !== 'EXPIRING')) continue
    list.push({
      monitorId: m.id,
      name: m.name,
      target: m.url,
      state: c.state,
      daysLeft: c.daysLeft,
      notAfter: c.notAfter || '',
      issuer: c.issuer || '',
      thresholdDays: c.thresholdDays,
    })
  }
  return list.sort((a, b) => {
    if (a.daysLeft !== b.daysLeft) return a.daysLeft - b.daysLeft
    if (a.state !== b.state) return a.state === 'EXPIRED' ? -1 : 1
    return a.name.localeCompare(b.name)
  })
})

// 即将到期的域名列表:按 eTLD+1 根域名去重聚合(多个子域名监控共用一条),
// 优先将独立 domain 监控作为点击详情入口,否则取第一条关联监控。
const expiringDomains = computed<ExpiringDomainRow[]>(() => {
  const byRoot = new Map<string, ExpiringDomainRow & { hasStandalone: boolean }>()
  for (const m of items.value) {
    const d = m.domain
    if (!d || !d.rootDomain || (d.state !== 'EXPIRED' && d.state !== 'EXPIRING')) continue
    const key = d.rootDomain.toLowerCase()
    const existing = byRoot.get(key)
    if (!existing) {
      byRoot.set(key, {
        rootDomain: d.rootDomain,
        primaryMonitorId: m.id,
        monitors: [{ id: m.id, name: m.name }],
        state: d.state,
        daysLeft: d.daysLeft,
        expireAt: d.expireAt || '',
        registrar: d.registrar || '',
        source: d.source || '',
        manualExpire: !!d.manualExpire,
        hasStandalone: m.type === 'domain',
      })
      continue
    }
    existing.monitors.push({ id: m.id, name: m.name })
    if (m.type === 'domain' && !existing.hasStandalone) {
      existing.primaryMonitorId = m.id
      existing.hasStandalone = true
    }
    if (d.state === 'EXPIRED') existing.state = 'EXPIRED'
    if (d.daysLeft < existing.daysLeft) existing.daysLeft = d.daysLeft
    if (!existing.expireAt && d.expireAt) existing.expireAt = d.expireAt
    if (!existing.registrar && d.registrar) existing.registrar = d.registrar
    if (d.manualExpire) existing.manualExpire = true
  }
  return [...byRoot.values()].sort((a, b) => {
    if (a.daysLeft !== b.daysLeft) return a.daysLeft - b.daysLeft
    if (a.state !== b.state) return a.state === 'EXPIRED' ? -1 : 1
    return a.rootDomain.localeCompare(b.rootDomain)
  })
})

function expiryRowClass({ row }: { row: { state: string } }): string {
  return row.state === 'EXPIRED' ? 'row-expired' : 'row-expiring'
}

function expiryDaysTagText(state: string, daysLeft: number): string {
  if (state === 'EXPIRED') {
    return daysLeft < 0
      ? t('overview.expiredDaysTag', { days: Math.abs(daysLeft) })
      : t('overview.expiredTag')
  }
  return t('overview.daysLeftTag', { days: Math.max(0, daysLeft) })
}

function sslExpiryTip(row: ExpiringCertRow): string {
  const parts: string[] = []
  if (row.notAfter) parts.push(`${t('overview.columnExpireAt')}: ${row.notAfter}`)
  if (row.issuer) parts.push(t('overview.sslTooltipIssuer', { issuer: row.issuer }))
  return parts.join(' · ')
}

function openExpiringCert(row: ExpiringCertRow) {
  openDetail(row.monitorId)
}

function openExpiringDomain(row: ExpiringDomainRow) {
  openDetail(row.primaryMonitorId)
}

function domainMonitorNames(row: ExpiringDomainRow): string {
  return row.monitors.map((x) => x.name).join(', ')
}

function domainExpiryTip(row: ExpiringDomainRow): string {
  const parts: string[] = []
  if (row.expireAt) parts.push(`${t('overview.columnExpireAt')}: ${row.expireAt}`)
  if (row.registrar) parts.push(t('overview.domainTooltipRegistrar', { registrar: row.registrar }))
  if (row.monitors.length) {
    parts.push(t('overview.domainTooltipMonitors', { names: domainMonitorNames(row) }))
  }
  return parts.join(' · ')
}

// 按分组聚合:命名分组按名称排序在前,未分组(空)殿后。
// 组内按严重度重排(见 sortBySeverity):分组是"这些监控归谁管"的容器,
// 排序回答"组里谁最需要先看",两者互不冲突,故不取消分组。
const groupedItems = computed(() => {
  const byGroup = new Map<string, OverviewItem[]>()
  for (const m of items.value) {
    const key = m.group?.trim() || ''
    const arr = byGroup.get(key)
    if (arr) arr.push(m)
    else byGroup.set(key, [m])
  }
  const named = [...byGroup.keys()].filter((k) => k).sort()
  const order = byGroup.has('') ? [...named, ''] : named
  return order.map((key) => ({
    key: key || '__ungrouped__',
    name: key || t('common.ungrouped'),
    items: sortBySeverity(byGroup.get(key) ?? []),
  }))
})

function pct(part: number, total: number): string {
  if (total <= 0 || part <= 0) return '0%'
  return `${Math.max(2, Math.round((part / total) * 1000) / 10)}%`
}
</script>

<template>
  <div v-loading="loading" class="um-page overview-page">
    <div class="um-page-head">
      <div class="um-page-title-wrap">
        <span class="um-page-icon"><UmIcon name="overview" :size="18" /></span>
        <h2 class="um-page-title">{{ t('nav.overview') }}</h2>
      </div>
      <div class="um-page-actions">
        <el-button @click="() => loadSnapshot()">
          <UmIcon name="refresh" :size="14" />
          <span>{{ t('common.refresh') }}</span>
        </el-button>
      </div>
    </div>

    <div class="stats-row">
      <el-card shadow="never" class="stats-card">
        <template #header>
          <div class="stats-head">
            <UmIcon name="agents" :size="16" class="head-ico" />
            <b>{{ t('nav.agents') }}</b>
            <span class="stats-total">{{ t('overview.totalCount', { count: nodeCounts.total }) }}</span>
          </div>
        </template>
        <div class="stats stats-2">
          <div class="stat stat-tile is-ok">
            <span class="stat-val ok um-tabular">{{ nodeCounts.online }}</span>
            <span class="stat-lbl">{{ t('common.online') }}</span>
          </div>
          <div class="stat stat-tile is-warn">
            <span class="stat-val off um-tabular">{{ nodeCounts.offline }}</span>
            <span class="stat-lbl">{{ t('common.offline') }}</span>
          </div>
        </div>
        <div class="health-bar" aria-hidden="true">
          <span class="seg ok" :style="{ width: pct(nodeCounts.online, nodeCounts.total) }" />
          <span class="seg off" :style="{ width: pct(nodeCounts.offline, nodeCounts.total) }" />
        </div>
      </el-card>

      <el-card shadow="never" class="stats-card">
        <template #header>
          <div class="stats-head">
            <UmIcon name="monitors" :size="16" class="head-ico" />
            <b>{{ t('nav.monitors') }}</b>
            <span class="stats-total">{{ t('overview.totalCount', { count: monitorCounts.total }) }}</span>
          </div>
        </template>
        <div class="stats stats-4">
          <div class="stat stat-tile is-ok">
            <span class="stat-val ok um-tabular">{{ monitorCounts.up }}</span>
            <span class="stat-lbl">{{ t('overview.statUp') }}</span>
          </div>
          <div class="stat stat-tile is-bad" :class="{ 'has-alert': monitorCounts.down > 0 }">
            <span class="stat-val bad um-tabular">{{ monitorCounts.down }}</span>
            <span class="stat-lbl">{{ t('overview.statDown') }}</span>
          </div>
          <div class="stat stat-tile is-muted">
            <span class="stat-val unknown um-tabular">{{ monitorCounts.unknown }}</span>
            <span class="stat-lbl">{{ t('overview.statUnknown') }}</span>
          </div>
          <div class="stat stat-tile is-paused" :title="t('overview.pausedHint')">
            <span class="stat-val paused um-tabular">{{ monitorCounts.paused }}</span>
            <span class="stat-lbl">{{ t('overview.statPaused') }}</span>
          </div>
        </div>
        <div class="health-bar" aria-hidden="true">
          <span class="seg ok" :style="{ width: pct(monitorCounts.up, monitorCounts.total) }" />
          <span class="seg bad" :style="{ width: pct(monitorCounts.down, monitorCounts.total) }" />
          <span class="seg unknown" :style="{ width: pct(monitorCounts.unknown, monitorCounts.total) }" />
          <span class="seg paused" :style="{ width: pct(monitorCounts.paused, monitorCounts.total) }" />
        </div>
      </el-card>
    </div>

    <div class="expiry-row">
      <el-card shadow="never" class="expiry-card">
        <template #header>
          <div class="stats-head">
            <UmIcon name="shield" :size="16" class="head-ico" />
            <b>{{ t('overview.expiringSslTitle') }}</b>
            <span class="stats-total um-tabular" :class="{ 'is-alert': expiringCerts.length > 0 }">
              {{ t('overview.expiringCount', { count: expiringCerts.length }) }}
            </span>
          </div>
        </template>
        <el-table
          :data="expiringCerts"
          size="small"
          max-height="260"
          :empty-text="t('overview.expiringSslEmpty')"
          :row-class-name="expiryRowClass"
          @row-click="openExpiringCert"
        >
          <el-table-column :label="t('overview.columnMonitor')" min-width="180">
            <template #default="{ row }">
              <div class="expiry-cell">
                <span class="expiry-dot" :class="row.state === 'EXPIRED' ? 'expired' : 'expiring'" />
                <div class="expiry-main">
                  <span class="expiry-name" :title="row.name">{{ row.name }}</span>
                  <span v-if="row.target" class="expiry-sub um-mono" :title="row.target">{{ row.target }}</span>
                </div>
              </div>
            </template>
          </el-table-column>
          <el-table-column :label="t('overview.columnExpireAt')" width="164">
            <template #default="{ row }">
              <span class="change-time um-mono um-tabular">{{ row.notAfter || t('common.none') }}</span>
            </template>
          </el-table-column>
          <el-table-column :label="t('overview.columnDaysLeft')" width="118">
            <template #default="{ row }">
              <div @mouseleave="hideTip">
                <el-tag
                  size="small"
                  disable-transitions
                  :type="row.state === 'EXPIRED' ? 'danger' : 'warning'"
                  @mouseenter="sslExpiryTip(row) && showTip($event.currentTarget, sslExpiryTip(row))"
                >
                  {{ expiryDaysTagText(row.state, row.daysLeft) }}
                </el-tag>
              </div>
            </template>
          </el-table-column>
        </el-table>
      </el-card>

      <el-card shadow="never" class="expiry-card">
        <template #header>
          <div class="stats-head">
            <UmIcon name="globe" :size="16" class="head-ico" />
            <b>{{ t('overview.expiringDomainTitle') }}</b>
            <span class="stats-total um-tabular" :class="{ 'is-alert': expiringDomains.length > 0 }">
              {{ t('overview.expiringCount', { count: expiringDomains.length }) }}
            </span>
          </div>
        </template>
        <el-table
          :data="expiringDomains"
          size="small"
          max-height="260"
          :empty-text="t('overview.expiringDomainEmpty')"
          :row-class-name="expiryRowClass"
          @row-click="openExpiringDomain"
        >
          <el-table-column :label="t('overview.columnDomain')" min-width="180">
            <template #default="{ row }">
              <div class="expiry-cell">
                <span class="expiry-dot" :class="row.state === 'EXPIRED' ? 'expired' : 'expiring'" />
                <div class="expiry-main">
                  <div class="expiry-domain-line">
                    <span class="expiry-name um-mono" :title="row.rootDomain">{{ row.rootDomain }}</span>
                    <el-tag v-if="row.manualExpire" size="small" type="info" effect="plain" disable-transitions>
                      {{ t('overview.manualTag') }}
                    </el-tag>
                  </div>
                  <span
                    class="expiry-sub"
                    :title="domainMonitorNames(row)"
                  >
                    {{ row.monitors.length > 1 ? t('overview.linkedMonitors', { count: row.monitors.length }) : row.monitors[0]?.name }}
                  </span>
                </div>
              </div>
            </template>
          </el-table-column>
          <el-table-column :label="t('overview.columnExpireAt')" width="164">
            <template #default="{ row }">
              <span class="change-time um-mono um-tabular">{{ row.expireAt || t('common.none') }}</span>
            </template>
          </el-table-column>
          <el-table-column :label="t('overview.columnDaysLeft')" width="118">
            <template #default="{ row }">
              <div @mouseleave="hideTip">
                <el-tag
                  size="small"
                  disable-transitions
                  :type="row.state === 'EXPIRED' ? 'danger' : 'warning'"
                  @mouseenter="domainExpiryTip(row) && showTip($event.currentTarget, domainExpiryTip(row))"
                >
                  {{ expiryDaysTagText(row.state, row.daysLeft) }}
                </el-tag>
              </div>
            </template>
          </el-table-column>
        </el-table>
      </el-card>
    </div>

    <el-card shadow="never" class="changes-card">
      <template #header>
        <div class="stats-head">
          <UmIcon name="clock" :size="16" class="head-ico" />
          <b>{{ t('monitorDetail.stateChangesTitle') }}</b>
          <span class="stats-total">{{ t('overview.recentChangesTip', { count: changes.length }) }}</span>
        </div>
      </template>
      <el-table
        :data="changes"
        size="small"
        :empty-text="t('overview.recentChangesEmpty')"
        :row-class-name="changeRowClass"
        @row-click="openChange"
      >
        <!-- 监控名与"报错 / 恢复"放在同一格:这两件事必须挨着,扫一眼就知道刚发生了什么
             (原先"变动"是最右一列,名称在最左,中间隔着宽度自适应的列,方向要来回找)。
             标签只写结论,完整翻转(UP → DOWN)放进悬停提示,不在列里读箭头。
              「恢复」标签右边再跟着一张本次报警的持续时长卡 —— 它属于"刚发生了什么"
              这件事的一部分(挂了 5 分钟 vs 挂了 5 小时,处置复盘完全两回事),
              放在别处又得来回找。 -->
        <el-table-column :label="t('overview.columnMonitor')" min-width="280">
          <template #default="{ row }">
            <div class="change-cell" @mouseleave="hideTip">
              <span class="change-dot" :class="row.toState === 'DOWN' ? 'down' : 'up'" />
              <!-- 名称过长时省略,原生 title 保留全名(标签与圆点不参与收缩)。 -->
              <span class="change-name" :title="row.monitorName">{{ row.monitorName }}</span>
              <el-tag
                size="small"
                disable-transitions
                :type="row.toState === 'DOWN' ? 'danger' : 'success'"
                @mouseenter="showTip($event.currentTarget, t('overview.changeFromTo', { from: row.fromState, to: row.toState }))"
              >
                {{ row.toState === 'DOWN' ? t('overview.changeDown') : t('overview.changeUp') }}
              </el-tag>
              <!-- 报警持续时长:只有恢复行有值(后端在恢复落记录时算好)。报错行不显示 ——
                   "要挂多久"在报错那一刻没人知道;恢复却没有时长(监控开局就是 DOWN、
                   配对记录被删)同样不显示,免得编出一个 0 秒。
                   悬停提示说清这个数从哪算起(判报警 → 恢复),两张表同一条提示。 -->
              <el-tag
                v-if="changeDuration(row)"
                size="small"
                type="info"
                effect="plain"
                disable-transitions
                class="duration-tag"
                @mouseenter="showTip($event.currentTarget, t('common.alertDurationTip'))"
              >
                {{ t('common.durationTag', { duration: changeDuration(row) }) }}
              </el-tag>
            </div>
          </template>
        </el-table-column>
        <el-table-column prop="changedAt" :label="t('overview.columnChangedAt')" width="176">
          <template #default="{ row }">
            <span class="change-time um-mono um-tabular">{{ row.changedAt }}</span>
          </template>
        </el-table-column>
        <el-table-column :label="t('overview.columnMetric')" width="144">
          <template #default="{ row }">
            <!-- 这张表混着各种类型:成功率监控显示本次成功率,下载速度监控显示本轮平均速度。 -->
            <span v-if="changeMetricText(row) != null" class="change-metric um-tabular">{{ changeMetricText(row) }}</span>
            <span v-else class="text-faint">{{ t('common.none') }}</span>
          </template>
        </el-table-column>
      </el-table>
    </el-card>

    <div v-if="!loading && items.length === 0" class="um-surface empty-box">
      <el-empty :description="emptyText" />
    </div>

    <div v-for="g in groupedItems" :key="g.key" class="group-wrap">
      <el-card shadow="never" class="group-card">
        <template #header>
          <div class="group-head">
            <span class="group-bar" />
            <b>{{ g.name }}</b>
            <span class="group-count um-tabular">
              {{ t('overview.groupMonitorCount', { count: g.items.length }) }}
            </span>
          </div>
        </template>
        <div class="mon-grid">
          <div
            v-for="m in g.items"
            :key="m.id"
            v-memo="[
              m.name,
              m.type,
              m.url,
              m.period,
              cardState(m),
              m.availability24h,
              m.availability7d,
              m.availability30d,
              lastMetricText(m),
              m.latencyMs,
              m.agents,
              m.cert?.state,
              m.cert?.daysLeft,
              m.domain?.state,
              m.domain?.daysLeft,
              i18nLocale,
              agentsStore.version,
            ]"
            class="mon-card"
            :class="`state-${cardState(m).toLowerCase()}`"
            @click="openDetail(m.id)"
          >
            <div class="card-head">
              <span class="dot" :class="cardState(m).toLowerCase()" />
              <b :title="m.name">{{ m.name }}</b>
              <el-tag
                v-if="m.cert && (m.cert.state === 'EXPIRED' || m.cert.state === 'EXPIRING' || m.cert.state === 'ERROR' || (m.type === 'ssl' && m.cert.state === 'OK'))"
                size="small"
                disable-transitions
                :type="m.cert.state === 'OK' ? 'success' : (m.cert.state === 'EXPIRING' ? 'warning' : 'danger')"
                class="card-state-tag"
              >
                {{ m.cert.state === 'EXPIRED' ? t('monitors.certTagExpired') : m.cert.state === 'ERROR' ? t('monitors.certTagError') : t('monitors.certTag', { days: m.cert.daysLeft }) }}
              </el-tag>
              <el-tag
                v-if="m.domain && (m.domain.state === 'EXPIRED' || m.domain.state === 'EXPIRING' || m.domain.state === 'ERROR' || (m.type === 'domain' && m.domain.state === 'OK'))"
                size="small"
                disable-transitions
                :type="m.domain.state === 'OK' ? 'success' : (m.domain.state === 'EXPIRING' ? 'warning' : 'danger')"
                class="card-state-tag"
              >
                {{ m.domain.state === 'EXPIRED' ? t('monitors.domainTagExpired') : m.domain.state === 'ERROR' ? t('monitors.domainTagError') : t('monitors.domainTag', { days: m.domain.daysLeft }) }}
              </el-tag>
              <el-tag
                size="small"
                disable-transitions
                :type="stateMap[cardState(m)]?.type || 'info'"
                class="card-state-tag"
              >
                {{ stateMap[cardState(m)]?.text || cardState(m) }}
              </el-tag>
            </div>

            <div class="card-sub" :title="`${m.type.toUpperCase()} · ${m.url}`">
              <span class="proto-badge">{{ m.type.toUpperCase() }}</span>
              <span v-if="m.url" class="sub-url um-mono">{{ m.url }}</span>
              <span class="sub-period um-tabular">{{ t('overview.everyPeriod', { period: m.period }) }}</span>
            </div>

            <div class="card-metrics um-tabular">
              <div>
                <div class="val-line">
                  <span class="val">{{ m.availability24h ?? '—' }}</span><span class="unit">%</span>
                </div>
                <span class="lbl">{{ t('overview.availability24h') }}</span>
              </div>
              <div>
                <div class="val-line">
                  <span class="val">{{ m.availability7d ?? '—' }}</span><span class="unit">%</span>
                </div>
                <span class="lbl">{{ t('overview.availability7d') }}</span>
              </div>
              <div>
                <div class="val-line">
                  <span class="val">{{ m.availability30d ?? '—' }}</span><span class="unit">%</span>
                </div>
                <span class="lbl">{{ t('overview.availability30d') }}</span>
              </div>
              <div>
                <div class="val-line">
                  <span class="val">{{ lastMetricText(m) }}</span><span v-if="m.type !== 'download'" class="unit">%</span>
                </div>
                <span class="lbl">{{ m.type === 'download' ? t('overview.lastSpeed') : t('overview.lastSuccessRate') }}</span>
              </div>
              <div>
                <div class="val-line">
                  <span class="val">{{ m.latencyMs || '—' }}</span><span class="unit">ms</span>
                </div>
                <span class="lbl">{{ t('overview.lastLatency') }}</span>
              </div>
            </div>

            <div v-if="m.agents?.length" class="card-agents" @mouseleave="hideTip">
              <span
                v-for="a in m.agents"
                :key="a.agentId"
                class="adot"
                :class="{ bad: !a.ok }"
                @mouseenter="showAgentTip($event.currentTarget, a)"
              >{{ agentName(a.agentId) }}</span>
            </div>
          </div>
        </div>
      </el-card>
    </div>

    <el-tooltip
      v-if="tipTarget !== null"
      :visible="tipTarget !== null"
      :virtual-ref="tipTarget"
      virtual-triggering
      placement="top"
      :content="tipContent"
    />
  </div>
</template>

<style scoped>
.stats-row {
  display: grid;
  grid-template-columns: minmax(280px, 1fr) minmax(0, 2fr);
  gap: 16px;
}

@media (max-width: 960px) {
  .stats-row {
    grid-template-columns: 1fr;
  }
}

.stats-card :deep(.el-card__header) {
  padding: 14px 18px;
  background: #ffffff;
}

.stats-card :deep(.el-card__body) {
  padding: 14px 18px 16px;
}

.stats-head {
  display: flex;
  align-items: center;
  gap: 8px;
}

.head-ico {
  color: var(--el-color-primary);
}

.stats-head b {
  font-size: 14.5px;
  font-weight: 600;
  color: var(--um-text-strong);
}

.stats-total {
  margin-left: auto;
  font-size: 12px;
  font-weight: 500;
  color: var(--um-text-muted);
  background: var(--um-bg-subtle);
  border: 1px solid var(--um-border-subtle);
  padding: 2px 8px;
  border-radius: 999px;
}

.stats {
  display: grid;
  gap: 10px;
}

.stats-2 {
  grid-template-columns: repeat(2, minmax(0, 1fr));
}

.stats-4 {
  grid-template-columns: repeat(4, minmax(0, 1fr));
}

@media (max-width: 640px) {
  .stats-4 {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

.stat {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  padding: 10px 13px;
  border-radius: 10px;
  background: var(--um-bg-subtle);
  border: 1px solid var(--um-border-subtle);
  transition: border-color 0.15s ease, background-color 0.15s ease;
}

.stat-tile.is-ok {
  background: linear-gradient(180deg, rgba(236, 253, 245, 0.6) 0%, rgba(248, 250, 252, 0.7) 100%);
  border-color: rgba(16, 185, 129, 0.18);
}

.stat-tile.is-bad.has-alert {
  background: linear-gradient(180deg, rgba(254, 242, 242, 0.85) 0%, rgba(254, 226, 226, 0.35) 100%);
  border-color: rgba(239, 68, 68, 0.3);
}

.stat-val {
  font-size: 26px;
  font-weight: 700;
  line-height: 1.15;
  letter-spacing: -0.02em;
}

.stat-lbl {
  font-size: 12px;
  font-weight: 500;
  color: var(--um-text-muted);
  margin-top: 4px;
}

.stat-val.ok {
  color: var(--um-up);
}
.stat-val.bad {
  color: var(--um-down);
}
.stat-val.unknown {
  color: #64748b;
}
.stat-val.paused {
  color: #94a3b8;
}
.stat-val.off {
  color: var(--um-breach);
}

.health-bar {
  display: flex;
  height: 5px;
  margin-top: 12px;
  border-radius: 999px;
  background: #edf2f7;
  overflow: hidden;
  gap: 2px;
}

.health-bar .seg {
  height: 100%;
  border-radius: 999px;
  transition: width 0.3s ease;
}
.health-bar .seg.ok {
  background: var(--um-up);
}
.health-bar .seg.bad {
  background: var(--um-down);
}
.health-bar .seg.off {
  background: var(--um-breach);
}
.health-bar .seg.unknown {
  background: #94a3b8;
}
.health-bar .seg.paused {
  background: #cbd5e1;
}

/* 即将到期的 SSL / 域名双栏列表:紧跟顶部汇总,与最近状态变动保持同一视觉语言。 */
.expiry-row {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  align-items: start;
  gap: 16px;
}

@media (max-width: 1100px) {
  .expiry-row {
    grid-template-columns: 1fr;
  }
}

.expiry-card :deep(.el-card__header) {
  padding: 14px 18px;
  background: #ffffff;
}

.expiry-card :deep(.el-card__body) {
  padding: 0;
}

.expiry-card :deep(.el-table__row) {
  cursor: pointer;
}

.expiry-card :deep(.el-table__row.row-expired td:first-child) {
  box-shadow: inset 3px 0 0 var(--um-down);
}

.expiry-card :deep(.el-table__row.row-expiring td:first-child) {
  box-shadow: inset 3px 0 0 var(--um-breach);
}

/* 末行紧贴卡片底边，色条沿 1px 边框的内侧圆角收尾。 */
.expiry-card :deep(.el-table__inner-wrapper::before),
.changes-card :deep(.el-table__inner-wrapper::before) {
  display: none;
}

.expiry-card :deep(.el-table__row:last-child td),
.changes-card :deep(.el-table__row:last-child td) {
  border-bottom: 0;
}

.expiry-card :deep(.el-table__row:last-child td:first-child),
.changes-card :deep(.el-table__row:last-child td:first-child) {
  border-bottom-left-radius: calc(var(--um-radius-lg) - 1px);
}

.stats-total.is-alert {
  color: var(--um-down);
  background: rgba(254, 242, 242, 0.9);
  border-color: rgba(239, 68, 68, 0.28);
}

.expiry-cell {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.expiry-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex: none;
}

.expiry-dot.expired {
  background: var(--um-down);
}

.expiry-dot.expiring {
  background: var(--um-breach);
}

.expiry-main {
  display: flex;
  flex-direction: column;
  min-width: 0;
  gap: 1px;
}

.expiry-domain-line {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}

.expiry-name {
  font-weight: 600;
  color: var(--um-text-strong);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.expiry-sub {
  font-size: 11.5px;
  color: var(--um-text-muted);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

/* 最近状态变动记录:紧跟顶部汇总,是"刚刚发生了什么"的第一落点。 */
.changes-card :deep(.el-card__header) {
  padding: 14px 18px;
}

.changes-card :deep(.el-card__body) {
  padding: 0;
}

/* 点一行进该监控详情(卡片列表里看不到的暂停监控,也从这里进得去)。 */
.changes-card :deep(.el-table__row) {
  cursor: pointer;
}

/* 整行左侧色条:红=报错、绿=恢复(与名称旁的状态点/标签同色)。 */
.changes-card :deep(.el-table__row.row-down td:first-child) {
  box-shadow: inset 3px 0 0 var(--um-down);
}
.changes-card :deep(.el-table__row.row-up td:first-child) {
  box-shadow: inset 3px 0 0 var(--um-up);
}

/* 监控名 + 状态点 + 结论标签挤在一格:名称过长时省略,标签与圆点不参与收缩。
   刻意**不加 flex-wrap**:加了之后浏览器按"内容原宽"决定换行,长监控名会把
   「恢复 + 持续时长」两张卡顶到第二行(名称明明可以省略号收掉)。不换行 + 名称
   min-width:0 收起,才是这一格原本的语义;标签 flex:none 保证它们先于名称被保住。 */
.change-cell {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.change-cell > .el-tag {
  flex: none;
}

/* 时长卡:等宽数字(时长在表里成列时才不会跳),颜色更淡 ——
   它是补充信息,不抢「报错 / 恢复」这个结论的注意力。 */
.duration-tag {
  flex: none;
  font-variant-numeric: tabular-nums;
}

.change-name {
  font-weight: 600;
  color: var(--um-text-strong);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.change-dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex: none;
}
.change-dot.up {
  background: var(--um-up);
  box-shadow: 0 0 0 3px rgba(16, 185, 129, 0.16);
}
.change-dot.down {
  background: var(--um-down);
  box-shadow: 0 0 0 3px rgba(239, 68, 68, 0.16);
}

.change-time {
  font-size: 12.5px;
  color: var(--um-text-muted);
}

.change-metric {
  font-weight: 600;
  color: var(--um-text-body);
}

.text-faint {
  color: var(--um-text-faint);
}

.empty-box {
  padding: 28px 16px;
}

.group-card :deep(.el-card__header) {
  padding: 13px 18px;
  background: linear-gradient(180deg, #ffffff 0%, #f8fafc 100%);
}

.group-card :deep(.el-card__body) {
  padding: 16px 18px;
}

.group-head {
  display: flex;
  align-items: center;
  gap: 9px;
}

.group-bar {
  width: 3.5px;
  height: 15px;
  border-radius: 999px;
  background: var(--el-color-primary);
}

.group-head b {
  font-size: 15px;
  font-weight: 600;
  color: var(--um-text-strong);
}

.group-count {
  font-size: 12px;
  font-weight: 500;
  color: var(--um-text-muted);
  background: #eef2f6;
  padding: 2px 8px;
  border-radius: 999px;
}

.mon-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(330px, 1fr));
  gap: 14px;
}

.mon-card {
  position: relative;
  display: flex;
  flex-direction: column;
  padding: 15px 16px 14px;
  border-radius: 12px;
  background: #ffffff;
  border: 1px solid var(--um-border);
  box-shadow: 0 1px 2px rgba(15, 23, 42, 0.03);
  cursor: pointer;
  overflow: hidden;
  transition: border-color 0.15s ease, box-shadow 0.15s ease;
}

.mon-card::before {
  content: '';
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  height: 3px;
  background: var(--um-unknown);
  opacity: 0.85;
}

.mon-card.state-up::before {
  background: var(--um-up);
}
.mon-card.state-breach::before {
  background: var(--um-breach);
}
.mon-card.state-down {
  border-color: rgba(239, 68, 68, 0.38);
  background: linear-gradient(180deg, rgba(254, 242, 242, 0.45) 0%, #ffffff 42%);
}
.mon-card.state-down::before {
  background: var(--um-down);
  opacity: 1;
}

.mon-card:hover {
  border-color: #94a3b8;
  box-shadow: var(--um-shadow-md);
}

.mon-card.state-down:hover {
  border-color: rgba(239, 68, 68, 0.6);
}

.card-head {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.card-head b {
  font-size: 14.5px;
  font-weight: 600;
  color: var(--um-text-strong);
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.card-state-tag {
  margin-left: auto;
  flex: none;
  font-weight: 600;
}

.dot {
  width: 9px;
  height: 9px;
  border-radius: 50%;
  background: var(--um-unknown);
  flex: none;
}
.dot.up {
  background: var(--um-up);
  box-shadow: 0 0 0 3px rgba(16, 185, 129, 0.18);
}
/* 黄色预警:低于阈值但还没判 DOWN */
.dot.breach {
  background: var(--um-breach);
  box-shadow: 0 0 0 3px rgba(245, 158, 11, 0.2);
}
.dot.down {
  background: var(--um-down);
  box-shadow: 0 0 0 3px rgba(239, 68, 68, 0.22);
}
.dot.unknown {
  background: var(--um-unknown);
}
.dot.paused {
  background: #cbd5e1;
}

.card-sub {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 8px 0 12px;
  min-width: 0;
  font-size: 12px;
  color: var(--um-text-muted);
}

.proto-badge {
  flex: none;
  padding: 1px 6px;
  border-radius: 4px;
  background: #f1f5f9;
  border: 1px solid #e2e8f0;
  color: #475569;
  font-size: 10.5px;
  font-weight: 700;
  letter-spacing: 0.03em;
}

.sub-url {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
  color: var(--um-text-muted);
}

.sub-period {
  flex: none;
  margin-left: auto;
  font-size: 11.5px;
  color: var(--um-text-faint);
}

/* 三个可用率窗口一行、成功率/延时第二行:固定三列网格让每张卡片高度一致。 */
.card-metrics {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 8px 10px;
  padding: 10px 12px;
  border-radius: 9px;
  background: #f8fafc;
  border: 1px solid var(--um-border-subtle);
}

.card-metrics > div {
  min-width: 0;
  display: flex;
  flex-direction: column;
}

.val-line {
  display: flex;
  align-items: baseline;
  gap: 2px;
  min-width: 0;
}

.card-metrics .val {
  font-size: 16.5px;
  font-weight: 700;
  color: var(--um-text-strong);
  line-height: 1.25;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.card-metrics .unit {
  font-size: 11.5px;
  font-weight: 500;
  color: var(--um-text-muted);
}

.card-metrics .lbl {
  font-size: 11px;
  color: var(--um-text-muted);
  margin-top: 2px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.card-agents {
  display: flex;
  gap: 6px;
  flex-wrap: wrap;
  margin-top: 10px;
}

.adot {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  font-size: 11.5px;
  font-weight: 500;
  color: var(--um-up-text);
  background: var(--um-up-bg);
  border: 1px solid var(--um-up-border);
  border-radius: 999px;
  padding: 1px 8px;
  line-height: 18px;
}

.adot::before {
  content: '';
  width: 5px;
  height: 5px;
  border-radius: 50%;
  background: var(--um-up);
  flex: none;
}

.adot.bad {
  color: var(--um-down-text);
  background: var(--um-down-bg);
  border-color: var(--um-down-border);
}

.adot.bad::before {
  background: var(--um-down);
}
</style>
