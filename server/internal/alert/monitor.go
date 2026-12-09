package alert

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"watchman/proto/agentpb"
	"watchman/server/internal/ai"
	"watchman/server/internal/metrics"
	"watchman/server/internal/rpc"
)

// HostInfo is a snapshot of an agent's state used for rule evaluation.
type HostInfo struct {
	ID              string
	Hostname        string
	Groups          []string
	Status          string // online / offline
	Metrics         *agentpb.MetricsSample
	ReconnectReason string // "upgrade", "maintenance"
	TrafficLimitGB       float64
	TrafficCalcType      string
	TrafficResetDay      int
	ExpiresAt            string // 资费到期时间（yyyy/MM/dd，来自主机财务与规格配置）
	AutoRenewal          bool
	RenewalURL           string
	RedirectFailedTarget string
}

// HostProvider supplies the current host list to the monitor. The registry
// implements this interface.
type HostProvider interface {
	ListHosts() []HostInfo
	ClearReconnectReason(hostID string)
}

// CertInfo is a snapshot of a certificate used for expiry evaluation.
type CertInfo struct {
	ID        string
	Domains   []string
	NotBefore time.Time
	NotAfter  time.Time
	AutoRenew bool
}

// CertProvider supplies the current certificate list to the monitor.
type CertProvider interface {
	ListCerts() []CertInfo
}

// CertProviderFunc adapts a plain function to the CertProvider interface.
type CertProviderFunc func() []CertInfo

// ListCerts implements CertProvider.
func (f CertProviderFunc) ListCerts() []CertInfo { return f() }

// Monitor periodically evaluates alert rules against the live host state.
type Monitor struct {
	store        *Store
	provider     HostProvider
	certProvider CertProvider // optional: enables certificate expiry reminders
	// certReminderDays supplies the configured "days before expiry" for the
	// manual-certificate reminder (settings: certs.expiry_reminder_days).
	// Nil means the built-in default (30 days). Injected by the server
	// entrypoint so the alert package stays decoupled from the settings store.
	certReminderDays func() int
	metricsStore     *metrics.Store
	aiAssistant      *ai.Assistant
	log              *slog.Logger
	stop             chan struct{}
	stopOnce         sync.Once

	mu        sync.Mutex
	startTime time.Time
	bootGrace time.Duration
	ready     bool

	prevStatus           map[string]string    // hostID -> "online" | "offline"
	startupOnlinePending map[string]bool      // known-at-start offline hosts: suppress first reconnect
	maintenanceUntil     map[string]time.Time // hostID -> maintenance expiration time
	cooldownUntil        map[string]time.Time // dedupKey -> cooldown expiration time

	// Webhook delivery: bounded queue drained by a fixed worker pool, started
	// lazily on first notify so tests that never call Start still deliver.
	whQueue    chan webhookJob
	whOnce     sync.Once
	whBackoff  time.Duration // base retry backoff; tests may shrink it
	whAttemptT time.Duration // per-attempt ctx timeout (the only timeout layer)
}

type webhookJob struct {
	cfg WebhookConfig
	ev  *Event
}

const (
	webhookQueueSize  = 256
	webhookWorkers    = 2
	webhookMaxRetries = 3
)

// NewMonitor creates a monitor that evaluates rules every interval.
// metricsStore and aiAssistant are optional (enable anomaly detection + AI
// interpretation when non-nil).
func NewMonitor(store *Store, provider HostProvider, metricsStore *metrics.Store, aiAssistant *ai.Assistant, log *slog.Logger) *Monitor {
	if log == nil {
		log = slog.Default()
	}
	m := &Monitor{
		store:                store,
		provider:             provider,
		metricsStore:         metricsStore,
		aiAssistant:          aiAssistant,
		log:                  log,
		stop:                 make(chan struct{}),
		startTime:            time.Now(),
		bootGrace:            90 * time.Second, // aligns with reaper window (heartbeatSec 30s * heartbeatGraceFactor 3)
		prevStatus:           make(map[string]string),
		startupOnlinePending: make(map[string]bool),
		maintenanceUntil:     make(map[string]time.Time),
		cooldownUntil:        make(map[string]time.Time),
		whQueue:              make(chan webhookJob, webhookQueueSize),
		whBackoff:            time.Second,
		whAttemptT:           15 * time.Second,
	}
	// Re-arm cooldown windows that outlived the process, so a restart inside
	// the window does not deliver the same notification twice.
	if store != nil {
		for _, e := range store.ListEvents(0) {
			if e.DedupKey != "" && !e.CooldownUntil.IsZero() {
				m.cooldownUntil[e.DedupKey] = e.CooldownUntil
			}
		}
	}
	return m
}

// SetHostMaintenance sets a maintenance suppression window for a host (e.g. during upgrade).
// While active, online and offline state changes will not trigger alert events.
func (m *Monitor) SetHostMaintenance(hostID string, duration time.Duration, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	until := time.Now().Add(duration)
	m.maintenanceUntil[hostID] = until
	m.log.Info("host placed into scheduled maintenance", "host_id", hostID, "duration", duration, "reason", reason, "until", until)
}

// InMaintenance checks if a host is currently within an active maintenance window.
func (m *Monitor) InMaintenance(hostID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.maintenanceUntil[hostID]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(m.maintenanceUntil, hostID)
		return false
	}
	return true
}

// ClearHostMaintenance ends a maintenance window early (e.g. the host is
// unbound or the upgrade was cancelled).
func (m *Monitor) ClearHostMaintenance(hostID string) {
	m.mu.Lock()
	delete(m.maintenanceUntil, hostID)
	m.mu.Unlock()
}

// RemoveHost cleans up per-host alert tracking and resolves any open events
// when a host is unbound/deleted.
func (m *Monitor) RemoveHost(hostID string) {
	m.mu.Lock()
	delete(m.prevStatus, hostID)
	delete(m.startupOnlinePending, hostID)
	delete(m.maintenanceUntil, hostID)
	m.mu.Unlock()
	if m.store != nil {
		m.store.RemoveHostState(hostID)
	}
}

