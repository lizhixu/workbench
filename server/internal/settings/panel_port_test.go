package settings

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPanelHTTPPortValidation(t *testing.T) {
	def, ok := defByKey["security.panel_http_port"]
	if !ok {
		t.Fatal("security.panel_http_port is not registered")
	}
	cases := []struct {
		port int
		ok   bool
	}{
		{0, true}, // follow the -http flag
		{1, true},
		{18789, true},
		{65535, true},
		{80, false},  // reserved for the application reverse proxy
		{443, false}, // reserved for the application reverse proxy
		{-1, false},
		{65536, false},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.port)
		if err != nil {
			t.Fatalf("marshal %d: %v", c.port, err)
		}
		_, err = def.normalize(raw)
		if c.ok && err != nil {
			t.Errorf("port %d rejected: %v", c.port, err)
		}
		if !c.ok && err == nil {
			t.Errorf("port %d accepted, want rejection", c.port)
		}
	}
}

func newPanelPortTestStore(t *testing.T, livePort string) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	s.SetServingStateProvider(func() ServingState {
		return ServingState{PrimaryPort: livePort}
	})
	return s
}

func TestPanelPortHookBindsBeforeCommit(t *testing.T) {
	s := newPanelPortTestStore(t, "18789")
	var bound, committed, aborted int
	s.SetPanelPortHook(func(port int) (func(), func(), error) {
		bound++
		if port != 8443 {
			t.Errorf("hook port = %d, want 8443", port)
		}
		return func() { committed++ }, func() { aborted++ }, nil
	})
	if err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_http_port": json.RawMessage("8443"),
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	if bound != 1 || committed != 1 || aborted != 0 {
		t.Fatalf("hook calls: bind=%d commit=%d abort=%d, want 1/1/0", bound, committed, aborted)
	}
	if got := s.PanelHTTPPort(); got != 8443 {
		t.Fatalf("PanelHTTPPort = %d, want 8443", got)
	}
}

func TestPanelPortBindErrorAbortsWrite(t *testing.T) {
	s := newPanelPortTestStore(t, "18789")
	s.SetPanelPortHook(func(port int) (func(), func(), error) {
		return nil, nil, errors.New("端口已被占用")
	})
	err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_http_port": json.RawMessage("8443"),
	})
	if err == nil {
		t.Fatal("SetMany succeeded, want bind error")
	}
	if got := s.PanelHTTPPort(); got != 0 {
		t.Fatalf("PanelHTTPPort = %d after failed write, want 0 (unpersisted)", got)
	}
}

func TestPanelPortHookSkippedWhenPortUnchanged(t *testing.T) {
	s := newPanelPortTestStore(t, "18789")
	called := 0
	s.SetPanelPortHook(func(port int) (func(), func(), error) {
		called++
		return func() {}, func() {}, nil
	})
	if err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_http_port": json.RawMessage("18789"),
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	if called != 0 {
		t.Fatalf("hook called %d times for an unchanged port, want 0", called)
	}
	if got := s.PanelHTTPPort(); got != 18789 {
		t.Fatalf("PanelHTTPPort = %d, want 18789", got)
	}
}

// A failed settings write must release the freshly bound socket: the port was
// only ever meant to be activated by a committed write.
func TestPanelPortAbortOnWriteFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	// Occupy settings.json with a directory so writeDocument fails after the
	// hook has handed back its commit/abort pair.
	if err := os.Mkdir(filepath.Join(dir, "settings.json"), 0o700); err != nil {
		t.Fatalf("mkdir settings.json: %v", err)
	}
	s.SetServingStateProvider(func() ServingState {
		return ServingState{PrimaryPort: "18789"}
	})
	aborted := 0
	s.SetPanelPortHook(func(port int) (func(), func(), error) {
		return func() {}, func() { aborted++ }, nil
	})
	if err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_http_port": json.RawMessage("8443"),
	}); err == nil {
		t.Fatal("SetMany succeeded, want write failure")
	}
	if aborted != 1 {
		t.Fatalf("abort called %d times, want 1", aborted)
	}
}

// A "follow the -http flag" save (0) is delegated to the listener owner: only
// it knows what the flag port is, and it no-ops when the target is already live.
func TestPanelPortZeroDelegatesToHook(t *testing.T) {
	s := newPanelPortTestStore(t, "18789")
	called := 0
	s.SetPanelPortHook(func(port int) (func(), func(), error) {
		called++
		if port != 0 {
			t.Errorf("hook port = %d, want 0", port)
		}
		return func() {}, func() {}, nil
	})
	if err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_http_port": json.RawMessage("0"),
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
	if called != 1 {
		t.Fatalf("hook called %d times, want 1", called)
	}
}
