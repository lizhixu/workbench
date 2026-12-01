//go:build !windows

package exec

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"watchman/proto/agentpb"
)

// TestTimeoutKillsProcessGroup is the regression test for the deploy
// orphan: a shell that backgrounds a child and waits for it must have
// the whole tree killed on timeout. With the old code (CommandContext
// kills only the shell) the backgrounded child survived as an orphan
// AND held the output pipes open, so run() did not return until the
// child exited on its own — the server had long given up by then.
//
// Unix-only: relies on sh background jobs and kill(pid, 0); the file
// carries a !windows build tag because syscall.Kill does not exist on
// Windows at all (a runtime skip would still fail to compile there).
func TestTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	req := &agentpb.ExecRequest{
		ExecId:     "test-timeout-group",
		Shell:      "sh",
		Command:    "sleep 30 & echo $! > " + pidFile + "; wait",
		TimeoutSec: 2,
	}
	start := time.Now()
	m.run(req, &runningExec{})
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("run took %v, want < 8s (timeout 2s + WaitDelay 5s)", elapsed)
	}

	select {
	case res := <-sender.ch:
		if res.GetError() != "timeout after 2s" {
			t.Errorf("error = %q, want %q", res.GetError(), "timeout after 2s")
		}
		if res.GetExitCode() != -1 {
			t.Errorf("exit code = %d, want -1", res.GetExitCode())
		}
	default:
		t.Fatal("no result was sent")
	}

	// The backgrounded sleep was in the shell's process group, so the
	// timeout kill must have reached it.
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if processGone(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("grandchild pid %d is still alive after timeout", pid)
			// Best-effort cleanup so a failed test does not leak a sleep.
			syscall.Kill(pid, syscall.SIGKILL)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// processGone reports whether pid no longer exists, or exists only as a
// zombie awaiting reaping (kill(pid, 0) still succeeds on zombies).
func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	fields := strings.Fields(string(stat))
	return len(fields) >= 3 && fields[2] == "Z"
}

// TestCancelKillsRunningCommand: ExecCancel must stop a running exec and
// report it as "cancelled", killing the whole process group (the
// backgrounded sleep dies with the shell).
func TestCancelKillsRunningCommand(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	const execID = "test-cancel"
	m.Handle(&agentpb.ExecRequest{
		ExecId:          execID,
		Shell:           "sh",
		Command:         "sleep 30 & echo $! > " + pidFile + "; wait",
		TimeoutSec:      60,
		StallTimeoutSec: 0,
	})
	// The command is long past its start by now; cancel it mid-run.
	time.Sleep(300 * time.Millisecond)
	if !m.Cancel(&agentpb.ExecCancel{ExecId: execID}) {
		t.Fatal("Cancel returned false, want true (exec is running)")
	}

	var res *agentpb.ExecResult
	select {
	case res = <-sender.ch:
	case <-time.After(10 * time.Second):
		t.Fatal("no result was sent after cancel")
	}
	if res.GetError() != "cancelled" {
		t.Errorf("error = %q, want %q", res.GetError(), "cancelled")
	}
	if res.GetExitCode() != -1 {
		t.Errorf("exit code = %d, want -1", res.GetExitCode())
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if processGone(pid) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("grandchild pid %d is still alive after cancel", pid)
			syscall.Kill(pid, syscall.SIGKILL)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
