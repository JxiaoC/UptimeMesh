package alert

import (
	"math"
	"strings"
	"time"
)

// 证书与域名到期状态扩展常量。
const (
	CertExpired = "EXPIRED"
	CertError   = "ERROR"

	DomainUnknown  = ""
	DomainOK       = "OK"
	DomainExpiring = "EXPIRING"
	DomainExpired  = "EXPIRED"
	DomainError    = "ERROR"

	EventDomainExpiring = "DOMAIN_EXPIRING"
	EventDomainRenewed  = "DOMAIN_RENEWED"
)

// DomainEvent 域名到期告警/升级/重复/恢复事件(按根域名去重后触发)。
type DomainEvent struct {
	EventType     string // DOMAIN_EXPIRING | DOMAIN_RENEWED
	RootDomain    string
	Severity      string // EXPIRING | EXPIRED | ERROR | OK
	ExpireAt      time.Time
	DaysLeft      int
	ThresholdDays int
	Registrar     string
	Source        string // rdap | whois | manual
	Error         string
	AlertCount    int
	RepeatHours   int
	DurationSec   int64
	IsRepeat      bool
	IsEscalation  bool
}

// ExpiryAlertState 周期重复提醒与升级状态机的持久化片段(证书与根域名共用)。
type ExpiryAlertState struct {
	Alerting     bool
	LastSeverity string
	AlertCount   int
	FirstAlertAt time.Time
	LastAlertAt  time.Time
}

// ExpiryAction 告警状态机决策动作。
type ExpiryAction string

const (
	ExpiryActionNone     ExpiryAction = ""
	ExpiryActionAlert    ExpiryAction = "alert"
	ExpiryActionEscalate ExpiryAction = "escalate"
	ExpiryActionRepeat   ExpiryAction = "repeat"
	ExpiryActionRecover  ExpiryAction = "recover"
)

// ExpiryAlertDecision ApplyExpiryAlert 的输出决策。
type ExpiryAlertDecision struct {
	Action         ExpiryAction
	Next           ExpiryAlertState
	DurationSec    int64
	PrevAlertCount int
}

// DaysRemainingFloor 计算到期时间距 now 的剩余整天数(向下取整;已过期返回负数或 0)。
func DaysRemainingFloor(expireAt, now time.Time) int {
	if expireAt.IsZero() {
		return 0
	}
	return int(math.Floor(expireAt.Sub(now).Hours() / 24))
}

// ClassifyCertStatus 根据证书到期时间、校验错误与阈值分类证书状态。
//   - 已过期(notAfter <= now) ⇒ EXPIRED
//   - 存在校验错误且 alertOnError=true ⇒ ERROR
//   - 剩余天数 < thresholdDays ⇒ EXPIRING
//   - 否则 ⇒ OK
//   - 无到期时间且无(告警级)错误 ⇒ ""(未知)
func ClassifyCertStatus(notAfter time.Time, verifyErr string, now time.Time, thresholdDays int, alertOnError bool) (status string, daysLeft int) {
	verifyErr = strings.TrimSpace(verifyErr)
	if !notAfter.IsZero() {
		days := DaysRemainingFloor(notAfter, now)
		if !notAfter.After(now) {
			return CertExpired, days
		}
		if verifyErr != "" && alertOnError {
			return CertError, days
		}
		if thresholdDays > 0 && days < thresholdDays {
			return CertExpiring, days
		}
		return CertOK, days
	}
	if verifyErr != "" && alertOnError {
		return CertError, 0
	}
	return CertUnknown, 0
}

// ClassifyDomainStatus 根据根域名到期时间、查询错误与阈值分类域名状态。
// 当已有上次缓存到期时间且当前已过期/临期时,优先按到期时间分类;仅在无到期时间且有查询错误时判 ERROR。
func ClassifyDomainStatus(expireAt time.Time, queryErr string, now time.Time, thresholdDays int) (status string, daysLeft int) {
	if !expireAt.IsZero() {
		days := DaysRemainingFloor(expireAt, now)
		if !expireAt.After(now) {
			return DomainExpired, days
		}
		if thresholdDays > 0 && days < thresholdDays {
			return DomainExpiring, days
		}
		return DomainOK, days
	}
	if strings.TrimSpace(queryErr) != "" {
		return DomainError, 0
	}
	return DomainUnknown, 0
}

func expirySeverityRank(status string) int {
	switch status {
	case CertExpiring:
		return 1
	case CertExpired, CertError:
		return 2
	default:
		return 0
	}
}

// ApplyExpiryAlert 推进 SSL 证书与根域名共用的周期提醒/升级/恢复状态机:
//   - 未知("") ⇒ 不动状态、不通知
//   - 正常("OK") ⇒ 若正在告警则发恢复并重置状态;否则静默
//   - 异常(EXPIRING/EXPIRED/ERROR):
//     1) 首次进入异常 ⇒ 立即告警(ActionAlert)
//     2) 严重度升级(如 EXPIRING → EXPIRED / ERROR) ⇒ 立即升级告警(ActionEscalate)
//     3) 超过 repeatHours(且 repeatHours > 0) ⇒ 周期重复提醒(ActionRepeat)
//     4) 其余情况 ⇒ 静默(若从高严重度回落到低严重度,同步 LastSeverity 以便后续再升级)
func ApplyExpiryAlert(cur ExpiryAlertState, newStatus string, now time.Time, repeatHours int) ExpiryAlertDecision {
	next := cur
	if newStatus == "" {
		return ExpiryAlertDecision{Action: ExpiryActionNone, Next: next}
	}
	if newStatus == CertOK {
		if !cur.Alerting {
			return ExpiryAlertDecision{Action: ExpiryActionNone, Next: next}
		}
		var dur int64
		if !cur.FirstAlertAt.IsZero() {
			if sec := int64(now.Sub(cur.FirstAlertAt).Seconds()); sec > 0 {
				dur = sec
			}
		}
		return ExpiryAlertDecision{
			Action:         ExpiryActionRecover,
			Next:           ExpiryAlertState{},
			DurationSec:    dur,
			PrevAlertCount: cur.AlertCount,
		}
	}

	// 异常态: EXPIRING / EXPIRED / ERROR
	if !cur.Alerting {
		next = ExpiryAlertState{
			Alerting:     true,
			LastSeverity: newStatus,
			AlertCount:   1,
			FirstAlertAt: now,
			LastAlertAt:  now,
		}
		return ExpiryAlertDecision{Action: ExpiryActionAlert, Next: next}
	}

	if expirySeverityRank(newStatus) > expirySeverityRank(cur.LastSeverity) {
		next.LastSeverity = newStatus
		next.AlertCount++
		next.LastAlertAt = now
		if next.FirstAlertAt.IsZero() {
			next.FirstAlertAt = now
		}
		return ExpiryAlertDecision{Action: ExpiryActionEscalate, Next: next}
	}

	if repeatHours > 0 && !cur.LastAlertAt.IsZero() && now.Sub(cur.LastAlertAt) >= time.Duration(repeatHours)*time.Hour {
		next.LastSeverity = newStatus
		next.AlertCount++
		next.LastAlertAt = now
		return ExpiryAlertDecision{Action: ExpiryActionRepeat, Next: next}
	}

	// 未到重复周期且未升级:同步当前严重度(例如 ERROR 缓解为 EXPIRING),不重发通知。
	next.LastSeverity = newStatus
	return ExpiryAlertDecision{Action: ExpiryActionNone, Next: next}
}
