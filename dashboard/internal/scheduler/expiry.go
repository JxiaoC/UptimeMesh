package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gogf/gf/v2/frame/g"

	"github.com/uptimemesh/dashboard/internal/alert"
	"github.com/uptimemesh/dashboard/internal/store"
	"github.com/uptimemesh/shared/checkconfig"
	"github.com/uptimemesh/shared/probe"
	"github.com/uptimemesh/shared/protocol"
)

const (
	expiryLoopInterval        = time.Minute
	domainErrorRetryBackoff   = 10 * time.Minute
	maxConcurrentDomainChecks = 3
	defaultDomainProbeTimeout = 15 * time.Second
)

// lockDomain 按根域名获取互斥锁,保证同一根域名不会并发触发多次 RDAP/WHOIS 或告警推进。
func (s *Scheduler) lockDomain(rootDomain string) func() {
	key := strings.ToLower(strings.TrimSpace(rootDomain))
	val, _ := s.domainLocks.LoadOrStore(key, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// evalCertStateOnMonitor 用 alert.ClassifyCertStatus + ApplyExpiryAlert 推进单监控的证书状态与告警。
func evalCertStateOnMonitor(m *store.Monitor, st *store.MonitorState, now time.Time, alertOnError bool) *alert.CertEvent {
	threshold := m.CertExpiryDays
	if threshold <= 0 {
		threshold = store.DefaultCertExpiryDays
	}
	newStatus, daysLeft := alert.ClassifyCertStatus(st.LastCertNotAfter, st.CertError, now, threshold, alertOnError)
	st.CertState = newStatus
	if newStatus == alert.CertUnknown {
		return nil
	}
	curAlert := alert.ExpiryAlertState{
		Alerting:     st.CertAlerting,
		LastSeverity: st.CertLastSeverity,
		AlertCount:   st.CertAlertCount,
		FirstAlertAt: st.CertFirstAlertAt,
		LastAlertAt:  st.CertLastAlertAt,
	}
	dec := alert.ApplyExpiryAlert(curAlert, newStatus, now, m.CertRepeatHours)
	st.CertAlerting = dec.Next.Alerting
	st.CertLastSeverity = dec.Next.LastSeverity
	st.CertAlertCount = dec.Next.AlertCount
	st.CertFirstAlertAt = dec.Next.FirstAlertAt
	st.CertLastAlertAt = dec.Next.LastAlertAt

	switch dec.Action {
	case alert.ExpiryActionAlert, alert.ExpiryActionEscalate, alert.ExpiryActionRepeat:
		return &alert.CertEvent{
			Type:          alert.EventCertExpiring,
			NotAfter:      st.LastCertNotAfter,
			NotBefore:     st.CertNotBefore,
			Days:          daysLeft,
			ThresholdDays: threshold,
			Severity:      newStatus,
			Issuer:        st.CertIssuer,
			Subject:       st.CertSubject,
			TLSVersion:    st.CertTLSVersion,
			VerifyError:   st.CertError,
			AlertCount:    dec.Next.AlertCount,
			RepeatHours:   m.CertRepeatHours,
			IsRepeat:      dec.Action == alert.ExpiryActionRepeat,
			IsEscalation:  dec.Action == alert.ExpiryActionEscalate,
		}
	case alert.ExpiryActionRecover:
		return &alert.CertEvent{
			Type:          alert.EventCertRenewed,
			NotAfter:      st.LastCertNotAfter,
			NotBefore:     st.CertNotBefore,
			Days:          daysLeft,
			ThresholdDays: threshold,
			Severity:      alert.CertOK,
			Issuer:        st.CertIssuer,
			Subject:       st.CertSubject,
			TLSVersion:    st.CertTLSVersion,
			AlertCount:    dec.PrevAlertCount,
			RepeatHours:   m.CertRepeatHours,
			DurationSec:   dec.DurationSec,
		}
	default:
		return nil
	}
}

func clearMonitorCertState(st *store.MonitorState) {
	st.CertState = ""
	st.LastCertNotAfter = time.Time{}
	st.CertNotBefore = time.Time{}
	st.CertIssuer = ""
	st.CertSubject = ""
	st.CertSANs = nil
	st.CertTLSVersion = ""
	st.CertError = ""
	st.CertCheckedAt = time.Time{}
	st.CertAlerting = false
	st.CertLastSeverity = ""
	st.CertAlertCount = 0
	st.CertFirstAlertAt = time.Time{}
	st.CertLastAlertAt = time.Time{}
}

// createDomainRound 独立 domain 监控建轮:
//  1. 若根域名已手动设置到期时间 ⇒ 零外呼,直接记一轮合成成功轮次并评估域名告警;
//  2. 若根域名已有新鲜成功缓存且非 Kick 强刷 ⇒ 复用缓存记合成成功轮次;
//  3. 否则从指派范围内挑 **1** 台在线且支持 domain_probe 的节点下发任务(避免多节点并发打 RDAP/WHOIS 限流)。
func (s *Scheduler) createDomainRound(ctx context.Context, m *store.Monitor, planAt, now time.Time) {
	root := strings.ToLower(strings.TrimSpace(m.RootDomain))
	if root == "" {
		root = probe.ExtractRootDomain(m.TargetHost)
	}
	_, forced := s.forceDomainCheck.LoadAndDelete(m.ID)

	if root != "" {
		if rd, ok, err := s.st.GetRootDomain(ctx, root); err == nil && ok {
			if rd.ManualExpire && !rd.ExpireAt.IsZero() {
				s.recordSyntheticDomainRound(ctx, m, planAt, true)
				s.evaluateRootDomain(ctx, root, now)
				return
			}
			intervalH := s.st.DomainCheckIntervalHours(ctx)
			cacheTTL := time.Duration(intervalH) * time.Hour
			if half := time.Duration(m.Period) * time.Second / 2; half > 0 && half < cacheTTL {
				cacheTTL = half
			}
			if !forced && rd.Error == "" && !rd.ExpireAt.IsZero() && !rd.CheckedAt.IsZero() && now.Sub(rd.CheckedAt) < cacheTTL {
				s.recordSyntheticDomainRound(ctx, m, planAt, true)
				s.evaluateRootDomain(ctx, root, now)
				return
			}
		}
	}

	check, err := CheckPayload(m)
	if err != nil {
		g.Log().Errorf(ctx, "域名监控 %s 探测配置序列化失败: %v", m.Name, err)
		return
	}
	assigned, err := s.assignedAgentIDs(ctx, m)
	if err != nil {
		g.Log().Errorf(ctx, "域名监控 %s 解析指派节点失败: %v", m.Name, err)
		return
	}
	picked := s.pickCapableAgents(ctx, assigned, protocol.CapDomainProbe, 1, false)
	if len(picked) == 0 {
		// 范围内没有在线且支持 domain_probe 的节点:记 UNKNOWN 轮(不误报 DOWN)。
		s.recordSyntheticDomainRound(ctx, m, planAt, false)
		return
	}
	agentIDs := []string{picked[0]}
	timeoutSec := m.Timeout
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	deadline := now.Add(time.Duration(timeoutSec)*time.Second + s.grace + PongTimeout)
	round := &store.Round{
		MonitorID: m.ID, AssignedAgentIds: agentIDs,
		ScheduledAt: planAt, Deadline: deadline, State: store.RoundStateOpen,
		TotalAgents: 1,
	}
	if err := s.st.InsertRound(ctx, round); err != nil {
		g.Log().Errorf(ctx, "域名监控轮次落库失败: %v", err)
		return
	}
	spec := RoundSpec{
		RoundID: round.ID.Hex(), MonitorID: m.ID.Hex(),
		AgentIDs: agentIDs, Deadline: deadline, ScheduledAt: planAt,
		Threshold: m.Threshold, Consecutive: m.Consecutive,
		Invert: false, ProbeTimeout: time.Duration(timeoutSec) * time.Second,
	}
	task, err := protocol.NewEnvelope(protocol.FrameProbeTask, protocol.ProbeTaskPayload{
		RoundID: spec.RoundID, MonitorID: spec.MonitorID,
		MonitorName: m.Name, MonitorType: m.Type,
		Check: check, DeadlineUnix: deadline.Unix(),
	})
	if err != nil {
		return
	}
	flight := NewRound(spec)
	flight.SetTask(task)
	s.mu.Lock()
	s.rounds[round.ID] = flight
	s.mu.Unlock()
	s.sendTask(ctx, m, flight, picked[0], task)
}

// recordSyntheticDomainRound 写入一个已定稿的合成轮次(手动到期 / 缓存命中 / 无可用节点)。
func (s *Scheduler) recordSyntheticDomainRound(ctx context.Context, m *store.Monitor, planAt time.Time, ok bool) {
	round := &store.Round{
		MonitorID: m.ID, AssignedAgentIds: []string{},
		ScheduledAt: planAt, Deadline: planAt, State: store.RoundStateOpen,
		TotalAgents: 0,
	}
	if ok {
		round.TotalAgents = 1
	}
	if err := s.st.InsertRound(ctx, round); err != nil {
		g.Log().Errorf(ctx, "写入域名合成轮次失败: %v", err)
		return
	}
	agg := Aggregation{
		RoundID: round.ID.Hex(), MonitorID: m.ID.Hex(),
		ScheduledAt: planAt, TotalAgents: round.TotalAgents,
	}
	closeReq := store.RoundClose{State: store.RoundStateUnknown}
	if ok {
		agg.Valid, agg.Success, agg.SuccessRate, agg.MetricValue, agg.State = 1, 1, 100, 100, RoundClosed
		closeReq = store.RoundClose{State: store.RoundStateClosed, Success: 1, Valid: 1, SuccessRate: 100}
	} else {
		agg.State = RoundUnknown
	}
	updated, err := s.st.CloseRound(ctx, round.ID, closeReq)
	if err != nil || !updated {
		return
	}
	_ = s.st.AddHourlyStat(ctx, m.ID, planAt, 1, agg.Valid, agg.Success, 0, 0)
	spec := RoundSpec{
		RoundID: round.ID.Hex(), MonitorID: m.ID.Hex(),
		ScheduledAt: planAt, Threshold: m.Threshold, Consecutive: m.Consecutive,
	}
	s.applyAlert(ctx, spec, agg)
}

// pickCapableAgents 挑选在线、已批准且声明了 capName 能力的节点。
// 优先从 preferredIDs 选取;若 allowFallback=true 且优先列表不足,补充其他在线已批准能力节点。
func (s *Scheduler) pickCapableAgents(ctx context.Context, preferredIDs []string, capName string,
	limit int, allowFallback bool) []string {
	if limit <= 0 {
		return nil
	}
	agents, err := s.st.FindAgentsByStatus(ctx, store.AgentApproved)
	if err != nil || len(agents) == 0 {
		return nil
	}
	byID := make(map[string]*store.Agent, len(agents))
	for _, a := range agents {
		byID[a.ID.Hex()] = a
	}
	eligible := func(a *store.Agent) bool {
		if a == nil || !s.h.IsOnline(a.ID) {
			return false
		}
		if capName != "" && !a.Supports(capName) {
			return false
		}
		return true
	}

	picked := make([]string, 0, limit)
	seen := make(map[string]struct{}, limit)
	for _, id := range preferredIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		if eligible(byID[id]) {
			seen[id] = struct{}{}
			picked = append(picked, id)
			if len(picked) >= limit {
				return picked
			}
		}
	}
	if !allowFallback {
		return picked
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].ID.Hex() < agents[j].ID.Hex() })
	for _, a := range agents {
		id := a.ID.Hex()
		if _, dup := seen[id]; dup {
			continue
		}
		if eligible(a) {
			seen[id] = struct{}{}
			picked = append(picked, id)
			if len(picked) >= limit {
				return picked
			}
		}
	}
	return picked
}

