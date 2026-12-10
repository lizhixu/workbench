// Package alert implements rule-based alerting for the control server.
//
// Rules are JSON-persisted and evaluated periodically by a Monitor goroutine
// against the live agent registry. When a rule fires, an Event is recorded
// and (if configured) a webhook notification is sent. Events are also
// persisted so the audit trail survives restarts.
package alert

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultFlushDelay is the coalescing window for deferred persistence: bursts
// of Emit / tick writes inside this window are merged into one disk write.
const defaultFlushDelay = 1500 * time.Millisecond

// EventFilter narrows QueryEvents. Empty fields match everything. Status is
// "", "unread" or "resolved".
type EventFilter struct {
	Category string
	Severity string
	Status   string
}

// RuleType enumerates the supported alert rule conditions.
type RuleType string

const (
	RuleOffline          RuleType = "offline"            // agent goes offline
	RuleOnline           RuleType = "online"             // agent comes online
	RuleCPUHigh          RuleType = "cpu_high"           // CPU usage > threshold % for duration
	RuleMemHigh          RuleType = "mem_high"           // memory usage > threshold % for duration
	RuleDiskHigh         RuleType = "disk_high"          // any mount usage > threshold %
	RuleAnomaly          RuleType = "anomaly"            // AI/statistical anomaly: value deviates > threshold × σ from recent mean
	RuleProbeLatencyHigh RuleType = "probe_latency_high" // ISP TCP probe latency > threshold ms
	RuleProbeLossHigh    RuleType = "probe_loss_high"    // ISP TCP probe loss > threshold %
)

// Severity classifies alert events.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// Rule defines an alert condition.
type Rule struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Type        RuleType  `json:"type"`
	Severity    Severity  `json:"severity"`
	Threshold   float64   `json:"threshold"`        // e.g. 90 for 90%; for anomaly = σ multiplier (e.g. 3)
	Duration    int       `json:"duration"`         // seconds the condition must hold (0 = immediate)
	Metric      string    `json:"metric,omitempty"` // for anomaly: cpu / mem / net_rx / net_tx / disk_read / disk_write
	HostFilter  string    `json:"host_filter"`      // empty = all hosts; otherwise hostname substring
	GroupFilter string    `json:"group_filter"`     // empty = all groups
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
}

// Event is a fired alert or notification.
type Event struct {
	ID           string        `json:"id"`
	Category     EventCategory `json:"category,omitempty"`
	EventType    string        `json:"event_type,omitempty"`
	RuleID       string        `json:"rule_id"`
	RuleName     string        `json:"rule_name"`
	Severity     Severity      `json:"severity"`
	HostID       string        `json:"host_id"`
	Hostname     string        `json:"hostname"`
	CertID       string        `json:"cert_id,omitempty"` // set for certificate alerts (e.g. builtin-cert-expiry)
	ResourceType string        `json:"resource_type,omitempty"`
	ResourceID   string        `json:"resource_id,omitempty"`
	ResourceName string        `json:"resource_name,omitempty"`
	TargetRoute  string        `json:"target_route,omitempty"`
	DedupKey     string        `json:"dedup_key,omitempty"`
	// Stateful marks an event whose dedup key must be re-armed after a
	// restart. Nil means the record predates the field, so load() keeps the
	// legacy behaviour of restoring both the dedup key and the rule:host key.
	Stateful *bool `json:"stateful,omitempty"`
	// CooldownUntil is when a cooldown-only dedup key may fire again.
	// Persisted so a restart inside the window does not notify twice.
	CooldownUntil    time.Time `json:"cooldown_until,omitempty"`
	Message          string    `json:"message"`
	FiredAt          time.Time `json:"fired_at"`
	Resolved         bool      `json:"resolved"`
	ResolvedAt       time.Time `json:"resolved_at,omitempty"`
	AIInterpretation string    `json:"ai_interpretation,omitempty"` // AI-generated root-cause/suggestion
}

// firingKeyOf returns the dedup key for an event: ruleID:hostID for host
// alerts, ruleID:cert:<certID> for certificate alerts. The ":cert:" segment
// keeps certificate keys from colliding with host keys.
func firingKeyOf(ruleID, hostID, certID string) string {
	if certID != "" {
		return ruleID + ":cert:" + certID
	}
	return ruleID + ":" + hostID
}