// sweepMaintenance drops expired maintenance windows. InMaintenance only
// cleans up the entries it happens to be asked about, so without this sweep
// hosts that go away (unbound, never evaluated again) leak map entries.
func (m *Monitor) sweepMaintenance() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for id, until := range m.maintenanceUntil {
		if now.After(until) {
			delete(m.maintenanceUntil, id)
		}
	}
}

// sweepCooldowns drops expired cooldown windows. Emit only consults the entry
// it happens to be asked about, so a key that never fires again (a removed
// user, a one-off command) would otherwise stay in the map forever.
func (m *Monitor) sweepCooldowns() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, until := range m.cooldownUntil {
		if now.After(until) {
			delete(m.cooldownUntil, key)
		}
	}
}

// SetCertProvider attaches the certificate source used by the built-in
// certificate expiry reminder. Nil (default) disables the check.
func (m *Monitor) SetCertProvider(p CertProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.certProvider = p
}

// certProviderSnapshot returns the attached provider under lock.
func (m *Monitor) certProviderSnapshot() CertProvider {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.certProvider
}

// SetCertExpiryReminderDays injects the manual-certificate reminder lead-time
// source. A nil provider restores the built-in default (30 days).
func (m *Monitor) SetCertExpiryReminderDays(fn func() int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.certReminderDays = fn
}

// certReminderDaysOrDefault returns the configured reminder lead time in
// days, clamped to the registry bounds, defaulting to 30.
func (m *Monitor) certReminderDaysOrDefault() int {
	m.mu.Lock()
	fn := m.certReminderDays
	m.mu.Unlock()
	if fn == nil {
		return defaultCertReminderDays
	}
	if d := fn(); d >= 1 && d <= 90 {
		return d
	}
	return defaultCertReminderDays
}

// SetBootGraceForTest overrides the cold-start suppression window in tests.
func (m *Monitor) SetBootGraceForTest(d time.Duration) {
	m.mu.Lock()
	m.bootGrace = d
	m.mu.Unlock()
}

// Start launches the monitor goroutine. It runs until Stop is called.
func (m *Monitor) Start(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	m.log.Info("alert monitor started", "interval", interval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stop:
			return
		case <-ticker.C:
			m.evaluate()
		}
	}
}

// Stop halts the monitor.
func (m *Monitor) Stop() {
	m.stopOnce.Do(func() {
		close(m.stop)
	})
}

func (m *Monitor) evaluate() {
	defer func() {
		if r := recover(); r != nil {
			m.log.Error("alert monitor evaluate recovered from panic", "panic", r)
		}
	}()

	m.log.Debug("alert monitor evaluate tick started")

	// Alert storm suppression: if >20 events fired in the last 5 minutes,
	// collapse them into a single summary event and downgrade the rest.
	m.suppressStorm()
	m.sweepMaintenance()
	m.sweepCooldowns()

	rules := m.store.ListRules()
	hosts := m.provider.ListHosts()

	m.mu.Lock()
	firstRun := !m.ready && len(m.prevStatus) == 0
	isBootstrapping := !m.ready && time.Since(m.startTime) < m.bootGrace
	boundaryRun := false
	if firstRun {
		// Establish a baseline from the persisted registry. Hosts may be loaded
		// as offline and reconnect asynchronously; none of this is an alert.
		for _, host := range hosts {
			m.prevStatus[host.ID] = host.Status
			if host.Status == "online" {
				for _, rule := range rules {
					if rule.Type == RuleOnline {
						m.store.setFiring(rule.ID+":"+host.ID, true)
					}
				}
			}
		}
	}
	if !isBootstrapping && !m.ready {
		// The first tick after the grace window is a synchronization boundary,
		// not a notification tick. This catches agents that reconnect just after
		// the grace deadline and prevents a false offline -> online transition.
		for _, host := range hosts {
			m.prevStatus[host.ID] = host.Status
			if host.Status == "online" {
				for _, rule := range rules {
					if rule.Type == RuleOnline {
						m.store.setFiring(rule.ID+":"+host.ID, true)
					}
				}
			}
		}
		m.ready = true
		boundaryRun = true
	}
	m.mu.Unlock()

	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		// During startup and on the first post-startup synchronization tick,
		// suppress both edge rules. Resource rules continue to be evaluated.
		if (isBootstrapping || boundaryRun) && (rule.Type == RuleOnline || rule.Type == RuleOffline) {
			continue
		}
		for _, host := range hosts {
			if !matchesFilter(host, rule) {
				continue
			}
			m.checkRule(rule, host)
		}
	}

	// 评估各主机的专属月流量配额超标、阶梯续费提醒、重定向失败
	for _, host := range hosts {
		m.checkHostTraffic(host)
		m.checkHostExpiry(host)
		m.checkHostRedirectFailed(host)
	}

	// 证书到期提醒：手动签发 / 手动上传的证书不会自动续期，到期阈值内提醒一次
	if cp := m.certProviderSnapshot(); cp != nil {
		m.checkCertExpiry(cp.ListCerts())
	}

	m.mu.Lock()
	for _, host := range hosts {
		m.prevStatus[host.ID] = host.Status
	}
	m.mu.Unlock()

	m.log.Debug("alert monitor evaluate tick finished", "rules", len(rules), "hosts", len(hosts))
}