// saveDomainProbeSnapshot 将节点回传的 DomainInfo 落入 root_domains(不覆盖手动设置,临时失败保留旧到期时间)。
func (s *Scheduler) saveDomainProbeSnapshot(ctx context.Context, rootDomain string, info *protocol.DomainInfo, agentID string, now time.Time) {
	if info == nil || strings.TrimSpace(rootDomain) == "" {
		return
	}
	unlock := s.lockDomain(rootDomain)
	defer unlock()
	s.saveDomainProbeSnapshotLocked(ctx, rootDomain, info, agentID, now)
}

func (s *Scheduler) saveDomainProbeSnapshotLocked(ctx context.Context, rootDomain string, info *protocol.DomainInfo, agentID string, now time.Time) {
	existing, found, _ := s.st.GetRootDomain(ctx, rootDomain)
	if found && existing.ManualExpire {
		// 用户显式设置了手动到期时间:自动探测不得覆盖。
		return
	}
	snap := &store.RootDomainState{
		RootDomain:     strings.ToLower(strings.TrimSpace(rootDomain)),
		CheckedAt:      now,
		CheckedByAgent: agentID,
	}
	if found && existing != nil {
		snap.Registrar = existing.Registrar
		snap.CreatedAtTs = existing.CreatedAtTs
		snap.ExpireAt = existing.ExpireAt
		snap.Source = existing.Source
	}
	if info.ExpireAtUnix > 0 {
		snap.ExpireAt = time.Unix(info.ExpireAtUnix, 0).UTC()
		snap.Source = info.Source
		snap.Error = ""
		if info.Registrar != "" {
			snap.Registrar = info.Registrar
		}
		if info.CreatedAtUnix > 0 {
			snap.CreatedAtTs = time.Unix(info.CreatedAtUnix, 0).UTC()
		}
	} else if info.Error != "" {
		// 临时查询失败:保留历史 expire_at,只更新 error 与 checked_at。
		snap.Error = info.Error
	}
	if err := s.st.UpsertRootDomainSnapshot(ctx, snap); err != nil {
		g.Log().Errorf(ctx, "保存根域名 %s 快照失败: %v", rootDomain, err)
	}
}