// WebhookConfig defines where notifications are sent.
type WebhookConfig struct {
	URL         string   `json:"url"`
	Secret      string   `json:"secret"`
	Enabled     bool     `json:"enabled"`
	MinSeverity Severity `json:"min_severity,omitempty"`
}

// Store persists rules, events, webhook config, and scenario subscriptions.
type Store struct {
	mu        sync.RWMutex
	rules     map[string]*Rule
	events    []*Event
	webhook   WebhookConfig
	scenarios map[string]ScenarioPref
	filePath  string
	// Track which rules are currently firing per host (to avoid duplicate events).
	firing map[string]bool // key = ruleID:hostID or DedupKey
	// Track when each rule:host condition was first observed true, so rules with
	// a Duration only fire once the condition has held that long. In-memory only:
	// a restart deliberately restarts every sustain window rather than firing on
	// a window it never actually observed.
	pending map[string]time.Time // key = ruleID:hostID

	// persistMu serialises snapshot+write so concurrent persists cannot land
	// out of order (an older snapshot overwriting a newer one).
	persistMu sync.Mutex
	// Deferred persistence: markDirty arms a single timer; Flush writes once.
	flushMu    sync.Mutex
	flushTimer *time.Timer
	// flushGen disambiguates timers: a stale timer callback must not clear a
	// newer timer that was armed after it fired.
	flushGen   uint64
	flushDelay time.Duration
	dirty      bool
	closed     bool
	// persistWrites counts successful disk writes (observability / tests).
	persistWrites atomic.Int64
}

