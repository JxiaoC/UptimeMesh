package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// RootDomainState 按 eTLD+1 根域名维度保存域名到期快照与去重告警状态。
// 同一根域名下的多个监控(含独立 domain 监控与附加在 http/ssl/tcp/ping/download 上的域名监控)
// 共用这一行数据:只查一次 RDAP/WHOIS,也只发一轮去重告警/恢复通知。
type RootDomainState struct {
	RootDomain         string    `json:"rootDomain"`
	Registrar          string    `json:"registrar,omitempty"`
	CreatedAtTs        time.Time `json:"createdAt,omitempty"`
	ExpireAt           time.Time `json:"expireAt,omitempty"`
	Source             string    `json:"source,omitempty"` // rdap | whois | manual
	ManualExpire       bool      `json:"manualExpire,omitempty"`
	Error              string    `json:"error,omitempty"`
	CheckedAt          time.Time `json:"checkedAt,omitempty"`
	CheckedByAgent     string    `json:"checkedByAgent,omitempty"`
	Alerting           bool      `json:"alerting,omitempty"`
	LastSeverity       string    `json:"lastSeverity,omitempty"`
	AlertCount         int       `json:"alertCount,omitempty"`
	FirstAlertAt       time.Time `json:"firstAlertAt,omitempty"`
	LastAlertAt        time.Time `json:"lastAlertAt,omitempty"`
	NotifiedChannelIDs []string  `json:"notifiedChannelIds,omitempty"`
	UpdatedAt          time.Time `json:"updatedAt,omitempty"`
}

const rootDomainCols = `root_domain, registrar, created_at_ts, expire_at, source, manual_expire,
	error, checked_at, checked_by_agent, alerting, last_severity, alert_count,
	first_alert_at, last_alert_at, notified_channel_ids, updated_at`

func scanRootDomain(row interface{ Scan(...any) error }) (*RootDomainState, error) {
	var (
		st                                            RootDomainState
		createdAtTs, expireAt, checkedAt              int64
		firstAlertAt, lastAlertAt, updatedAt          int64
		notifiedRaw                                   string
	)
	err := row.Scan(&st.RootDomain, &st.Registrar, &createdAtTs, &expireAt, &st.Source,
		&st.ManualExpire, &st.Error, &checkedAt, &st.CheckedByAgent,
		&st.Alerting, &st.LastSeverity, &st.AlertCount,
		&firstAlertAt, &lastAlertAt, &notifiedRaw, &updatedAt)
	if err != nil {
		return nil, normalizeErr(err)
	}
	st.CreatedAtTs = fromUnixSec(createdAtTs)
	st.ExpireAt = fromUnixSec(expireAt)
	st.CheckedAt = fromUnixSec(checkedAt)
	st.FirstAlertAt = fromUnixSec(firstAlertAt)
	st.LastAlertAt = fromUnixSec(lastAlertAt)
	st.UpdatedAt = fromUnixSec(updatedAt)
	if notifiedRaw != "" && notifiedRaw != "[]" {
		_ = json.Unmarshal([]byte(notifiedRaw), &st.NotifiedChannelIDs)
	}
	return &st, nil
}

// GetRootDomain 按根域名读取状态;不存在返回 (nil, false, nil)。
func (s *Store) GetRootDomain(ctx context.Context, rootDomain string) (*RootDomainState, bool, error) {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	if rootDomain == "" {
		return nil, false, nil
	}
	row := s.dbRead.QueryRowContext(ctx,
		`SELECT `+rootDomainCols+` FROM root_domains WHERE root_domain=?`, rootDomain)
	st, err := scanRootDomain(row)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return st, true, nil
}

// GetRootDomainsByNames 批量读取多个根域名快照(列表页与总览页避免 N+1 查询)。
func (s *Store) GetRootDomainsByNames(ctx context.Context, names []string) (map[string]*RootDomainState, error) {
	out := make(map[string]*RootDomainState)
	seen := make(map[string]struct{}, len(names))
	args := make([]any, 0, len(names))
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		args = append(args, n)
	}
	if len(args) == 0 {
		return out, nil
	}
	rows, err := s.dbRead.QueryContext(ctx,
		`SELECT `+rootDomainCols+` FROM root_domains WHERE root_domain IN (`+inPlaceholders(len(args))+`)`,
		args...)
	if err != nil {
		return nil, normalizeErr(err)
	}
	defer rows.Close()
	for rows.Next() {
		st, err := scanRootDomain(rows)
		if err != nil {
			return nil, err
		}
		out[st.RootDomain] = st
	}
	return out, normalizeErr(rows.Err())
}