// suppressStorm detects alert storms (>20 events in 5 min) and merges them
// into a single critical summary event, downgrading the originals to info.
func (m *Monitor) suppressStorm() {
	now := time.Now()
	windowStart := now.Add(-5 * time.Minute)

	m.store.mu.Lock()
	var recent []*Event
	for _, e := range m.store.events {
		if e.FiredAt.After(windowStart) && !e.Resolved {
			recent = append(recent, e)
		}
	}
	// Only suppress if we crossed the threshold and haven't already summarized
	// this storm (avoid re-summarizing every tick). We detect "already
	// summarized" by checking if a storm summary event exists in this window.
	alreadySummarized := false
	for _, e := range recent {
		if e.RuleID == "__storm__" {
			alreadySummarized = true
			break
		}
	}
	if len(recent) < 20 || alreadySummarized {
		m.store.mu.Unlock()
		return
	}

	// Downgrade all recent events to info severity.
	for _, e := range recent {
		e.Severity = SeverityInfo
	}
	// Build a storm summary.
	summary := &Event{
		ID:       randomID(),
		RuleID:   "__storm__",
		RuleName: "告警风暴",
		Severity: SeverityCritical,
		Message:  fmt.Sprintf("告警风暴：过去 5 分钟内触发 %d 条告警，已合并降噪", len(recent)),
		FiredAt:  now,
	}
	m.store.events = append(m.store.events, summary)
	m.store.mu.Unlock()
	_ = m.store.persist()
	m.log.Warn("alert storm suppressed", "count", len(recent))
	// AI-generate a storm summary interpretation.
	m.interpretAsync(summary)
}

