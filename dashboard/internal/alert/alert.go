// Package alert 实现监控告警状态机(spec Q12/Q17):
// 轮次判定值低于阈值 ⇒ 破线轮;连续 N 个破线轮 ⇒ DOWN(翻转触发);
// DOWN 之后任一轮达标 ⇒ 恢复 UP(翻转触发);UNKNOWN 轮既不算破线也不恢复。
// 本包为纯函数,持久化与通知由调用方(dashboard/scheduler)负责。
//
// 判定值是**与监控阈值同单位的那个数**:成功率监控是本次成功率(0~100),
// 下载速度监控是本轮平均速度(KB/s)——两者都是"越低越差",故状态机不必知道监控类型
// (见 .scratch/download-speed-monitor/spec.md)。
package alert

import (
	"math"
	"time"
)

// RoundOutcome 定稿轮次对状态机的输入。
type RoundOutcome struct {
	Valid bool // false = UNKNOWN 轮(无有效样本),被状态机忽略
	// Value 是本轮判定值(成功率 % 或平均速度 KB/s),与监控阈值同单位比较。
	Value float64
	// SuccessRate 始终是本次成功率(成功样本 ÷ 有效样本):通知模板与展示要用它;
	// 下载速度监控里它表示"下载成功率(可下载率)",不参与阈值判定。
	SuccessRate float64
}

// Breached 轮次是否破线(判定值低于阈值)。
func (ro RoundOutcome) Breached(threshold float64) bool {
	return ro.Valid && ro.Value < threshold
}

// State 状态机持久化部分。
type State struct {
	AlertState  string // UP | DOWN
	Consecutive int    // 当前连续破线轮数
}

const (
	Up   = "UP"
	Down = "DOWN"
)

// Event 状态翻转事件(仅翻转时产生)。
type Event struct {
	Type string // DOWN | UP
	// RoundID 是触发翻转的那一轮:通知要据此列出各节点明细(本次结果按轮次关联)。
	// 由调用方(调度器)在 Apply 之后回填,alert 包自身不认识轮次。
	RoundID string
	// Value 是触发翻转那一轮的判定值(与监控阈值同单位):通知模板按监控类型
	// 把它展示成"本次成功率 x%"或"平均下载速度 x MB/s"。
	Value float64
	// SuccessRate 是触发翻转那一轮的本次成功率(见 RoundOutcome.SuccessRate)。
	SuccessRate float64
	// FromState / ChangedAt 是这次翻转留下的那条「状态变动记录」的字段
	// (翻转前的告警态、记录写入时间):与 RoundID 同款 —— 由调用方(调度器)在落记录
	// 时回填,alert 包自身不认识存储。总览页的变动流水要靠它们插一行。
	FromState string
	ChangedAt time.Time
	// DurationSec 是本次报警的持续秒数:仅恢复(UP)事件有值,由调用方(调度器)
	// 回查上一条 DOWN 记录算出 —— 与 FromState/ChangedAt 同款,alert 包不认识存储。
	// 0 = 没有可配对的报错记录(展示时按"无持续时长"处理)。
	DurationSec int64
}

const (
	EventDown = "DOWN"
	EventUp   = "UP"
	// EventCertExpiring / EventCertRenewed 是证书到期提醒的翻转事件(见 ApplyCert):
	// 与可用率告警(DOWN/UP)相互独立的一维,共用同一套渠道与投递记录。
	EventCertExpiring = "CERT_EXPIRING"
	EventCertRenewed  = "CERT_RENEWED"
)

// 证书到期提醒状态(与 store.CertStateXxx 同值;alert 包不认识存储,故就地重复)。
const (
	CertUnknown  = ""
	CertOK       = "OK"
	CertExpiring = "EXPIRING"
)

