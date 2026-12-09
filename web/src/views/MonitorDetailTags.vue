<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'

/**
 * MonitorDetailTags 是监控详情里"标题旁那一组标签"(分组 / 反转 / IP 协议族 / JSON 断言 /
 * 启用状态 + 摘要)。弹窗的头部与独立详情页的 el-page-header 共用它,两处的标签口径
 * 与顺序不会漂移。
 *
 * monitor 由外层在详情数据到位后传进来(null = 还在加载,什么都不渲染)。
 */
const props = defineProps<{ monitor: Record<string, any> | null }>()

const { t } = useI18n()

const isDownload = computed(() => props.monitor?.type === 'download')
const isPush = computed(() => props.monitor?.type === 'push')
const speedUnit = computed<string>(() => props.monitor?.speedUnit || 'KB/s')

// 证书到期标签(支持 OK / EXPIRING / EXPIRED / ERROR)。
const certTag = computed(() => {
  const m = props.monitor
  if (!m || !m.certCheck) return null
  const st = m.cert?.state || m.certState || ''
  if (!st) return null
  const days = m.cert?.daysLeft ?? m.certDays ?? 0
  const notAfter = m.cert?.notAfter || m.certNotAfter || ''
  const err = m.cert?.error || ''
  if (st === 'EXPIRED' || (st === 'EXPIRING' && days < 0)) {
    return { type: 'danger' as const, text: t('monitorDetail.certTagExpired'), tip: t('monitorDetail.certTipExpired', { notAfter }) }
  }
  if (st === 'ERROR') {
    return { type: 'danger' as const, text: t('monitorDetail.certTagError'), tip: t('monitorDetail.certTipError', { error: err }) }
  }
  if (st === 'EXPIRING') {
    return { type: 'warning' as const, text: t('monitorDetail.certTag', { days }), tip: t('monitorDetail.certTip', { days, notAfter, threshold: m.certExpiryDays ?? 7 }) }
  }
  if (st === 'OK') {
    return { type: 'success' as const, text: t('monitorDetail.certTag', { days }), tip: t('monitorDetail.certTip', { days, notAfter, threshold: m.certExpiryDays ?? 7 }) }
  }
  return null
})

// 域名到期标签(支持 OK / EXPIRING / EXPIRED / ERROR)。
const domainTag = computed(() => {
  const m = props.monitor
  if (!m || (!m.domainCheck && m.type !== 'domain')) return null
  const d = m.domain
  if (!d || !d.state) return null
  const root = d.rootDomain || m.rootDomain || ''
  const days = d.daysLeft ?? 0
  const expireAt = d.expireAt || ''
  if (d.state === 'EXPIRED') {
    return { type: 'danger' as const, text: t('monitorDetail.domainTagExpired'), tip: t('monitorDetail.domainTipExpired', { root, expireAt }) }
  }
  if (d.state === 'ERROR') {
    return { type: 'danger' as const, text: t('monitorDetail.domainTagError'), tip: t('monitorDetail.domainTipError', { root, error: d.error || '' }) }
  }
  if (d.state === 'EXPIRING') {
    return { type: 'warning' as const, text: t('monitorDetail.domainTag', { days }), tip: t('monitorDetail.domainTip', { root, days, expireAt, threshold: m.domainExpiryDays ?? 30 }) }
  }
  if (d.state === 'OK') {
    return { type: 'success' as const, text: t('monitorDetail.domainTag', { days }), tip: t('monitorDetail.domainTip', { root, days, expireAt, threshold: m.domainExpiryDays ?? 30 }) }
  }
  return null
})

// operatorLabel 把 JSON 断言的比较方式转成当前语言的展示(与后端 checkconfig 取值一致)。
function operatorLabel(op: string): string {
  const labels: Record<string, string> = {
    '==': t('monitorForm.operators.eq'),
    '!=': t('monitorForm.operators.neq'),
    contains: t('monitorForm.operators.contains'),
    '>': t('monitorForm.operators.gt'),
    '>=': t('monitorForm.operators.gte'),
    '<': t('monitorForm.operators.lt'),
    '<=': t('monitorForm.operators.lte'),
  }
  return labels[op] || op || t('monitorForm.operators.eq')
}
</script>

<template>
  <div v-if="monitor" class="detail-tags">
    <el-tag v-if="monitor.group" type="info" size="small" disable-transitions>
      {{ t('monitorDetail.groupTag', { group: monitor.group }) }}
    </el-tag>
    <el-tooltip v-if="monitor.invertMode"
      :content="t('monitorDetail.invertTip')" placement="top">
      <el-tag type="warning" size="small" disable-transitions>{{ t('monitorDetail.invertTag') }}</el-tag>
    </el-tooltip>
    <!-- 非 auto 才显示:auto 是默认值,标出来只是噪声。 -->
    <el-tooltip v-if="monitor.ipVersion && monitor.ipVersion !== 'auto'"
      :content="t('monitorDetail.ipVersionTip')" placement="top">
      <el-tag type="info" size="small" effect="plain" disable-transitions>
        {{ monitor.ipVersion.toUpperCase() }}
      </el-tag>
    </el-tooltip>
    <el-tooltip v-if="monitor.jsonPath"
      :content="t('monitorDetail.jsonAssertTip', {
        path: monitor.jsonPath,
        operator: operatorLabel(monitor.jsonPathOperator),
      })"
      placement="top">
      <el-tag type="warning" size="small" disable-transitions>
        {{ t('monitorDetail.jsonAssertTag', {
          path: monitor.jsonPath,
          operator: operatorLabel(monitor.jsonPathOperator),
          expected: monitor.jsonAssertExpected,
        }) }}
      </el-tag>
    </el-tooltip>
    <!-- 证书与域名到期状态标签 -->
    <el-tooltip v-if="certTag" :content="certTag.tip" placement="top">
      <el-tag :type="certTag.type" size="small" disable-transitions>
        {{ certTag.text }}
      </el-tag>
    </el-tooltip>
    <el-tooltip v-if="domainTag" :content="domainTag.tip" placement="top">
      <el-tag :type="domainTag.type" size="small" disable-transitions>
        {{ domainTag.text }}
      </el-tag>
    </el-tooltip>
    <el-tag :type="monitor.enabled ? 'success' : 'info'" size="small" disable-transitions class="um-tabular">
      {{ t(monitor.enabled ? 'monitors.stateEnabled' : 'monitors.statePaused') }} · {{ monitor.type.toUpperCase() }} ·
      <!-- 下载速度监控的阈值是速度:带单位而不是 %;外部上报没有阈值可比,只报连续轮数。 -->
      {{ isPush
        ? t('monitorDetail.summaryPush', {
          period: monitor.period, consecutive: monitor.consecutive,
        })
        : isDownload
        ? t('monitorDetail.summarySpeed', {
          period: monitor.period, threshold: monitor.threshold,
          unit: speedUnit, consecutive: monitor.consecutive,
        })
        : t('monitorDetail.summary', {
          period: monitor.period, threshold: monitor.threshold, consecutive: monitor.consecutive,
        }) }}
    </el-tag>
  </div>
</template>

<style scoped>
.detail-tags {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}
</style>