// NewStore loads (or creates) the alert store.
func NewStore(dataDir string) (*Store, error) {
	if dataDir == "" {
		dataDir = filepath.Join(os.TempDir(), "watchman")
	}
	s := &Store{
		rules:      map[string]*Rule{},
		scenarios:  map[string]ScenarioPref{},
		filePath:   filepath.Join(dataDir, "alerts.json"),
		firing:     map[string]bool{},
		pending:    map[string]time.Time{},
		flushDelay: defaultFlushDelay,
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	// Seed the built-in "host online"/"host offline" rules (AGENTS.md 3.11:
	// built-in monitor items). Idempotent: only inserts when no rule of that
	// type exists, so users who delete or customise a default keep their change.
	s.seedBuiltinRules()
	return s, nil
}

// seedBuiltinRules installs the built-in online/offline notification rules the
// first time the store is created, so out-of-the-box deployments get host
// up/down alerts without manual setup. Existing rules of the same type are left
// untouched.
func (s *Store) seedBuiltinRules() {
	seeds := []*Rule{
		{
			ID:       "builtin-online",
			Name:     "主机上线通知",
			Type:     RuleOnline,
			Severity: SeverityInfo,
			Enabled:  true,
		},
		{
			ID:       "builtin-offline",
			Name:     "主机离线告警",
			Type:     RuleOffline,
			Severity: SeverityCritical,
			Enabled:  true,
		},
	}

	existing := map[RuleType]bool{}
	for _, r := range s.rules {
		existing[r.Type] = true
	}

	changed := false
	for _, seed := range seeds {
		if existing[seed.Type] {
			continue
		}
		seed.CreatedAt = time.Now()
		s.rules[seed.ID] = seed
		changed = true
	}
	if changed {
		_ = s.persist()
	}
}

type persisted struct {
	Rules     []*Rule                 `json:"rules"`
	Events    []*Event                `json:"events"`
	Webhook   WebhookConfig           `json:"webhook"`
	Scenarios map[string]ScenarioPref `json:"scenarios,omitempty"`
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	s.mu.Lock()
	for _, r := range p.Rules {
		s.rules[r.ID] = r
	}
	s.events = p.Events
	s.webhook = p.Webhook
	for k, pref := range p.Scenarios {
		if IsKnownScenario(k) {
			s.scenarios[k] = pref
		}
	}
	// Restore active alerts into s.firing so a server restart does not re-fire
	// existing un-resolved alerts (CPU/mem/disk high, offline, cert expiry, etc.)
	// and backfill legacy category/target_route fields.
	for _, e := range s.events {
		e.Category = InferCategory(e)
		e.TargetRoute = InferTargetRoute(e)
		if e.Resolved {
			continue
		}
		// Cooldown-only events must not re-arm anything: their dedup key is
		// time-boxed rather than state-derived, and re-arming the rule:host
		// key would suppress the rule engine's own alerts for that host.
		stateful := e.Stateful == nil || *e.Stateful
		if stateful && e.DedupKey != "" {
			s.firing[e.DedupKey] = true
		}
		if !stateful || e.RuleID == "" {
			continue
		}
		if e.CertID != "" {
			s.firing[firingKeyOf(e.RuleID, "", e.CertID)] = true
			continue
		}
		if e.HostID != "" {
			s.firing[firingKeyOf(e.RuleID, e.HostID, "")] = true
		}
	}
	// Deduplicate redundant historical "builtin-online" events for the same host:
	// Server restarts previously generated duplicate "host online" notifications
	// on each boot. Keep only the most recent online notification per host.
	s.dedupHistoricalOnlineEventsLocked()
	s.mu.Unlock()
	return nil
}

// dedupHistoricalOnlineEventsLocked cleans up duplicate historical online events
// generated by previous control server restarts. Caller must hold s.mu.
func (s *Store) dedupHistoricalOnlineEventsLocked() {
	seenOnlineHost := make(map[string]bool)
	var filtered []*Event
	// Events are stored chronological (oldest to newest). Iterate in reverse to
	// retain the most recent online notification per host.
	for i := len(s.events) - 1; i >= 0; i-- {
		e := s.events[i]
		if e.RuleID == "builtin-online" {
			if seenOnlineHost[e.HostID] {
				continue
			}
			seenOnlineHost[e.HostID] = true
		}
		filtered = append(filtered, e)
	}
	// Reverse back to chronological order.
	for i, j := 0, len(filtered)-1; i < j; i, j = i+1, j-1 {
		filtered[i], filtered[j] = filtered[j], filtered[i]
	}
	if len(filtered) != len(s.events) {
		s.events = filtered
		_ = s.persistLocked()
	}
}

func (s *Store) snapshotForPersistLocked() persisted {
	rules := make([]*Rule, 0, len(s.rules))
	for _, r := range s.rules {
		rules = append(rules, r)
	}
	events := make([]*Event, len(s.events))
	// Value-clone every event so the marshalled snapshot is decoupled from the
	// live records: a later mutation of s.events (resolve/ack) must not leak
	// into a snapshot that another goroutine is still serialising.
	for i, e := range s.events {
		cp := *e
		events[i] = &cp
	}
	if len(events) > 500 {
		events = events[len(events)-500:]
	}
	// Deep-copy scenarios into a fresh map so the snapshot never shares the
	// live map with a concurrent UpdateScenarios.
	scenarios := make(map[string]ScenarioPref, len(s.scenarios))
	for k, v := range s.scenarios {
		scenarios[k] = v
	}
	return persisted{
		Rules:     rules,
		Events:    events,
		Webhook:   s.webhook,
		Scenarios: scenarios,
	}
}

func atomicWriteFile(filePath string, data []byte) error {
	dir := filepath.Dir(filePath)
	tmp := filepath.Join(dir, fmt.Sprintf("%s.tmp.%d", filepath.Base(filePath), time.Now().UnixNano()))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filePath); err != nil {
		_ = os.Remove(filePath)
		if err2 := os.Rename(tmp, filePath); err2 != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

func (s *Store) persistLocked() error {
	p := s.snapshotForPersistLocked()
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.filePath, data)
}

func (s *Store) persist() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	s.mu.RLock()
	p := s.snapshotForPersistLocked()
	s.mu.RUnlock()

	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(s.filePath, data); err != nil {
		return err
	}
	s.persistWrites.Add(1)
	return nil
}

// markDirty schedules a deferred persist. All calls inside flushDelay share a
// single timer, so a burst of Emit / evaluate writes costs one disk write.
// After Close the store persists synchronously so nothing is lost.
// Caller must NOT hold s.mu.
func (s *Store) markDirty() {
	s.flushMu.Lock()
	s.dirty = true
	if s.closed {
		s.flushMu.Unlock()
		_ = s.Flush()
		return
	}
	if s.flushTimer == nil {
		s.flushGen++
		gen := s.flushGen
		s.flushTimer = time.AfterFunc(s.flushDelay, func() { s.flushFromTimer(gen) })
	}
	s.flushMu.Unlock()
}