// runExpiryLoop 后台每分钟跑一轮根域名到期刷新与证书/域名周期重复提醒评估。
func (s *Scheduler) runExpiryLoop(ctx context.Context) {
	ticker := time.NewTicker(expiryLoopInterval)
	defer ticker.Stop()
	// 启动后稍等几秒让节点连上来,再做一次首轮评估。
	select {
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
		s.runExpiryCycle(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runExpiryCycle(ctx)
		}
	}
}

func (s *Scheduler) runExpiryCycle(ctx context.Context) {
	now := time.Now()
	s.syncAttachedRootDomains(ctx, now)
	s.EvaluateExpiryAlerts(ctx, now)
}

// syncAttachedRootDomains 对需要刷新 RDAP/WHOIS 的根域名执行去重、限并发(<=3)的单节点探测。
func (s *Scheduler) syncAttachedRootDomains(ctx context.Context, now time.Time) {
	monitors, err := s.src.ListEnabledMonitors(ctx)
	if err != nil {
		return
	}
	grouped := make(map[string][]*store.Monitor)
	for _, m := range monitors {
		if (!m.DomainCheck && m.Type != checkconfig.TypeDomain) || strings.TrimSpace(m.RootDomain) == "" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(m.RootDomain))
		grouped[key] = append(grouped[key], m)
	}
	if len(grouped) == 0 {
		return
	}
	interval := time.Duration(s.st.DomainCheckIntervalHours(ctx)) * time.Hour
	sem := make(chan struct{}, maxConcurrentDomainChecks)
	var wg sync.WaitGroup
	for root, mons := range grouped {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(rootDomain string, related []*store.Monitor) {
			defer func() { <-sem; wg.Done() }()
			s.refreshRootDomainIfDue(ctx, rootDomain, related, interval, now, false)
		}(root, mons)
	}
	wg.Wait()
}

