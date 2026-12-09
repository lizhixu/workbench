package alert

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newFlushTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// A cold category older than the newest 200 events must still be returned.
func TestQueryEventsFiltersBeforeLimit(t *testing.T) {
	s := newFlushTestStore(t, t.TempDir())
	s.addEvent(&Event{ID: "cold", Category: CategoryCert, RuleID: "builtin-cert-expiry", CertID: "c1", Severity: SeverityWarning, FiredAt: time.Now()})
	for i := 0; i < 300; i++ {
		s.addEvent(&Event{ID: fmt.Sprintf("h%d", i), Category: CategoryHost, RuleID: "r", HostID: "h", Severity: SeverityInfo, FiredAt: time.Now()})
	}

	got := s.QueryEvents(200, EventFilter{Category: string(CategoryCert)})
	if len(got) != 1 || got[0].ID != "cold" {
		t.Fatalf("cold category lost beyond 200: got %d events", len(got))
	}

	all := s.QueryEvents(200, EventFilter{})
	if len(all) != 200 || all[0].ID != "h100" || all[199].ID != "h299" {
		t.Fatalf("unfiltered window wrong: len=%d first=%s last=%s", len(all), all[0].ID, all[len(all)-1].ID)
	}

	if r := s.QueryEvents(200, EventFilter{Status: "resolved"}); len(r) != 0 {
		t.Fatalf("resolved filter = %d, want 0", len(r))
	}
}

func TestListEventsStatusValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handlers{store: newFlushTestStore(t, t.TempDir())}
	for status, want := range map[string]int{"": 200, "unread": 200, "resolved": 200, "bogus": 400, "all": 400} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/alerts/events?status="+status, nil)
		h.listEvents(c)
		if w.Code != want {
			t.Errorf("status=%q: code %d, want %d", status, w.Code, want)
		}
	}
}

// Back-to-back Emits coalesce into a single disk write, and Stop flushes the
// final batch so a reload sees every event.
func TestEmitCoalescesPersistAndStopFlushes(t *testing.T) {
	dir := t.TempDir()
	s := newFlushTestStore(t, dir)
	s.flushDelay = 100 * time.Millisecond
	m := NewMonitor(s, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	base := s.persistWrites.Load()
	emit := func(i int) {
		m.Emit(EmitRequest{EventType: "test.coalesce", RuleID: "coalesce", Message: fmt.Sprintf("m%d", i)})
	}
	for i := 0; i < 5; i++ {
		emit(i)
	}
	if n := s.persistWrites.Load() - base; n != 0 {
		t.Fatalf("Emit persisted synchronously: %d writes", n)
	}

	deadline := time.Now().Add(2 * time.Second)
	for s.persistWrites.Load()-base < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond) // make sure no extra write follows
	if n := s.persistWrites.Load() - base; n != 1 {
		t.Fatalf("5 Emits -> %d writes, want 1", n)
	}

	// Second batch: Stop must flush it before the timer would.
	s.flushDelay = time.Hour
	for i := 5; i < 8; i++ {
		emit(i)
	}
	m.Stop()
	if n := s.persistWrites.Load() - base; n != 2 {
		t.Fatalf("after Stop writes = %d, want 2", n)
	}

	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	defer reloaded.Close()
	count := 0
	for _, e := range reloaded.ListEvents(0) {
		if e.RuleID == "coalesce" {
			count++
		}
	}
	if count != 8 {
		t.Fatalf("reloaded %d events, want 8", count)
	}
}