func (s *Store) flushFromTimer(gen uint64) {
	s.flushMu.Lock()
	// A stale timer firing after Flush stopped/replaced it must not clobber a
	// newer timer (nor flush on its behalf): the live timer owns the write.
	if s.flushGen != gen {
		s.flushMu.Unlock()
		return
	}
	s.flushTimer = nil
	s.flushMu.Unlock()
	_ = s.Flush()
}

// Flush writes pending changes immediately (no-op when clean). On failure
// the store stays dirty so the next markDirty/Flush retries.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	if s.flushTimer != nil {
		s.flushTimer.Stop()
		s.flushTimer = nil
	}
	if !s.dirty {
		s.flushMu.Unlock()
		return nil
	}
	s.dirty = false
	s.flushMu.Unlock()
	if err := s.persist(); err != nil {
		s.flushMu.Lock()
		s.dirty = true
		s.flushMu.Unlock()
		return err
	}
	return nil
}

// Close flushes pending changes and switches to synchronous persistence for
// any late writers. Idempotent.
func (s *Store) Close() error {
	s.flushMu.Lock()
	s.closed = true
	s.flushMu.Unlock()
	err := s.Flush()
	// Wait for any in-flight persist() to finish writing and renaming
	// alerts.json before returning, so shutdown never races a background
	// flush that would otherwise keep writing after the process exits.
	s.persistMu.Lock()
	s.persistMu.Unlock()
	return err
}

// ---- Rules ----

func (s *Store) ListRules() []*Rule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Rule, 0, len(s.rules))
	for _, r := range s.rules {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) CreateRule(r *Rule) error {
	if r.ID == "" {
		r.ID = randomID()
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	s.mu.Lock()
	s.rules[r.ID] = r
	s.mu.Unlock()
	return s.persist()
}

func (s *Store) UpdateRule(r *Rule) error {
	s.mu.Lock()
	if _, ok := s.rules[r.ID]; !ok {
		s.mu.Unlock()
		return fmt.Errorf("rule not found")
	}
	s.rules[r.ID] = r
	s.mu.Unlock()
	return s.persist()
}

func (s *Store) DeleteRule(id string) error {
	s.mu.Lock()
	delete(s.rules, id)
	s.mu.Unlock()
	return s.persist()
}

// ---- Events ----

func (s *Store) ListEvents(limit int) []*Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit > 0 && len(s.events) > limit {
		out := make([]*Event, limit)
		for i, e := range s.events[len(s.events)-limit:] {
			cp := *e
			out[i] = &cp
		}
		return out
	}
	out := make([]*Event, len(s.events))
	for i, e := range s.events {
		cp := *e
		out[i] = &cp
	}
	return out
}

// QueryEvents filters the FULL event list (newest first scan) and returns at
// most limit matches in chronological order. limit <= 0 means no cap.
// Filtering before truncation keeps rare categories reachable even when they
// are older than the most recent `limit` events.
func (s *Store) QueryEvents(limit int, f EventFilter) []*Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Event, 0)
	for i := len(s.events) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		e := s.events[i]
		if f.Category != "" && string(InferCategory(e)) != f.Category {
			continue
		}
		if f.Severity != "" && string(e.Severity) != f.Severity {
			continue
		}
		if f.Status == "unread" && e.Resolved {
			continue
		}
		if f.Status == "resolved" && !e.Resolved {
			continue
		}
		cp := *e
		out = append(out, &cp)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// resolveWhere marks every unresolved event matching pred as resolved and
// schedules a deferred persist when anything changed.
func (s *Store) resolveWhere(pred func(*Event) bool) bool {
	s.mu.Lock()
	changed := false
	now := time.Now()
	for _, e := range s.events {
		if !e.Resolved && pred(e) {
			e.Resolved = true
			e.ResolvedAt = now
			changed = true
		}
	}
	s.mu.Unlock()
	if changed {
		s.markDirty()
	}
	return changed
}

// SetAIInterpretation attaches an AI interpretation to an event by ID.
func (s *Store) SetAIInterpretation(id, text string) {
	s.mu.Lock()
	found := false
	for _, e := range s.events {
		if e.ID == id {
			e.AIInterpretation = text
			found = true
			break
		}
	}
	s.mu.Unlock()
	if found {
		s.markDirty()
	}
}