func matchesFilter(host HostInfo, rule *Rule) bool {
	if rule.HostFilter != "" {
		if !contains(host.Hostname, rule.HostFilter) {
			return false
		}
	}
	if rule.GroupFilter != "" {
		// A host matches when any of its groups equals the filter.
		matched := false
		for _, g := range host.Groups {
			if g == rule.GroupFilter {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || (len(s) > 0 && indexOf(s, sub) >= 0))
}

func indexOf(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// checkHostTraffic directly evaluates host-specific traffic quotas (80% warning, 100% critical)
// without requiring manual setup in the global alert rule list.
func (m *Monitor) checkHostTraffic(host HostInfo) {
	quotaGB := host.TrafficLimitGB
	if quotaGB <= 0 || host.Metrics == nil {
		return
	}

	var used int64
	calcDesc := "双向"
	switch host.TrafficCalcType {
	case "out":
		used = host.Metrics.GetMonthTx()
		calcDesc = "出向"
	case "in":
		used = host.Metrics.GetMonthRx()
		calcDesc = "入向"
	default:
		used = host.Metrics.GetMonthRx() + host.Metrics.GetMonthTx()
		calcDesc = "双向"
	}

	quotaBytes := quotaGB * (1 << 30) // binary GB (1 GB = 1024^3 B), matching the panel label and Alibaba's traffic-GB definition
	pct := float64(used) / quotaBytes * 100

	// We define two tiers: 100% (critical) and 80% (warning)
	checkTier := func(tierName string, threshold float64, sev Severity) {
		key := "builtin-traffic-" + tierName + ":" + host.ID
		if pct >= threshold {
			if !m.store.isFiring(key) {
				inApp, allowWH := m.store.ScenarioEnabled("host.traffic_quota", sev)
				if !inApp && !allowWH {
					return
				}
				m.store.setFiring(key, true)
				msg := fmt.Sprintf("主机 %s 本月流量(%s) %s 已达到配额 %s 的 %.1f%% (告警阈值 %.0f%%)",
					host.Hostname, calcDesc, fmtGB(float64(used)/(1<<30)), fmtGB(quotaGB), pct, threshold)
				event := &Event{
					ID:           randomID(),
					Category:     CategoryHost,
					EventType:    "host.traffic_quota",
					RuleID:       "builtin-traffic-" + tierName,
					RuleName:     "月流量超额预警 (" + tierName + ")",
					Severity:     sev,
					HostID:       host.ID,
					Hostname:     host.Hostname,
					ResourceType: "host",
					ResourceID:   host.ID,
					ResourceName: host.Hostname,
					TargetRoute:  "/hosts/" + host.ID,
					DedupKey:     key,
					Message:      msg,
					FiredAt:      time.Now(),
				}
				if inApp {
					m.store.addEvent(event)
					_ = m.store.persist()
				}
				m.log.Warn("traffic quota alert fired", "host", host.Hostname, "severity", sev, "msg", msg)
				if allowWH {
					m.notify(event)
				}
				if inApp {
					m.interpretAsync(event)
				}
			}
		} else {
			if m.store.isFiring(key) {
				m.store.setFiring(key, false)
				m.resolveEvent("builtin-traffic-"+tierName, host.ID)
			}
		}
	}

	checkTier("80", 80, SeverityWarning)
	checkTier("100", 100, SeverityCritical)
}

// checkHostExpiry evaluates tiered server renewal reminders (30d / 7d / <=1d or
// overdue). When AutoRenewal is enabled, 30d/7d reminders are skipped and only
// a <=1d critical fallback reminder fires if the expiry date has not rolled.
func (m *Monitor) checkHostExpiry(host HostInfo) {
	tier30 := "builtin-expiry-remind:30d:" + host.ID
	tier7 := "builtin-expiry-remind:7d:" + host.ID
	tier1 := "builtin-expiry-remind:1d:" + host.ID
	legacy := "builtin-expiry-remind:" + host.ID

	if host.ExpiresAt == "" {
		for _, k := range []string{tier30, tier7, tier1} {
			if m.store.isFiring(k) {
				m.ResolveByKey(k)
			}
		}
		if m.store.isFiring(legacy) {
			m.store.setFiring(legacy, false)
			m.resolveLegacyEvent("builtin-expiry-remind", host.ID)
		}
		return
	}
	expiry, err := parseBillingDate(host.ExpiresAt)
	if err != nil {
		return
	}
	daysLeft := int(math.Ceil(time.Until(expiry).Hours() / 24))

	// Reminders written before the tiered keys existed carry no DedupKey and
	// are restored into the legacy firing key at load. Migrate them off on
	// every pass, not just the "already renewed" one, so a host that is still
	// inside the reminder window does not keep both an untiered and a tiered
	// reminder open.
	if m.store.isFiring(legacy) {
		m.store.setFiring(legacy, false)
		m.resolveLegacyEvent("builtin-expiry-remind", host.ID)
	}

	if daysLeft > 30 {
		for _, k := range []string{tier30, tier7, tier1} {
			if m.store.isFiring(k) {
				m.ResolveByKey(k)
			}
		}
		return
	}

	// Auto-renewal hosts skip the 30d/7d reminders. The flag may have been
	// switched on after one already fired, so clear those tiers too instead of
	// leaving them unresolved forever.
	if host.AutoRenewal && daysLeft > 1 {
		for _, k := range []string{tier30, tier7} {
			if m.store.isFiring(k) {
				m.ResolveByKey(k)
			}
		}
		return
	}

	var tier, key, msg string
	var sev Severity
	switch {
	case daysLeft <= 1:
		tier = "1d"
		key = tier1
		sev = SeverityCritical
		switch {
		case daysLeft < 0:
			msg = fmt.Sprintf("主机 %s 资费已于 %s 到期（已逾期 %d 天），请尽快续费", host.Hostname, host.ExpiresAt, -daysLeft)
		case daysLeft == 0:
			msg = fmt.Sprintf("主机 %s 资费将于今天 (%s) 到期，请立即续费", host.Hostname, host.ExpiresAt)
		default:
			msg = fmt.Sprintf("主机 %s 资费将于明天 (%s) 到期（剩余 1 天），请立即续费", host.Hostname, host.ExpiresAt)
		}
		if host.AutoRenewal {
			msg += "（已开启自动续费但到期日期尚未刷新，请核实扣款与余额）"
		}
	case daysLeft <= 7:
		tier = "7d"
		key = tier7
		sev = SeverityWarning
		msg = fmt.Sprintf("主机 %s 资费将于 %s 到期（剩余 %d 天），请及时安排续费", host.Hostname, host.ExpiresAt, daysLeft)
	default:
		tier = "30d"
		key = tier30
		sev = SeverityWarning
		msg = fmt.Sprintf("主机 %s 资费将于 %s 到期（剩余 %d 天），请提前安排续费", host.Hostname, host.ExpiresAt, daysLeft)
	}

	// Resolve any earlier lower-urgency tier so only the current tier stays active.
	if tier == "7d" && m.store.isFiring(tier30) {
		m.ResolveByKey(tier30)
	}
	if tier == "1d" {
		if m.store.isFiring(tier30) {
			m.ResolveByKey(tier30)
		}
		if m.store.isFiring(tier7) {
			m.ResolveByKey(tier7)
		}
	}

	if ev := m.Emit(EmitRequest{
		Category:     CategoryHost,
		EventType:    "host.expiry_remind",
		RuleID:       "builtin-expiry-remind",
		RuleName:     "服务器续费提醒",
		Severity:     sev,
		HostID:       host.ID,
		Hostname:     host.Hostname,
		ResourceType: "host",
		ResourceID:   host.ID,
		ResourceName: host.Hostname,
		TargetRoute:  "/hosts/" + host.ID,
		Message:      msg,
		DedupKey:     key,
		Stateful:     true,
	}); ev != nil {
		m.log.Info("host expiry reminder fired", "host", host.Hostname, "tier", tier, "expires_at", host.ExpiresAt, "days_left", daysLeft)
	}
}

func (m *Monitor) checkHostRedirectFailed(host HostInfo) {
	key := "builtin-redirect-failed:" + host.ID
	if host.RedirectFailedTarget == "" {
		if m.store.isFiring(key) {
			m.ResolveByKey(key)
		}
		return
	}
	m.Emit(EmitRequest{
		Category:     CategoryHost,
		EventType:    "host.redirect_failed",
		RuleID:       "builtin-redirect-failed",
		RuleName:     "Agent 重定向失败",
		Severity:     SeverityWarning,
		HostID:       host.ID,
		Hostname:     host.Hostname,
		ResourceType: "host",
		ResourceID:   host.ID,
		ResourceName: host.Hostname,
		TargetRoute:  "/hosts/" + host.ID,
		Message:      fmt.Sprintf("主机 %s 的 Agent 无法连通迁移目标 %s，已回退原控制端地址", host.Hostname, host.RedirectFailedTarget),
		DedupKey:     key,
		Stateful:     true,
	})
}

// parseBillingDate 解析「财务与规格」中配置的到期日期（yyyy/MM/dd，兼容 yyyy-MM-dd）。
func parseBillingDate(s string) (time.Time, error) {
	for _, layout := range []string{"2006/01/02", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized date format: %s", s)
}

// defaultCertReminderDays is the built-in reminder lead time (days) for
// certificates that never auto-renew, used when no provider is injected.
// Mirrors settings.DefaultCertRenewDays.
const defaultCertReminderDays = 30

// certExpiryThreshold mirrors the ACME auto-renew scaling: baseDays for
// classic 90-day certificates, 1/3 of validity for short-lived ones (e.g.
// Let's Encrypt IP certificates, ~6 days).
func certExpiryThreshold(notBefore, notAfter time.Time, baseDays int) time.Duration {
	threshold := time.Duration(baseDays) * 24 * time.Hour
	if validity := notAfter.Sub(notBefore); validity > 0 {
		if third := validity / 3; third < threshold {
			threshold = third
		}
	}
	return threshold
}

// checkCertExpiry 提醒不会自动续期的证书（手动 DNS-01 签发 / 手动上传）即将到期。
// 到期阈值内只触发一次（告警中心 + webhook）；证书被续期/替换（到期时间推后）后自动解除，
// 证书被删除后同步解除，避免 firing 状态泄漏。
func (m *Monitor) checkCertExpiry(certs []CertInfo) {
	reminderDays := m.certReminderDaysOrDefault()
	alive := make(map[string]bool, len(certs))
	for _, c := range certs {
		alive[c.ID] = true
		if c.AutoRenew {
			continue
		}
		threshold := certExpiryThreshold(c.NotBefore, c.NotAfter, reminderDays)
		daysLeft := int(math.Ceil(time.Until(c.NotAfter).Hours() / 24))
		key := firingKeyOf("builtin-cert-expiry", "", c.ID)
		if time.Until(c.NotAfter) <= threshold {
			if !m.store.isFiring(key) {
				inApp, allowWH := m.store.ScenarioEnabled("cert.expiry_remind", SeverityWarning)
				if !inApp && !allowWH {
					continue
				}
				m.store.setFiring(key, true)
				domains := strings.Join(c.Domains, ", ")
				var msg string
				switch {
				case daysLeft < 0:
					msg = fmt.Sprintf("证书 %s 已于 %s 过期，该证书不会自动续期，请重新签发或上传",
						domains, c.NotAfter.Format("2006-01-02"))
				case daysLeft == 0:
					msg = fmt.Sprintf("证书 %s 将于今天过期，该证书不会自动续期，请及时重新签发或上传", domains)
				default:
					msg = fmt.Sprintf("证书 %s 将于 %d 天后过期（%s），该证书不会自动续期，请提前重新签发或上传",
						domains, daysLeft, c.NotAfter.Format("2006-01-02"))
				}
				event := &Event{
					ID:           randomID(),
					Category:     CategoryCert,
					EventType:    "cert.expiry_remind",
					RuleID:       "builtin-cert-expiry",
					RuleName:     "证书到期提醒",
					Severity:     SeverityWarning,
					Hostname:     domains,
					CertID:       c.ID,
					ResourceType: "cert",
					ResourceID:   c.ID,
					ResourceName: domains,
					TargetRoute:  "/certs",
					DedupKey:     key,
					Message:      msg,
					FiredAt:      time.Now(),
				}
				if inApp {
					m.store.addEvent(event)
					_ = m.store.persist()
				}
				m.log.Info("certificate expiry reminder fired", "cert", c.ID, "domains", domains, "days_left", daysLeft)
				if allowWH {
					m.notify(event)
				}
			}
		} else if m.store.isFiring(key) {
			// 证书已续期/替换（到期时间推后到阈值以外），解除提醒
			m.store.setFiring(key, false)
			m.resolveCertEvent("builtin-cert-expiry", c.ID)
		}
	}
	// 证书被删除后，解除不再存在的提醒
	for _, id := range m.store.firingCertIDs("builtin-cert-expiry") {
		if !alive[id] {
			m.store.setFiring(firingKeyOf("builtin-cert-expiry", "", id), false)
			m.resolveCertEvent("builtin-cert-expiry", id)
		}
	}
}

func (m *Monitor) checkRule(rule *Rule, host HostInfo) {
	key := rule.ID + ":" + host.ID
	triggered := false
	message := ""

	switch rule.Type {
	case RuleOffline:
		if host.Status != "online" {
			// Suppress offline alert if the host is in an active maintenance window.
			if m.InMaintenance(host.ID) {
				// Reset the sustain window: without this a Duration rule keeps
				// banking time while suppressed and fires immediately once
				// maintenance ends, even for a fresh outage.
				m.store.clearPending(key)
				m.log.Debug("suppressing offline alert during maintenance", "host_id", host.ID, "hostname", host.Hostname)
				return
			}
			triggered = true
			message = fmt.Sprintf("主机 %s 已离线", host.Hostname)
		}
	case RuleOnline:
		m.mu.Lock()
		prev, hasPrev := m.prevStatus[host.ID]
		startupPending := m.startupOnlinePending[host.ID]
		booting := !m.ready
		m.mu.Unlock()
		if host.Status == "online" {
			// If host reconnected after upgrade or maintenance, clear maintenance and suppress online alert
			if host.ReconnectReason == "upgrade" || host.ReconnectReason == "maintenance" {
				m.mu.Lock()
				delete(m.maintenanceUntil, host.ID)
				m.mu.Unlock()
				m.store.setFiring(key, true)
				m.log.Info("host reconnected with planned reason, suppressing online alert", "host_id", host.ID, "hostname", host.Hostname, "reason", host.ReconnectReason)
				m.provider.ClearReconnectReason(host.ID)
				return
			}
			if m.InMaintenance(host.ID) {
				m.store.setFiring(key, true)
				m.log.Debug("suppressing online alert during maintenance", "host_id", host.ID, "hostname", host.Hostname)
				return
			}
			if booting && startupPending {
				// The host was already known before this server boot and has
				// merely reconnected during the grace window; never notify.
				return
			}

			// Edge-triggered: fire ONLY if previously observed as offline,
			// or if newly discovered (hasPrev == false).
			if (hasPrev && prev != "online") || !hasPrev {
				triggered = true
				message = fmt.Sprintf("主机 %s 已上线", host.Hostname)
			} else if m.store.isFiring(key) {
				// Steady-state online: keep triggered=true so the monitor does
				// not treat it as cleared and call resolveEvent/clearFiring.
				triggered = true
				message = fmt.Sprintf("主机 %s 已上线", host.Hostname)
			}
		}
	case RuleCPUHigh:
		if host.Metrics != nil && host.Metrics.GetCpuUsage() > rule.Threshold {
			triggered = true
			message = fmt.Sprintf("主机 %s CPU 使用率 %.1f%% 超过阈值 %.0f%%", host.Hostname, host.Metrics.GetCpuUsage(), rule.Threshold)
		}
	case RuleMemHigh:
		if host.Metrics != nil {
			memPct := 0.0
			if host.Metrics.GetMemTotal() > 0 {
				memPct = float64(host.Metrics.GetMemUsed()) / float64(host.Metrics.GetMemTotal()) * 100
			}
			if memPct > rule.Threshold {
				triggered = true
				message = fmt.Sprintf("主机 %s 内存使用率 %.1f%% 超过阈值 %.0f%%", host.Hostname, memPct, rule.Threshold)
			}
		}
	case RuleDiskHigh:
		if host.Metrics != nil {
			for _, mt := range host.Metrics.GetMounts() {
				pct := 0.0
				if mt.GetTotal() > 0 {
					pct = float64(mt.GetUsed()) / float64(mt.GetTotal()) * 100
				}
				if pct > rule.Threshold {
					triggered = true
					message = fmt.Sprintf("主机 %s 磁盘 %s 使用率 %.1f%% 超过阈值 %.0f%%", host.Hostname, mt.GetPath(), pct, rule.Threshold)
					break
				}
			}
		}
	case RuleAnomaly:
		if m.metricsStore != nil && host.Metrics != nil {
			triggered, message = m.detectAnomaly(rule, host)
		}
	case RuleProbeLatencyHigh:
		if host.Metrics != nil && rule.Threshold > 0 {
			triggered, message = detectProbeLatency(host, rule)
		}
	case RuleProbeLossHigh:
		if host.Metrics != nil && rule.Threshold > 0 {
			triggered, message = detectProbeLoss(host, rule)
		}
	}

	if triggered {
		// Rules with a Duration must hold their condition for that many seconds
		// before firing, so a single spike between two ticks cannot page anyone.
		if rule.Duration > 0 {
			held, seen := m.store.markPending(key, time.Now())
			if !seen || held < time.Duration(rule.Duration)*time.Second {
				return
			}
			message = fmt.Sprintf("%s（已持续 %s）", message, fmtDuration(held))
		}
		if !m.store.isFiring(key) {
			cat, evType := ruleCategoryAndEventType(rule.Type)
			inApp, allowWH := m.store.ScenarioEnabled(evType, rule.Severity)
			if !inApp && !allowWH {
				return
			}
			m.store.setFiring(key, true)
			event := &Event{
				ID:           randomID(),
				Category:     cat,
				EventType:    evType,
				RuleID:       rule.ID,
				RuleName:     rule.Name,
				Severity:     rule.Severity,
				HostID:       host.ID,
				Hostname:     host.Hostname,
				ResourceType: "host",
				ResourceID:   host.ID,
				ResourceName: host.Hostname,
				TargetRoute:  "/hosts/" + host.ID,
				Message:      message,
				FiredAt:      time.Now(),
			}
			if inApp {
				m.store.addEvent(event)
				_ = m.store.persist()
			}
			m.log.Warn("alert fired", "rule", rule.Name, "host", host.Hostname, "severity", rule.Severity, "msg", message)
			if allowWH {
				m.notify(event)
			}
			if inApp {
				// Asynchronously generate AI interpretation (best-effort, non-blocking).
				m.interpretAsync(event)
			}
		}
	} else {
		// Condition cleared — the sustain window restarts from scratch next time.
		m.store.clearPending(key)
		if m.store.isFiring(key) {
			m.store.setFiring(key, false)
			m.resolveEvent(rule.ID, host.ID)
		}
	}
}

// fmtDuration renders a sustain window in the coarsest useful unit.
func fmtDuration(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%.1f 小时", d.Hours())
	case d >= time.Minute:
		return fmt.Sprintf("%.0f 分钟", d.Minutes())
	default:
		return fmt.Sprintf("%.0f 秒", d.Seconds())
	}
}

// detectAnomaly pulls the last hour of a metric from the metrics store,
// computes mean and standard deviation, and triggers when the latest sample
// deviates more than threshold × σ from the mean. threshold is interpreted as
// the σ multiplier (default 3).
func (m *Monitor) detectAnomaly(rule *Rule, host HostInfo) (bool, string) {
	sigmaMult := rule.Threshold
	if sigmaMult <= 0 {
		sigmaMult = 3
	}
	metric := rule.Metric
	if metric == "" {
		metric = "cpu"
	}

	now := time.Now().Unix()
	from := now - 3600 // last 1 hour
	pts := m.metricsStore.QueryHistory(host.ID, from, now, 15)
	if len(pts) < 10 {
		return false, "" // not enough data for statistics
	}

	var values []float64
	var latest float64
	for i, pt := range pts {
		var v float64
		switch metric {
		case "cpu":
			v = pt.CPUUsage
		case "mem":
			if pt.MemTotal > 0 {
				v = float64(pt.MemUsed) / float64(pt.MemTotal) * 100
			}
		case "net_rx":
			v = pt.NetRx
		case "net_tx":
			v = pt.NetTx
		case "disk_read":
			v = pt.DiskRead
		case "disk_write":
			v = pt.DiskWrite
		default:
			v = pt.CPUUsage
		}
		values = append(values, v)
		if i == len(pts)-1 {
			latest = v
		}
	}

	mean, std := meanStddev(values)
	if std < 0.001 {
		return false, "" // no variance, can't detect anomaly
	}

	deviation := math.Abs(latest - mean)
	if deviation > sigmaMult*std {
		return true, fmt.Sprintf("主机 %s 的 %s 指标异常：当前 %.2f 偏离均值 %.2f 达 %.1fσ（超过 %.0fσ 阈值）",
			host.Hostname, metricLabel(metric), latest, mean, deviation/std, sigmaMult)
	}
	return false, ""
}

func metricLabel(m string) string {
	switch m {
	case "cpu":
		return "CPU"
	case "mem":
		return "内存"
	case "net_rx":
		return "网络接收"
	case "net_tx":
		return "网络发送"
	case "disk_read":
		return "磁盘读"
	case "disk_write":
		return "磁盘写"
	default:
		return m
	}
}

// fmtGB renders a decimal-GB value with precision adapted to its magnitude.
func fmtGB(v float64) string {
	switch {
	case v >= 100:
		return fmt.Sprintf("%.0f GB", v)
	case v >= 10:
		return fmt.Sprintf("%.1f GB", v)
	default:
		return fmt.Sprintf("%.2f GB", v)
	}
}

func meanStddev(values []float64) (mean, stddev float64) {
	n := float64(len(values))
	if n == 0 {
		return 0, 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	mean = sum / n
	var sqSum float64
	for _, v := range values {
		sqSum += (v - mean) * (v - mean)
	}
	stddev = math.Sqrt(sqSum / n)
	return
}

// interpretAsync generates an AI interpretation for an alert event in the
// background and appends it to the event. Non-blocking; failures are logged.
func (m *Monitor) interpretAsync(event *Event) {
	if m.aiAssistant == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		interpretation, err := m.aiAssistant.InterpretAlert(ctx, event.Message, event.HostID, "")
		if err != nil || interpretation == "" {
			return
		}
		m.store.mu.Lock()
		for _, e := range m.store.events {
			if e.ID == event.ID {
				e.AIInterpretation = interpretation
				break
			}
		}
		m.store.mu.Unlock()
		_ = m.store.persist()
	}()
}

func (m *Monitor) resolveEvent(ruleID, hostID string) {
	m.store.mu.Lock()
	for _, e := range m.store.events {
		if e.RuleID == ruleID && e.HostID == hostID && !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = time.Now()
		}
	}
	m.store.mu.Unlock()
	_ = m.store.persist()
}

// resolveLegacyEvent marks only the untiered reminders written before dedup
// keys existed as resolved. resolveEvent cannot be used for that: it matches
// every unresolved event of the rule, which would wipe a tiered reminder that
// fired earlier in the same evaluation pass.
func (m *Monitor) resolveLegacyEvent(ruleID, hostID string) {
	m.store.mu.Lock()
	changed := false
	now := time.Now()
	for _, e := range m.store.events {
		if e.RuleID == ruleID && e.HostID == hostID && e.DedupKey == "" && !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = now
			changed = true
		}
	}
	m.store.mu.Unlock()
	if changed {
		_ = m.store.persist()
	}
}

// resolveCertEvent marks unresolved certificate alerts (matched by CertID)
// as resolved.
func (m *Monitor) resolveCertEvent(ruleID, certID string) {
	m.store.mu.Lock()
	for _, e := range m.store.events {
		if e.RuleID == ruleID && e.CertID == certID && !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = time.Now()
		}
	}
	m.store.mu.Unlock()
	_ = m.store.persist()
}

