package alert

import (
	"testing"
	"time"
)

// snapshotForPersistLocked must value-clone events and deep-copy the scenario
// map so a concurrent mutation of live state cannot bleed into a snapshot.
func TestSnapshotForPersistDeepCopies(t *testing.T) {
	s := newTestStore(t)
	ev := &Event{ID: "e1", RuleID: "r1", Message: "original", FiredAt: time.Now()}
	s.events = []*Event{ev}
	s.scenarios["host.offline"] = ScenarioPref{InApp: true, Webhook: false}

	snap := s.snapshotForPersistLocked()
	if len(snap.Events) != 1 || snap.Events[0] == ev {
		t.Fatalf("snapshot should hold a distinct event pointer")
	}

	// Mutating the live event must not affect the snapshot.
	ev.Message = "mutated"
	if snap.Events[0].Message != "original" {
		t.Fatalf("snapshot event aliased live event: %q", snap.Events[0].Message)
	}

	// Mutating the live scenario map must not affect the snapshot.
	s.scenarios["host.offline"] = ScenarioPref{InApp: false, Webhook: true}
	if got := snap.Scenarios["host.offline"]; !got.InApp || got.Webhook {
		t.Fatalf("snapshot scenario aliased live map: %+v", got)
	}
}

// ListEvents and QueryEvents must return value clones so callers cannot mutate
// the store's records through the returned pointers.
func TestListAndQueryEventsReturnClones(t *testing.T) {
	s := newTestStore(t)
	s.addEvent(&Event{ID: "e1", RuleID: "r1", Message: "original", FiredAt: time.Now()})

	list := s.ListEvents(0)
	if len(list) != 1 {
		t.Fatalf("ListEvents len = %d", len(list))
	}
	list[0].Message = "changed-via-list"
	if got := s.events[0].Message; got != "original" {
		t.Fatalf("ListEvents aliased live event: %q", got)
	}

	query := s.QueryEvents(0, EventFilter{})
	if len(query) != 1 {
		t.Fatalf("QueryEvents len = %d", len(query))
	}
	query[0].Message = "changed-via-query"
	if got := s.events[0].Message; got != "original" {
		t.Fatalf("QueryEvents aliased live event: %q", got)
	}
}

// A stale timer callback must not clear a timer that a newer markDirty armed.
func TestFlushFromTimerStaleGenerationKeepsLiveTimer(t *testing.T) {
	s := newTestStore(t)
	defer func() { _ = s.Close() }()

	s.flushMu.Lock()
	s.flushGen++
	liveGen := s.flushGen
	s.flushTimer = time.AfterFunc(time.Hour, func() {})
	s.flushMu.Unlock()

	// Simulate an older timer firing after the live one was armed.
	s.flushFromTimer(liveGen - 1)

	s.flushMu.Lock()
	if s.flushTimer == nil {
		s.flushMu.Unlock()
		t.Fatal("stale timer callback cleared the live timer")
	}
	s.flushTimer.Stop()
	s.flushTimer = nil
	s.flushMu.Unlock()
}

// notify(nil) must be a safe no-op even with no webhook configured.
func TestNotifyNilEventNoPanic(t *testing.T) {
	s := newTestStore(t)
	m := NewMonitor(s, nil, nil, nil, nil)
	m.notify(nil)
}