func (s *Scheduler) hasInFlightDomainMonitor(related []*store.Monitor) bool {
	for _, m := range related {
		if m.Type == checkconfig.TypeDomain && s.hasInFlightRound(m.ID) {
			return true
		}
	}
	return false
}

// refreshRootDomainIfDue 在持根域名锁下检查是否到期需要刷新,并用单节点执行 probe_test(domain)。
func (s *Scheduler) refreshRootDomainIfDue(ctx context.Context, rootDomain string,
	related []*store.Monitor, interval time.Duration, now time.Time, force bool) (*store.RootDomainState, error) {
	if !force && s.hasInFlightDomainMonitor(related) {
		rd, _, err := s.st.GetRootDomain(ctx, rootDomain)
		return rd, err
	}
	unlock := s.lockDomain(rootDomain)
	defer unlock()

	rd, found, err := s.st.GetRootDomain(ctx, rootDomain)
	if err != nil {
		return nil, err
	}
	if found && rd.ManualExpire && !rd.ExpireAt.IsZero() {
		return rd, nil
	}
	if !force && found {
		if rd.Error == "" && !rd.ExpireAt.IsZero() && !rd.CheckedAt.IsZero() && now.Sub(rd.CheckedAt) < interval {
			return rd, nil
		}
		if rd.Error != "" && !rd.CheckedAt.IsZero() && now.Sub(rd.CheckedAt) < domainErrorRetryBackoff {
			return rd, nil
		}
	}

	// 收集关联监控的偏好节点,最多挑 2 台作为主备(先主后备,每次仅 1 台实际执行)。
	var preferred []string
	ipVersion := ""
	for _, m := range related {
		if ids, err := s.assignedAgentIDs(ctx, m); err == nil {
			preferred = append(preferred, ids...)
		}
		if ipVersion == "" && m.IPVersion != "" {
			ipVersion = m.IPVersion
		}
	}
	candidates := s.pickCapableAgents(ctx, preferred, protocol.CapDomainProbe, 2, true)
	if len(candidates) == 0 {
		return rd, errors.New("没有在线且支持域名查询(domain_probe)的节点")
	}

	rawCheck, err := json.Marshal(checkconfig.Domain{
		Domain: rootDomain, TimeoutSeconds: int(defaultDomainProbeTimeout / time.Second), IPVersion: ipVersion,
	})
	if err != nil {
		return rd, err
	}

	var (
		lastRes   *protocol.ProbeTestResultPayload
		lastErr   error
		usedAgent string
	)
	for _, aidHex := range candidates {
		aid, err := store.IDFromHex(aidHex)
		if err != nil {
			continue
		}
		payload := protocol.ProbeTestPayload{
			TestID:      store.NewID().Hex(),
			MonitorType: checkconfig.TypeDomain,
			Check:       rawCheck,
		}
		res, callErr := s.h.RunProbeTest(ctx, aid, payload, defaultDomainProbeTimeout+5*time.Second)
		if callErr != nil {
			lastErr = callErr
			continue
		}
		lastRes = res
		usedAgent = aidHex
		if res != nil && res.OK && res.Domain != nil && res.Domain.ExpireAtUnix > 0 {
			break
		}
	}

	if lastRes == nil {
		if lastErr == nil {
			lastErr = errors.New("域名到期探测未返回结果")
		}
		s.saveDomainProbeSnapshotLocked(ctx, rootDomain, &protocol.DomainInfo{
			RootDomain: rootDomain, Error: lastErr.Error(),
		}, usedAgent, now)
		updated, _, _ := s.st.GetRootDomain(ctx, rootDomain)
		return updated, lastErr
	}

	info := lastRes.Domain
	if info == nil {
		info = &protocol.DomainInfo{RootDomain: rootDomain, Error: lastRes.Error}
	}
	s.saveDomainProbeSnapshotLocked(ctx, rootDomain, info, usedAgent, now)
	updated, _, _ := s.st.GetRootDomain(ctx, rootDomain)
	return updated, nil
}