func (m *Monitor) notify(e *Event) {
	cfg := m.store.GetWebhook()
	if !cfg.Enabled || cfg.URL == "" {
		return
	}
	if e != nil && cfg.MinSeverity != "" && !SeverityAtLeast(e.Severity, cfg.MinSeverity) {
		return
	}
	m.whOnce.Do(func() {
		for i := 0; i < webhookWorkers; i++ {
			go m.webhookWorker()
		}
	})
	select {
	case m.whQueue <- webhookJob{cfg: cfg, ev: e}:
	default:
		m.log.Warn("webhook queue full, notification dropped", "host", MaskWebhookURL(cfg.URL), "event_type", e.EventType, "rule", e.RuleName)
	}
}

func (m *Monitor) webhookWorker() {
	for {
		select {
		case <-m.stop:
			return
		case job := <-m.whQueue:
			m.deliverWebhook(job)
		}
	}
}

// webhookRetryable: network errors (status 0), 5xx and 429 are transient;
// any other 4xx or a 2xx with a platform errcode is final.
func webhookRetryable(status int) bool {
	return status == 0 || status == 429 || status >= 500
}

func (m *Monitor) deliverWebhook(job webhookJob) {
	safeURL := MaskWebhookURL(job.cfg.URL)
	backoff := m.whBackoff
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), m.whAttemptT)
		status, respStr, err := SendWebhook(ctx, job.cfg, job.ev)
		cancel()
		if err == nil {
			m.log.Info("webhook notified successfully", "url", safeURL, "status", status, "attempt", attempt+1)
			return
		}
		if !webhookRetryable(status) || attempt >= webhookMaxRetries {
			m.log.Warn("webhook notify failed", "url", safeURL, "status", status, "attempt", attempt+1, "err", err, "resp", respStr)
			return
		}
		select {
		case <-m.stop:
			return
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// EmitRequest describes an event-driven message or alert published via Monitor.Emit.
type EmitRequest struct {
	Category     EventCategory
	EventType    string
	RuleID       string
	RuleName     string
	Severity     Severity
	HostID       string
	Hostname     string
	CertID       string
	ResourceType string
	ResourceID   string
	ResourceName string
	TargetRoute  string
	Message      string
	DedupKey     string
	Cooldown     time.Duration
	Stateful     bool
	AIInterpret  bool
}

// Emit publishes an event-driven notification/alert through the shared message
// center pipeline (scenario filtering, cooldown/stateful dedup, persistence,
// webhook delivery, and optional AI interpretation).
func (m *Monitor) Emit(req EmitRequest) *Event {
	if m == nil || m.store == nil {
		return nil
	}
	sev := req.Severity
	if sev == "" {
		sev = SeverityInfo
	}
	inApp, allowWH := m.store.ScenarioEnabled(req.EventType, sev)
	if !inApp && !allowWH {
		return nil
	}
	// Stateful check first: an already-firing key must not consume (and
	// thereby extend) a cooldown window it never delivered under.
	claimed := false
	if req.Stateful && req.DedupKey != "" {
		if !m.store.trySetFiring(req.DedupKey) {
			return nil
		}
		claimed = true
	}
	var cooldownUntil time.Time
	if req.Cooldown > 0 && req.DedupKey != "" {
		now := time.Now()
		m.mu.Lock()
		if until, ok := m.cooldownUntil[req.DedupKey]; ok && now.Before(until) {
			m.mu.Unlock()
			if claimed {
				m.store.setFiring(req.DedupKey, false)
			}
			return nil
		}
		cooldownUntil = now.Add(req.Cooldown)
		m.cooldownUntil[req.DedupKey] = cooldownUntil
		m.mu.Unlock()
	}

	ruleID := req.RuleID
	if ruleID == "" {
		ruleID = req.EventType
	}
	stateful := req.Stateful
	ev := &Event{
		ID:            randomID(),
		Category:      req.Category,
		EventType:     req.EventType,
		RuleID:        ruleID,
		RuleName:      req.RuleName,
		Severity:      sev,
		HostID:        req.HostID,
		Hostname:      req.Hostname,
		CertID:        req.CertID,
		ResourceType:  req.ResourceType,
		ResourceID:    req.ResourceID,
		ResourceName:  req.ResourceName,
		TargetRoute:   req.TargetRoute,
		DedupKey:      req.DedupKey,
		Stateful:      &stateful,
		CooldownUntil: cooldownUntil,
		Message:       req.Message,
		FiredAt:       time.Now(),
	}
	ev.Category = InferCategory(ev)
	ev.TargetRoute = InferTargetRoute(ev)

	if inApp {
		m.store.addEvent(ev)
		_ = m.store.persist()
	}
	if allowWH {
		m.notify(ev)
	}
	if inApp && req.AIInterpret {
		m.interpretAsync(ev)
	}
	return ev
}

// ResolveByKey clears a stateful firing key, drops any active cooldown for it,
// and marks any matching unresolved events as resolved.
func (m *Monitor) ResolveByKey(dedupKey string) {
	if m == nil || m.store == nil || dedupKey == "" {
		return
	}
	m.store.setFiring(dedupKey, false)
	m.mu.Lock()
	delete(m.cooldownUntil, dedupKey)
	m.mu.Unlock()
	m.store.mu.Lock()
	changed := false
	now := time.Now()
	for _, e := range m.store.events {
		if e.DedupKey == dedupKey && !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = now
			changed = true
		}
	}
	m.store.mu.Unlock()
	if changed {
		_ = m.store.persist()
	}
}