// ListRootDomains 列出全部根域名状态行。
func (s *Store) ListRootDomains(ctx context.Context) ([]*RootDomainState, error) {
	rows, err := s.dbRead.QueryContext(ctx, `SELECT `+rootDomainCols+` FROM root_domains ORDER BY root_domain ASC`)
	if err != nil {
		return nil, normalizeErr(err)
	}
	defer rows.Close()
	out := []*RootDomainState{}
	for rows.Next() {
		st, err := scanRootDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, normalizeErr(rows.Err())
}

// UpsertRootDomainSnapshot 写入或更新根域名探测/手动快照字段,保留已有的告警状态列(alerting/alert_count 等)。
func (s *Store) UpsertRootDomainSnapshot(ctx context.Context, st *RootDomainState) error {
	st.RootDomain = strings.ToLower(strings.TrimSpace(st.RootDomain))
	if st.RootDomain == "" {
		return errors.New("root_domain 不能为空")
	}
	st.UpdatedAt = time.Now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO root_domains (
			root_domain, registrar, created_at_ts, expire_at, source, manual_expire,
			error, checked_at, checked_by_agent, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(root_domain) DO UPDATE SET
			registrar=excluded.registrar,
			created_at_ts=excluded.created_at_ts,
			expire_at=excluded.expire_at,
			source=excluded.source,
			manual_expire=excluded.manual_expire,
			error=excluded.error,
			checked_at=excluded.checked_at,
			checked_by_agent=excluded.checked_by_agent,
			updated_at=excluded.updated_at`,
		st.RootDomain, st.Registrar, unixSec(st.CreatedAtTs), unixSec(st.ExpireAt),
		st.Source, st.ManualExpire, st.Error, unixSec(st.CheckedAt), st.CheckedByAgent,
		unixSec(st.UpdatedAt))
	return normalizeErr(err)
}

// SaveRootDomainAlertState 更新根域名的去重告警状态机列。
func (s *Store) SaveRootDomainAlertState(ctx context.Context, rootDomain string,
	alerting bool, lastSeverity string, alertCount int,
	firstAlertAt, lastAlertAt time.Time, notifiedChannelIDs []string) error {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	chJSON := "[]"
	if len(notifiedChannelIDs) > 0 {
		if b, err := json.Marshal(notifiedChannelIDs); err == nil {
			chJSON = string(b)
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE root_domains SET
		alerting=?, last_severity=?, alert_count=?, first_alert_at=?,
		last_alert_at=?, notified_channel_ids=?, updated_at=?
		WHERE root_domain=?`,
		alerting, lastSeverity, alertCount, unixSec(firstAlertAt),
		unixSec(lastAlertAt), chJSON, unixSec(time.Now()), rootDomain)
	return normalizeErr(err)
}

// ResetRootDomainAlertState 清空根域名告警状态(下次检测若仍异常将立即重新发通知)。
func (s *Store) ResetRootDomainAlertState(ctx context.Context, rootDomain string) error {
	return s.SaveRootDomainAlertState(ctx, rootDomain, false, "", 0, time.Time{}, time.Time{}, nil)
}

// PruneUnusedRootDomains 删除不再被任何开启域名监控的 Monitor 引用的根域名行。
func (s *Store) PruneUnusedRootDomains(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM root_domains
		WHERE root_domain NOT IN (
			SELECT DISTINCT root_domain FROM monitors
			WHERE root_domain <> '' AND (domain_check = 1 OR type = 'domain')
		)`)
	if err != nil {
		return 0, normalizeErr(err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListMonitorsByRootDomain 列出绑定到指定根域名的全部监控(含独立与附加)。
func (s *Store) ListMonitorsByRootDomain(ctx context.Context, rootDomain string) ([]*Monitor, error) {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	if rootDomain == "" {
		return []*Monitor{}, nil
	}
	return s.queryMonitors(ctx,
		`SELECT `+monitorCols+` FROM monitors WHERE root_domain=? AND (domain_check=1 OR type='domain') ORDER BY created_at ASC`,
		rootDomain)
}

// ClearManualDomainExpireByRootDomain 清除同一根域名下全部监控的手动到期标记。
func (s *Store) ClearManualDomainExpireByRootDomain(ctx context.Context, rootDomain string) error {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	if rootDomain == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE monitors SET domain_manual_expire=0, domain_manual_expire_at=0, updated_at=? WHERE root_domain=?`,
		unixSec(time.Now()), rootDomain)
	return normalizeErr(err)
}
