import { ref } from 'vue'
import { http } from '../api/http'
import { onRealtime } from '../api/realtime'

export interface AlertMonitorItem {
  id: string
  enabled: boolean
  displayState?: string
}

/**
 * 全局告警计数(侧栏角标、顶栏胶囊、浏览器标签页 favicon 共用)。
 *
 * 为什么不再调 GET /overview、更不能在 round_finalized 时发 HTTP:
 *   - GET /overview 会为每个启用监控查最近轮、30 天小时聚合与节点结果,200+ 监控时
 *     单次响应接近 100KB、触发数百次 SQLite 查询;
 *   - round_finalized 每秒都会到达,若据此重拉 /overview 会造成持续的网络与主线程卡顿;
 *   - 告警计数只关心「enabled && displayState === 'DOWN'」,而所有状态变化事件
 *     (round_finalized / monitor_flipped / monitor_changed / monitors_changed /
 *      monitor_deleted / monitors_deleted)载荷里都已经带齐了最新 displayState 与 enabled。
 *
 * 因此这里用内存 Map 承接 WS 增量更新(0 HTTP 请求):
 *   - 总览页(/overview)与监控列表页(/monitors)拉取自身快照时顺带调用 syncAlertMonitors,
 *     零额外请求即可对齐;
 *   - 仅当直接停留在其它页面(节点/渠道/通知/设置/独立详情)时,才用轻量级的 GET /monitors
 *     做首次加载与兜底对齐。
 */
const stateById = new Map<string, { enabled: boolean; displayState: string }>()

export const alertCount = ref(0)
export const alertInitialized = ref(false)

let inflight: Promise<void> | null = null

function recompute() {
  let down = 0
  for (const item of stateById.values()) {
    if (item.enabled && item.displayState === 'DOWN') down++
  }
  if (alertCount.value !== down) {
    alertCount.value = down
  }
}

/** 用整表数据(来自 GET /overview 或 GET /monitors)对齐内存状态表。 */
export function syncAlertMonitors(rows: AlertMonitorItem[]) {
  stateById.clear()
  for (const row of rows) {
    if (!row?.id) continue
    stateById.set(row.id, {
      enabled: Boolean(row.enabled),
      displayState: row.displayState || 'UNKNOWN',
    })
  }
  alertInitialized.value = true
  recompute()
}

/** 局部更新一批监控的启用状态与展示状态(本地增改/批量操作或推送落地时同步)。 */
export function upsertAlertMonitors(rows: AlertMonitorItem[]) {
  if (!rows.length) return
  for (const row of rows) {
    if (!row?.id) continue
    const prev = stateById.get(row.id)
    stateById.set(row.id, {
      enabled: Boolean(row.enabled),
      displayState: row.displayState || prev?.displayState || 'UNKNOWN',
    })
  }
  recompute()
}

/** 移除已删除监控的状态项。 */
export function removeAlertMonitors(ids: string[]) {
  if (!ids.length) return
  let changed = false
  for (const id of ids) {
    if (stateById.delete(id)) changed = true
  }
  if (changed) recompute()
}

/** 轻量快照拉取(仅在不处于总览/监控列表页时兜底调用,单飞去重)。 */
export function fetchAlertSnapshot(): Promise<void> {
  if (inflight) return inflight
  inflight = (async () => {
    try {
      const rows = (await http.get('/monitors')) as unknown as AlertMonitorItem[]
      syncAlertMonitors(rows)
    } catch {
      // 网络瞬断时保留上一次已知计数,等待重连或下一轮兜底重试
    } finally {
      inflight = null
    }
  })()
  return inflight
}

/** 订阅 WS 事件就地更新告警计数(零 HTTP 请求);返回取消订阅函数。 */
export function bindAlertRealtime(): () => void {
  const offs = [
    onRealtime('round_finalized', (data) => {
      const p = data as { monitorId?: string; displayState?: string }
      if (!p?.monitorId || !p.displayState) return
      const cur = stateById.get(p.monitorId)
      if (cur && cur.displayState !== p.displayState) {
        cur.displayState = p.displayState
        recompute()
      }
    }),
    onRealtime('monitor_flipped', (data) => {
      const p = data as { monitorId?: string; displayState?: string }
      if (!p?.monitorId || !p.displayState) return
      const cur = stateById.get(p.monitorId)
      if (cur) {
        if (cur.displayState !== p.displayState) {
          cur.displayState = p.displayState
          recompute()
        }
      } else {
        stateById.set(p.monitorId, { enabled: true, displayState: p.displayState })
        recompute()
      }
    }),
    onRealtime('monitor_changed', (data) => {
      const m = data as AlertMonitorItem
      if (!m?.id) return
      stateById.set(m.id, {
        enabled: Boolean(m.enabled),
        displayState: m.displayState || 'UNKNOWN',
      })
      recompute()
    }),
    onRealtime('monitors_changed', (data) => {
      const list = (data as { monitors?: AlertMonitorItem[] })?.monitors
      if (!list?.length) return
      for (const m of list) {
        if (!m?.id) continue
        stateById.set(m.id, {
          enabled: Boolean(m.enabled),
          displayState: m.displayState || 'UNKNOWN',
        })
      }
      recompute()
    }),
    onRealtime('monitor_deleted', (data) => {
      const id = (data as { monitorId?: string })?.monitorId
      if (id && stateById.delete(id)) recompute()
    }),
    onRealtime('monitors_deleted', (data) => {
      const ids = (data as { monitorIds?: string[] })?.monitorIds
      if (!ids?.length) return
      let changed = false
      for (const id of ids) {
        if (stateById.delete(id)) changed = true
      }
      if (changed) recompute()
    }),
  ]
  return () => offs.forEach((off) => off())
}

export function resetAlertSummary() {
  stateById.clear()
  alertInitialized.value = false
  alertCount.value = 0
}