// collapseStorm detects an alert storm (>= threshold unresolved events in the
// window, not yet summarised), downgrades them to info and appends a critical
// summary. Returns the summary (nil when no storm) and the event count.
func (s *Store) collapseStorm(now time.Time, window time.Duration, threshold int) (*Event, int) {
	windowStart := now.Add(-window)
	s.mu.Lock()
	var recent []*Event
	for _, e := range s.events {
		if e.FiredAt.After(windowStart) && !e.Resolved {
			recent = append(recent, e)
		}
	}
	for _, e := range recent {
		if e.RuleID == "__storm__" {
			s.mu.Unlock()
			return nil, 0
		}
	}
	if len(recent) < threshold {
		s.mu.Unlock()
		return nil, 0
	}
	for _, e := range recent {
		e.Severity = SeverityInfo
	}
	summary := &Event{
		ID:       randomID(),
		RuleID:   "__storm__",
		RuleName: "告警风暴",
		Severity: SeverityCritical,
		Message:  fmt.Sprintf("告警风暴：过去 5 分钟内触发 %d 条告警，已合并降噪", len(recent)),
		FiredAt:  now,
	}
	s.events = append(s.events, summary)
	s.mu.Unlock()
	s.markDirty()
	return summary, len(recent)
}

func (s *Store) addEvent(e *Event) {
	s.mu.Lock()
	s.events = append(s.events, e)
	if len(s.events) > 500 {
		s.events = s.events[len(s.events)-500:]
	}
	s.mu.Unlock()
}

// AckEvent marks an event as resolved.
func (s *Store) AckEvent(id string) error {
	s.mu.Lock()
	found := false
	for _, e := range s.events {
		if e.ID == id {
			e.Resolved = true
			e.ResolvedAt = time.Now()
			found = true
			break
		}
	}
	s.mu.Unlock()
	if !found {
		return fmt.Errorf("event not found")
	}
	return s.persist()
}

// AckAllEvents marks all unacknowledged events as resolved.
func (s *Store) AckAllEvents() error {
	s.mu.Lock()
	now := time.Now()
	for _, e := range s.events {
		if !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = now
		}
	}
	s.mu.Unlock()
	return s.persist()
}

// DeleteEvent removes a specific event by ID.
func (s *Store) DeleteEvent(id string) error {
	s.mu.Lock()
	idx := -1
	for i, e := range s.events {
		if e.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		s.mu.Unlock()
		return fmt.Errorf("event not found")
	}
	s.events = append(s.events[:idx], s.events[idx+1:]...)
	s.mu.Unlock()
	return s.persist()
}

// ClearEvents removes all events or only resolved events.
func (s *Store) ClearEvents(resolvedOnly bool) error {
	s.mu.Lock()
	if resolvedOnly {
		unresolved := make([]*Event, 0, len(s.events))
		for _, e := range s.events {
			if !e.Resolved {
				unresolved = append(unresolved, e)
			}
		}
		s.events = unresolved
	} else {
		s.events = make([]*Event, 0)
	}
	s.mu.Unlock()
	return s.persist()
}

// ---- Webhook ----

func (s *Store) GetWebhook() WebhookConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.webhook
}

func (s *Store) SetWebhook(w WebhookConfig) error {
	s.mu.Lock()
	s.webhook = w
	s.mu.Unlock()
	return s.persist()
}

// ---- Scenarios ----

// ListScenarios returns all built-in scenarios merged with persisted user overrides.
func (s *Store) ListScenarios() []ScenarioItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ScenarioItem, 0, len(BuiltinScenarios))
	for _, def := range BuiltinScenarios {
		inApp := def.DefaultInApp
		webhook := def.DefaultWebhook
		if pref, ok := s.scenarios[def.Key]; ok {
			inApp = pref.InApp
			webhook = pref.Webhook
		}
		out = append(out, ScenarioItem{
			ScenarioDef: def,
			InApp:       inApp,
			Webhook:     webhook,
		})
	}
	return out
}

