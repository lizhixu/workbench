package rpc

import (
	"log/slog"
	"sync"
	"testing"
	"time"
)

type upgradeFailCall struct {
	agentID, hostname, target, errMsg string
}

func waitCalls(mu *sync.Mutex, calls *[]upgradeFailCall, want int) []upgradeFailCall {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*calls)
		mu.Unlock()
		if n >= want {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // catch unexpected extra callbacks
	mu.Lock()
	defer mu.Unlock()
	return append([]upgradeFailCall(nil), (*calls)...)
}

// TestUpgradeErrorCallbackOnce: repeated stage=error frames notify once.
// The implementation compares against the previous stage, so leaving "error"
// (e.g. a retry reporting progress) and failing again notifies again.
func TestUpgradeErrorCallbackOnce(t *testing.T) {
	r := NewRegistry("", slog.Default())
	r.agents["a1"] = &Agent{ID: "a1", Hostname: "host-1"}

	var mu sync.Mutex
	var calls []upgradeFailCall
	r.SetOnUpgradeFailed(func(agentID, hostname, targetVersion, errMsg string) {
		mu.Lock()
		calls = append(calls, upgradeFailCall{agentID, hostname, targetVersion, errMsg})
		mu.Unlock()
	})

	r.SetAgentUpgrading("a1", "v2.0.0")
	r.SetAgentUpgradeProgress("a1", "downloading", "")
	for i := 0; i < 3; i++ {
		r.SetAgentUpgradeProgress("a1", "error", "checksum mismatch")
	}
	got := waitCalls(&mu, &calls, 1)
	if len(got) != 1 {
		t.Fatalf("callbacks after repeated error = %d, want 1", len(got))
	}
	want := upgradeFailCall{"a1", "host-1", "v2.0.0", "checksum mismatch"}
	if got[0] != want {
		t.Fatalf("callback args = %+v, want %+v", got[0], want)
	}

	// An empty-stage frame keeps the stage at error and must not re-notify.
	r.SetAgentUpgradeProgress("a1", "", "more detail")
	if got := waitCalls(&mu, &calls, 1); len(got) != 1 {
		t.Fatalf("empty-stage frame re-notified: %d calls", len(got))
	}

	// Recover then fail again: a new transition into error notifies once more.
	r.SetAgentUpgradeProgress("a1", "installing", "")
	r.SetAgentUpgradeProgress("a1", "error", "restart failed")
	r.SetAgentUpgradeProgress("a1", "error", "restart failed")
	got = waitCalls(&mu, &calls, 2)
	if len(got) != 2 {
		t.Fatalf("callbacks after recover+fail = %d, want 2", len(got))
	}
	if got[1].errMsg != "restart failed" {
		t.Fatalf("second callback errMsg = %q", got[1].errMsg)
	}
}

// TestUpgradeErrorWithoutPriorState: an error frame for an agent with no
// tracked upgrade still notifies exactly once.
func TestUpgradeErrorWithoutPriorState(t *testing.T) {
	r := NewRegistry("", slog.Default())
	var mu sync.Mutex
	var calls []upgradeFailCall
	r.SetOnUpgradeFailed(func(agentID, hostname, targetVersion, errMsg string) {
		mu.Lock()
		calls = append(calls, upgradeFailCall{agentID, hostname, targetVersion, errMsg})
		mu.Unlock()
	})
	r.SetAgentUpgradeProgress("ghost", "error", "boom")
	r.SetAgentUpgradeProgress("ghost", "error", "boom")
	if got := waitCalls(&mu, &calls, 1); len(got) != 1 {
		t.Fatalf("callbacks = %d, want 1", len(got))
	}
}