// EvaluateExpiryAlerts 纯 DB 级快速重估:捕获周期重复提醒到期(repeatHours)、跨日进入阈值或过期。
// 不发起任何外部网络请求,可在后台 1 分钟循环及单元测试中直接调用。
func (s *Scheduler) EvaluateExpiryAlerts(ctx context.Context, now time.Time) {
	monitors, err := s.src.ListEnabledMonitors(ctx)
	if err != nil {
		return
	}
	seenRoots := make(map[string]struct{})
	for _, m := range monitors {
		if m.CertCheck {
			st, found, err := s.st.GetMonitorState(ctx, m.ID)
			if err == nil && found && (!st.LastCertNotAfter.IsZero() || st.CertError != "") {
				alertOnError := m.Type == checkconfig.TypeSSL || m.Type == checkconfig.TypeTCP ||
					(m.Type == checkconfig.TypeHTTP && st.CertError != "")
				prevState := st.CertState
				prevAlerting := st.CertAlerting
				prevCount := st.CertAlertCount
				ev := evalCertStateOnMonitor(m, st, now, alertOnError)
				if ev != nil || st.CertState != prevState || st.CertAlerting != prevAlerting || st.CertAlertCount != prevCount {
					if err := s.st.PutMonitorState(ctx, st); err == nil && ev != nil && s.OnCertEvent != nil {
						s.OnCertEvent(ctx, m, *ev, st)
					}
				}
			}
		}
		if (m.DomainCheck || m.Type == checkconfig.TypeDomain) && strings.TrimSpace(m.RootDomain) != "" {
			seenRoots[strings.ToLower(strings.TrimSpace(m.RootDomain))] = struct{}{}
		}
	}
	for root := range seenRoots {
		s.evaluateRootDomain(ctx, root, now)
	}
}