func ruleCategoryAndEventType(rt RuleType) (EventCategory, string) {
	switch rt {
	case RuleOnline:
		return CategoryHost, "host.online"
	case RuleOffline:
		return CategoryHost, "host.offline"
	case RuleProbeLatencyHigh, RuleProbeLossHigh:
		return CategoryNetwork, "network.probe_alert"
	default:
		return CategoryHost, "host.resource_alert"
	}
}

func probeCarrierLabel(k string) string {
	switch k {
	case "telecom":
		return "电信"
	case "unicom":
		return "联通"
	case "mobile":
		return "移动"
	default:
		return k
	}
}

func probeCarrierKeys(metric string) []string {
	switch metric {
	case "telecom", "unicom", "mobile":
		return []string{metric}
	default:
		return []string{"telecom", "unicom", "mobile"}
	}
}

func detectProbeLatency(host HostInfo, rule *Rule) (bool, string) {
	results := host.Metrics.GetProbeResults()
	if len(results) == 0 {
		return false, ""
	}
	var worstCarrier string
	var worstVal float64
	for _, k := range probeCarrierKeys(rule.Metric) {
		pr, ok := results[k]
		if !ok || pr == nil {
			continue
		}
		if lat := pr.GetLatencyMs(); lat > rule.Threshold && lat > worstVal {
			worstVal = lat
			worstCarrier = k
		}
	}
	if worstCarrier == "" {
		return false, ""
	}
	return true, fmt.Sprintf("主机 %s %s网络延迟 %.0f ms 超过阈值 %.0f ms",
		host.Hostname, probeCarrierLabel(worstCarrier), worstVal, rule.Threshold)
}

