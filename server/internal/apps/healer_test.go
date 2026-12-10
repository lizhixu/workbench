package apps

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

// A `docker restart` that exits non-zero must be treated as a failed heal:
// the event callback gets a non-nil error carrying the exit code and output,
// instead of the old silent success.
func TestAutoHealerRestartNonZeroExitIsFailure(t *testing.T) {
	store := newTestStore(t)
	app := &Application{
		ID:             "app_heal",
		Name:           "Heal Me",
		HostID:         "h1",
		ContainerName:  "heal-me",
		HealthcheckURL: "http://127.0.0.1/health",
	}
	if err := store.PutApp(app); err != nil {
		t.Fatal(err)
	}

	prev := execOnAgent
	var mu sync.Mutex
	calls := 0
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("500")}, nil
		}
		return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("Error: No such container: heal-me")}, nil
	}
	t.Cleanup(func() { execOnAgent = prev })

	h := NewAutoHealer(nil, store, nil)
	events := make(chan HealNotifyEvent, 1)
	h.SetOnHealEvent(func(ev HealNotifyEvent) { events <- ev })
	h.failures[app.ID] = 2

	h.checkOne(nil, app)

	select {
	case ev := <-events:
		if ev.AppID != app.ID || ev.ContainerName != app.ContainerName {
			t.Fatalf("event = %+v, want app %s", ev, app.ID)
		}
		if ev.RestartErr == nil {
			t.Fatal("non-zero docker restart exit must produce a non-nil RestartErr")
		}
		msg := ev.RestartErr.Error()
		for _, want := range []string{"code 1", "No such container"} {
			if !strings.Contains(msg, want) {
				t.Errorf("RestartErr = %q, want it to mention %q", msg, want)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("heal event was not emitted")
	}

	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("exec calls = %d, want health check + restart", calls)
	}
}