// UpdateScenarios applies overrides for the supplied scenario keys and persists.
// reset=true drops every stored override first (restore defaults). Only values
// that differ from the built-in default are stored; a pref equal to the default
// deletes the override so later default changes take effect.
func (s *Store) UpdateScenarios(reset bool, prefs map[string]ScenarioPref) error {
	for k := range prefs {
		if !IsKnownScenario(k) {
			return fmt.Errorf("unknown scenario: %s", k)
		}
	}
	s.mu.Lock()
	if reset || s.scenarios == nil {
		s.scenarios = map[string]ScenarioPref{}
	}
	for k, pref := range prefs {
		def := scenarioCatalog[k]
		if pref.InApp == def.DefaultInApp && pref.Webhook == def.DefaultWebhook {
			delete(s.scenarios, k)
			continue
		}
		s.scenarios[k] = pref
	}
	s.mu.Unlock()
	return s.persist()
}

// ScenarioEnabled returns whether in-app recording and webhook delivery are
// enabled for the given scenario key and event severity.
func (s *Store) ScenarioEnabled(eventType string, severity Severity) (inApp bool, webhook bool) {
	if eventType == "" {
		return true, true
	}
	def, ok := scenarioCatalog[eventType]
	if !ok {
		return true, true
	}
	inApp, wh := def.DefaultInApp, def.DefaultWebhook
	s.mu.RLock()
	if pref, hasOverride := s.scenarios[eventType]; hasOverride {
		inApp, wh = pref.InApp, pref.Webhook
	}
	s.mu.RUnlock()
	// Forced push is decided after overrides so a user override cannot
	// silently drop a critical restore failure.
	if eventType == "backup.restore_result" && severity == SeverityCritical {
		wh = true
	}
	return inApp, wh
}

// ---- Internal helpers ----

func (s *Store) isFiring(key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.firing[key]
}

// trySetFiring atomically claims a firing key if it is not already set.
func (s *Store) trySetFiring(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.firing[key] {
		return false
	}
	s.firing[key] = true
	return true
}

func (s *Store) setFiring(key string, v bool) {
	s.mu.Lock()
	if v {
		s.firing[key] = true
	} else {
		// Delete rather than store false: cleared keys would otherwise
		// accumulate for every rule:host pair that ever fired.
		delete(s.firing, key)
	}
	s.mu.Unlock()
}

// firingCertIDs returns the certificate IDs that currently hold an active
// firing entry for ruleID. Used to sweep reminders whose certificate was
// deleted while the alert was still firing.
func (s *Store) firingCertIDs(ruleID string) []string {
	prefix := ruleID + ":cert:"
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for k, v := range s.firing {
		if v && strings.HasPrefix(k, prefix) {
			out = append(out, strings.TrimPrefix(k, prefix))
		}
	}
	return out
}

// markPending records the first time a rule's condition was seen true for a
// host and reports how long it has held. The second return value is false when
// this is the first observation, so callers can distinguish "just started" from
// "has been true for 0s".
func (s *Store) markPending(key string, now time.Time) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.pending[key]
	if !ok {
		s.pending[key] = now
		return 0, false
	}
	return now.Sub(since), true
}

// clearPending forgets the sustain window for a rule:host pair, so the next
// time the condition appears it starts counting from zero.
func (s *Store) clearPending(key string) {
	s.mu.Lock()
	delete(s.pending, key)
	s.mu.Unlock()
}

// RemoveHostState resolves any unresolved events for hostID and removes its
// firing and pending tracking keys so an unbound host leaves no stale state.
func (s *Store) RemoveHostState(hostID string) {
	if hostID == "" {
		return
	}
	s.mu.Lock()
	now := time.Now()
	changed := false
	for _, e := range s.events {
		if e.HostID == hostID && !e.Resolved {
			e.Resolved = true
			e.ResolvedAt = now
			changed = true
		}
	}
	suffix := ":" + hostID
	mid := ":" + hostID + ":"
	for k := range s.firing {
		if strings.HasSuffix(k, suffix) || strings.Contains(k, mid) {
			delete(s.firing, k)
		}
	}
	for k := range s.pending {
		if strings.HasSuffix(k, suffix) || strings.Contains(k, mid) {
			delete(s.pending, k)
		}
	}
	s.mu.Unlock()
	if changed {
		_ = s.persist()
	}
}

// idSeq disambiguates IDs minted within the same clock tick (Windows timer
// resolution is coarse, so back-to-back Emits could otherwise collide).
var idSeq atomic.Uint64

func randomID() string {
	return fmt.Sprintf("%d%04d", time.Now().UnixNano(), idSeq.Add(1)%10000)
}