// evaluateRootDomain 按根域名聚合全部启用关联监控的阈值/重复周期/通知渠道,推进去重域名告警状态机。
func (s *Scheduler) evaluateRootDomain(ctx context.Context, rootDomain string, now time.Time) {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	if rootDomain == "" {
		return
	}
	unlock := s.lockDomain(rootDomain)
	defer unlock()

	rd, found, err := s.st.GetRootDomain(ctx, rootDomain)
	if err != nil || !found || rd == nil {
		return
	}
	allLinked, err := s.st.ListMonitorsByRootDomain(ctx, rootDomain)
	if err != nil {
		return
	}
	enabled := make([]*store.Monitor, 0, len(allLinked))
	threshold := 0
	repeatHours := 0
	chSeen := map[string]struct{}{}
	channelIDs := make([]string, 0)
	for _, m := range allLinked {
		if !m.Enabled {
			continue
		}
		enabled = append(enabled, m)
		days := m.DomainExpiryDays
		if days <= 0 {
			days = store.DefaultDomainExpiryDays
		}
		if days > threshold {
			threshold = days
		}
		if m.DomainRepeatHours > 0 && (repeatHours == 0 || m.DomainRepeatHours < repeatHours) {
			repeatHours = m.DomainRepeatHours
		}
		for _, cid := range m.ChannelIds {
			if cid == "" {
				continue
			}
			if _, ok := chSeen[cid]; !ok {
				chSeen[cid] = struct{}{}
				channelIDs = append(channelIDs, cid)
			}
		}
	}
	if len(enabled) == 0 {
		return
	}
	if threshold <= 0 {
		threshold = store.DefaultDomainExpiryDays
	}

	newStatus, daysLeft := alert.ClassifyDomainStatus(rd.ExpireAt, rd.Error, now, threshold)
	if newStatus == alert.DomainUnknown {
		return
	}
	curAlert := alert.ExpiryAlertState{
		Alerting:     rd.Alerting,
		LastSeverity: rd.LastSeverity,
		AlertCount:   rd.AlertCount,
		FirstAlertAt: rd.FirstAlertAt,
		LastAlertAt:  rd.LastAlertAt,
	}
	dec := alert.ApplyExpiryAlert(curAlert, newStatus, now, repeatHours)
	if dec.Action == alert.ExpiryActionNone {
		if dec.Next.LastSeverity != rd.LastSeverity {
			_ = s.st.SaveRootDomainAlertState(ctx, rootDomain, dec.Next.Alerting, dec.Next.LastSeverity,
				dec.Next.AlertCount, dec.Next.FirstAlertAt, dec.Next.LastAlertAt, rd.NotifiedChannelIDs)
		}
		return
	}

	var ev alert.DomainEvent
	notifyChannels := channelIDs
	savedNotified := rd.NotifiedChannelIDs

	switch dec.Action {
	case alert.ExpiryActionAlert, alert.ExpiryActionEscalate, alert.ExpiryActionRepeat:
		// 合并历史已通知渠道,便于恢复时完整通知。
		merged := mergeUnique(rd.NotifiedChannelIDs, channelIDs)
		savedNotified = merged
		ev = alert.DomainEvent{
			EventType:     alert.EventDomainExpiring,
			RootDomain:    rootDomain,
			Severity:      newStatus,
			ExpireAt:      rd.ExpireAt,
			DaysLeft:      daysLeft,
			ThresholdDays: threshold,
			Registrar:     rd.Registrar,
			Source:        rd.Source,
			Error:         rd.Error,
			AlertCount:    dec.Next.AlertCount,
			RepeatHours:   repeatHours,
			IsRepeat:      dec.Action == alert.ExpiryActionRepeat,
			IsEscalation:  dec.Action == alert.ExpiryActionEscalate,
		}
	case alert.ExpiryActionRecover:
		notifyChannels = mergeUnique(channelIDs, rd.NotifiedChannelIDs)
		savedNotified = nil
		ev = alert.DomainEvent{
			EventType:     alert.EventDomainRenewed,
			RootDomain:    rootDomain,
			Severity:      alert.DomainOK,
			ExpireAt:      rd.ExpireAt,
			DaysLeft:      daysLeft,
			ThresholdDays: threshold,
			Registrar:     rd.Registrar,
			Source:        rd.Source,
			AlertCount:    dec.PrevAlertCount,
			RepeatHours:   repeatHours,
			DurationSec:   dec.DurationSec,
		}
	}

	if err := s.st.SaveRootDomainAlertState(ctx, rootDomain, dec.Next.Alerting, dec.Next.LastSeverity,
		dec.Next.AlertCount, dec.Next.FirstAlertAt, dec.Next.LastAlertAt, savedNotified); err != nil {
		g.Log().Errorf(ctx, "保存根域名 %s 告警状态失败: %v", rootDomain, err)
		return
	}
	rd.Alerting = dec.Next.Alerting
	rd.LastSeverity = dec.Next.LastSeverity
	rd.AlertCount = dec.Next.AlertCount
	rd.FirstAlertAt = dec.Next.FirstAlertAt
	rd.LastAlertAt = dec.Next.LastAlertAt
	rd.NotifiedChannelIDs = savedNotified

	if s.OnDomainEvent != nil {
		s.OnDomainEvent(ctx, rootDomain, enabled, ev, rd, notifyChannels)
	}
}

