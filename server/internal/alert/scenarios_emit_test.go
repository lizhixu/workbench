package alert

import (
	"log/slog"
	"testing"
	"time"
)

func overrideCount(s *Store) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.scenarios)
}

func TestUpdateScenariosDefaultsNotStored(t *testing.T) {
	s := newTestStore(t)
	// host.offline defaults: in-app on, webhook on.
	if err := s.UpdateScenarios(false, map[string]ScenarioPref{"host.offline": {InApp: true, Webhook: true}}); err != nil {
		t.Fatalf("UpdateScenarios: %v", err)
	}
	if n := overrideCount(s); n != 0 {
		t.Fatalf("default-equal pref stored: %d overrides", n)
	}

	if err := s.UpdateScenarios(false, map[string]ScenarioPref{"host.offline": {InApp: true, Webhook: false}}); err != nil {
		t.Fatalf("UpdateScenarios: %v", err)
	}
	if n := overrideCount(s); n != 1 {
		t.Fatalf("overrides = %d, want 1", n)
	}
	if in, wh := s.ScenarioEnabled("host.offline", SeverityCritical); !in || wh {
		t.Fatalf("ScenarioEnabled = (%v,%v), want (true,false)", in, wh)
	}

	// Writing the default again deletes the override.
	if err := s.UpdateScenarios(false, map[string]ScenarioPref{"host.offline": {InApp: true, Webhook: true}}); err != nil {
		t.Fatalf("UpdateScenarios: %v", err)
	}
	if n := overrideCount(s); n != 0 {
		t.Fatalf("override not removed: %d", n)
	}
}

func TestUpdateScenariosReset(t *testing.T) {
	s := newTestStore(t)
	if err := s.UpdateScenarios(false, map[string]ScenarioPref{
		"host.offline":      {InApp: false, Webhook: false},
		"cert.renew_failed": {InApp: true, Webhook: false},
	}); err != nil {
		t.Fatalf("UpdateScenarios: %v", err)
	}
	if n := overrideCount(s); n != 2 {
		t.Fatalf("overrides = %d, want 2", n)
	}
	// reset=true drops old overrides and applies only the new set.
	if err := s.UpdateScenarios(true, map[string]ScenarioPref{"backup.snapshot_failed": {InApp: true, Webhook: false}}); err != nil {
		t.Fatalf("UpdateScenarios reset: %v", err)
	}
	if n := overrideCount(s); n != 1 {
		t.Fatalf("overrides after reset = %d, want 1", n)
	}
	if in, wh := s.ScenarioEnabled("host.offline", SeverityCritical); !in || !wh {
		t.Fatalf("host.offline after reset = (%v,%v), want defaults (true,true)", in, wh)
	}
	if err := s.UpdateScenarios(true, nil); err != nil {
		t.Fatalf("UpdateScenarios reset nil: %v", err)
	}
	if n := overrideCount(s); n != 0 {
		t.Fatalf("overrides after full reset = %d, want 0", n)
	}
}

func TestUpdateScenariosUnknownKey(t *testing.T) {
	s := newTestStore(t)
	if err := s.UpdateScenarios(false, map[string]ScenarioPref{"no.such": {}}); err == nil {
		t.Fatal("expected error for unknown scenario")
	}
}

func TestRestoreResultCriticalForcedWebhook(t *testing.T) {
	s := newTestStore(t)
	if err := s.UpdateScenarios(false, map[string]ScenarioPref{"backup.restore_result": {InApp: false, Webhook: false}}); err != nil {
		t.Fatalf("UpdateScenarios: %v", err)
	}
	cases := []struct {
		sev    Severity
		wantWH bool
	}{
		{SeverityCritical, true},
		{SeverityWarning, false},
		{SeverityInfo, false},
	}
	for _, tc := range cases {
		in, wh := s.ScenarioEnabled("backup.restore_result", tc.sev)
		if in {
			t.Errorf("%s: inApp override ignored", tc.sev)
		}
		if wh != tc.wantWH {
			t.Errorf("%s: webhook = %v, want %v", tc.sev, wh, tc.wantWH)
		}
	}
}

// TestEmitCooldownReleasesFiringKey: a stateful emit blocked by cooldown must
// not keep the firing key claimed, or later events would be suppressed.
func TestEmitCooldownReleasesFiringKey(t *testing.T) {
	mon := NewMonitor(newTestStore(t), &mockProvider{}, nil, nil, slog.Default())
	req := EmitRequest{
		RuleID:   "cooldown-test",
		RuleName: "cooldown test",
		Severity: SeverityWarning,
		Message:  "m",
		DedupKey: "cd:k1",
		Cooldown: time.Hour,
		Stateful: true,
	}
	if ev := mon.Emit(req); ev == nil {
		t.Fatal("first emit suppressed")
	}
	if !mon.store.isFiring(req.DedupKey) {
		t.Fatal("first emit did not claim firing key")
	}
	// Condition clears without resolving the cooldown window.
	mon.store.setFiring(req.DedupKey, false)

	if ev := mon.Emit(req); ev != nil {
		t.Fatal("emit inside cooldown not suppressed")
	}
	if mon.store.isFiring(req.DedupKey) {
		t.Fatal("cooldown-blocked emit leaked firing key")
	}

	// Once the cooldown expires the next event must go through.
	mon.mu.Lock()
	mon.cooldownUntil[req.DedupKey] = time.Now().Add(-time.Second)
	mon.mu.Unlock()
	if ev := mon.Emit(req); ev == nil {
		t.Fatal("emit after cooldown wrongly suppressed")
	}
}