func detectProbeLoss(host HostInfo, rule *Rule) (bool, string) {
	results := host.Metrics.GetProbeResults()
	if len(results) == 0 {
		return false, ""
	}
	var worstCarrier string
	worstVal := -1.0
	for _, k := range probeCarrierKeys(rule.Metric) {
		pr, ok := results[k]
		if !ok || pr == nil {
			continue
		}
		if loss := pr.GetLossPct(); loss > rule.Threshold && loss > worstVal {
			worstVal = loss
			worstCarrier = k
		}
	}
	if worstCarrier == "" {
		return false, ""
	}
	return true, fmt.Sprintf("主机 %s %s网络丢包率 %.1f%% 超过阈值 %.0f%%",
		host.Hostname, probeCarrierLabel(worstCarrier), worstVal, rule.Threshold)
}

// ---- Registry adapter ----

// registryAdapter adapts *rpc.Registry to the HostProvider interface.
type registryAdapter struct {
	reg *rpc.Registry
}

// NewHostProvider wraps a registry as a HostProvider.
func NewHostProvider(reg *rpc.Registry) HostProvider {
	return &registryAdapter{reg: reg}
}

func (a *registryAdapter) ListHosts() []HostInfo {
	agents := a.reg.ListAgents()
	out := make([]HostInfo, 0, len(agents))
	for _, ag := range agents {
		hi := HostInfo{
			ID:                   ag.ID,
			Hostname:             ag.Hostname,
			Groups:               ag.Groups,
			Status:               ag.Status,
			ReconnectReason:      ag.ReconnectReason,
			TrafficLimitGB:       ag.TrafficLimitGB,
			TrafficCalcType:      ag.TrafficCalcType,
			TrafficResetDay:      ag.TrafficResetDay,
			ExpiresAt:            ag.ExpiresAt,
			AutoRenewal:          ag.AutoRenewal,
			RenewalURL:           ag.RenewalURL,
			RedirectFailedTarget: ag.RedirectFailedTarget,
		}
		hub := a.reg.Hub(ag.ID)
		if hub != nil {
			hi.Metrics = hub.LastMetrics()
		}
		out = append(out, hi)
	}
	return out
}

func (a *registryAdapter) ClearReconnectReason(hostID string) {
	if a.reg != nil {
		a.reg.ClearReconnectReason(hostID)
	}
}