// CertEvent 证书提醒状态翻转/升级/重复/恢复事件。
type CertEvent struct {
	Type string // CERT_EXPIRING | CERT_RENEWED
	// NotAfter 是触发事件时观测到的证书到期时间;Days 是其距当时的剩余天数
	// (向下取整,可为负)。
	NotAfter time.Time
	Days     int
	// ThresholdDays 是监控配置的提醒阈值(天),渲染进通知正文。
	ThresholdDays int
	// 以下为增强元数据与重复/升级提醒字段。
	Severity     string
	Issuer       string
	Subject      string
	NotBefore    time.Time
	TLSVersion   string
	VerifyError  string
	AlertCount   int
	RepeatHours  int
	DurationSec  int64
	IsRepeat     bool
	IsEscalation bool
}

// CertDaysRemaining 证书剩余天数(**向下取整**)。notAfter 为零值时返回 0。
// 判定与展示共用它:floor 之后同一个数既用来比较阈值也用来写通知,两处不会互相矛盾。
//
// 必须用 math.Floor 而不是 int() 截断:刚过期几小时时 Sub 为负、除以 24 落在 (-1,0),
// int() 会截成 0(显示"证书 0 天"),只有 floor 才是 -1("已过期")。前端展示也用
// Math.floor,两边口径一致。
func CertDaysRemaining(notAfter, now time.Time) int {
	if notAfter.IsZero() {
		return 0
	}
	return int(math.Floor(notAfter.Sub(now).Hours() / 24))
}

// ApplyCert 推进证书到期提醒状态机。证书剩余天数是**单调递减的慢信号**,故与
// Apply(可用率)不同:不需要连续轮数去抖,跨过阈值即翻转。
//
// 返回新状态与翻转事件(无翻转则为 nil):
//
//	无观测(notAfter 零值) ⇒ 原样返回、不产生事件(明文 HTTP / TLS 失败 / 未开启);
//	阈值 ≤ 0              ⇒ 同上(证书监控被关掉时不动状态);
//	首次观测到即将到期     ⇒ 立即告警("" → EXPIRING 也算翻转)—— 本就是该提醒的事;
//	首次观测到尚未到期     ⇒ 静默建立基线("" → OK,不发"恢复"通知,因为没在提醒中);
//	其余                  ⇒ 仅在 OK ↔ EXPIRING 真翻转时产生事件,避免每轮刷屏。
func ApplyCert(prevState string, notAfter, now time.Time, thresholdDays int) (string, *CertEvent) {
	if thresholdDays <= 0 || notAfter.IsZero() {
		return prevState, nil
	}
	days := CertDaysRemaining(notAfter, now)
	want := CertOK
	if days < thresholdDays {
		want = CertExpiring
	}
	if prevState == want {
		return prevState, nil // 状态未变:不重复提醒
	}
	// 事件只在"原本已有基线且基线变了"时产生:"" → OK 是建立基线,不是恢复;
	// "" → EXPIRING 是首次观测就已到期,必须立刻提醒(不能因为"没有上一状态"而漏掉)。
	evType := EventCertExpiring
	if want == CertOK {
		if prevState == CertUnknown {
			return want, nil // 首次观测到正常:静默建立基线
		}
		evType = EventCertRenewed
	}
	return want, &CertEvent{Type: evType, NotAfter: notAfter, Days: days, ThresholdDays: thresholdDays}
}

// Apply 输入一轮定稿结果,返回新状态与翻转事件(无翻转则 event=nil)。
// consecutiveN 须 >=1(监控配置校验保证)。
func Apply(s State, outcome RoundOutcome, threshold float64, consecutiveN int) (State, *Event) {
	next := s
	if next.AlertState == "" {
		next.AlertState = Up
	}
	if !outcome.Valid {
		return next, nil // UNKNOWN:冻结计数与状态
	}
	if outcome.Breached(threshold) {
		next.Consecutive++
		if next.AlertState == Up && next.Consecutive >= consecutiveN {
			next.AlertState = Down
			return next, &Event{Type: EventDown, Value: outcome.Value, SuccessRate: outcome.SuccessRate}
		}
		return next, nil
	}
	next.Consecutive = 0
	if next.AlertState == Down {
		next.AlertState = Up
		return next, &Event{Type: EventUp, Value: outcome.Value, SuccessRate: outcome.SuccessRate}
	}
	return next, nil
}