func mergeUnique(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, v := range list {
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

// CheckMonitorExpiryNow 供 API 按需触发单个监控的 SSL 和/或 域名到期检查(通过在线能力节点执行)。
// kind 支持 "ssl" | "domain" | "all"(空串按 "all")。
func (s *Scheduler) CheckMonitorExpiryNow(ctx context.Context, monitorID store.ID, kind string) error {
	m, err := s.st.FindMonitorByID(ctx, monitorID)
	if err != nil {
		return err
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "all"
	}
	now := time.Now()
	var errs []string

	if (kind == "ssl" || kind == "all") && m.CertCheck {
		if err := s.checkMonitorSSLNow(ctx, m, now); err != nil {
			errs = append(errs, "SSL 检测失败: "+err.Error())
		}
	}
	if (kind == "domain" || kind == "all") && (m.DomainCheck || m.Type == checkconfig.TypeDomain) && m.RootDomain != "" {
		related, _ := s.st.ListMonitorsByRootDomain(ctx, m.RootDomain)
		if len(related) == 0 {
			related = []*store.Monitor{m}
		}
		if _, err := s.refreshRootDomainIfDue(ctx, m.RootDomain, related, 0, now, true); err != nil {
			errs = append(errs, "域名查询失败: "+err.Error())
		}
		s.evaluateRootDomain(ctx, m.RootDomain, now)
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (s *Scheduler) checkMonitorSSLNow(ctx context.Context, m *store.Monitor, now time.Time) error {
	host, port, err := sslHostPortOf(m)
	if err != nil {
		return err
	}
	preferred, _ := s.assignedAgentIDs(ctx, m)
	candidates := s.pickCapableAgents(ctx, preferred, protocol.CapSSLProbe, 1, true)
	if len(candidates) == 0 {
		return errors.New("没有在线且支持 SSL 探测(ssl_probe)的节点")
	}
	aid, err := store.IDFromHex(candidates[0])
	if err != nil {
		return err
	}
	timeoutSec := m.Timeout
	if timeoutSec <= 0 || timeoutSec > 30 {
		timeoutSec = 10
	}
	raw, err := json.Marshal(checkconfig.SSL{
		Host: host, Port: port, TimeoutSeconds: timeoutSec,
		AllowInsecureTLS: m.AllowInsecureTLS, IPVersion: m.IPVersion,
	})
	if err != nil {
		return err
	}
	res, err := s.h.RunProbeTest(ctx, aid, protocol.ProbeTestPayload{
		TestID: store.NewID().Hex(), MonitorType: checkconfig.TypeSSL, Check: raw,
	}, time.Duration(timeoutSec)*time.Second+5*time.Second)
	if err != nil {
		return err
	}
	st, _, err := s.st.GetMonitorState(ctx, m.ID)
	if err != nil {
		return err
	}
	if res.Cert != nil {
		if res.Cert.NotAfterUnix > 0 {
			st.LastCertNotAfter = time.Unix(res.Cert.NotAfterUnix, 0).UTC()
		}
		if res.Cert.NotBeforeUnix > 0 {
			st.CertNotBefore = time.Unix(res.Cert.NotBeforeUnix, 0).UTC()
		}
		st.CertIssuer = res.Cert.Issuer
		st.CertSubject = res.Cert.Subject
		st.CertSANs = append([]string{}, res.Cert.SANs...)
		st.CertTLSVersion = res.Cert.TLSVersion
		st.CertError = res.Cert.VerifyError
		st.CertCheckedAt = now
	} else if res.CertNotAfterUnix > 0 {
		st.LastCertNotAfter = time.Unix(res.CertNotAfterUnix, 0).UTC()
		st.CertError = ""
		st.CertCheckedAt = now
	} else if !res.OK && res.Error != "" {
		st.CertError = res.Error
		st.CertCheckedAt = now
	}
	alertOnError := m.Type == checkconfig.TypeSSL || m.Type == checkconfig.TypeTCP || st.CertError != ""
	ev := evalCertStateOnMonitor(m, st, now, alertOnError)
	if err := s.st.PutMonitorState(ctx, st); err != nil {
		return err
	}
	if ev != nil && s.OnCertEvent != nil {
		s.OnCertEvent(ctx, m, *ev, st)
	}
	return nil
}

func sslHostPortOf(m *store.Monitor) (string, int, error) {
	switch m.Type {
	case checkconfig.TypeHTTP, checkconfig.TypeDownload:
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(m.URL)), "https://") {
			return "", 0, errors.New("当前监控目标不是 HTTPS 链接")
		}
		host, port, _, err := probe.NormalizeDomainInput(m.URL, 0)
		return host, port, err
	case checkconfig.TypeSSL, checkconfig.TypeTCP:
		p := m.Port
		if p <= 0 {
			p = 443
		}
		host, port, _, err := probe.NormalizeDomainInput(m.TargetHost, p)
		return host, port, err
	default:
		return "", 0, fmt.Errorf("监控类型 %s 不支持 SSL 检测", m.Type)
	}
}

// TriggerRootDomainCheckAsync 异步触发一次根域名到期检测(新建/编辑监控开启域名检测、清除手动覆盖后调用)。
func (s *Scheduler) TriggerRootDomainCheckAsync(rootDomain string) {
	rootDomain = strings.ToLower(strings.TrimSpace(rootDomain))
	if rootDomain == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		related, err := s.st.ListMonitorsByRootDomain(ctx, rootDomain)
		if err != nil || len(related) == 0 {
			return
		}
		interval := time.Duration(s.st.DomainCheckIntervalHours(ctx)) * time.Hour
		_, _ = s.refreshRootDomainIfDue(ctx, rootDomain, related, interval, time.Now(), false)
		s.evaluateRootDomain(ctx, rootDomain, time.Now())
	}()
}

// EvaluateRootDomainNow 同步重估根域名到期告警状态(修改手动到期时间或阈值后立刻生效)。
func (s *Scheduler) EvaluateRootDomainNow(ctx context.Context, rootDomain string) {
	s.evaluateRootDomain(ctx, rootDomain, time.Now())
}

// ResetExpiryAlert 重置证书和/或根域名的告警状态,下次检测若仍异常将重新发送首条告警。
func (s *Scheduler) ResetExpiryAlert(ctx context.Context, monitorID store.ID, kind string) error {
	m, err := s.st.FindMonitorByID(ctx, monitorID)
	if err != nil {
		return err
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "all"
	}
	if kind == "ssl" || kind == "all" {
		if err := s.st.ResetMonitorCertAlert(ctx, m.ID); err != nil {
			return err
		}
	}
	if (kind == "domain" || kind == "all") && m.RootDomain != "" {
		if err := s.st.ResetRootDomainAlertState(ctx, m.RootDomain); err != nil {
			return err
		}
	}
	return nil
}
