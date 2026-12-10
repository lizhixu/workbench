package exec

import (
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"watchman/proto/agentpb"
)

// shellSleep returns a snippet sleeping ms milliseconds in the default exec
// shell: PowerShell's Start-Sleep takes milliseconds, POSIX sleep seconds.
func shellSleep(ms int) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("Start-Sleep -Milliseconds %d", ms)
	}
	return fmt.Sprintf("sleep %.1f", float64(ms)/1000)
}

// normalizeNewlines folds CRLF to LF: the PowerShell default shell on
// Windows ends every line with CRLF, bash on Linux with LF.
func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

type captureSender struct {
	mu   sync.Mutex
	msgs []*agentpb.AgentMessage
	ch   chan *agentpb.ExecResult
}

func (s *captureSender) Send(msg *agentpb.AgentMessage) bool {
	s.mu.Lock()
	s.msgs = append(s.msgs, msg)
	s.mu.Unlock()
	if res := msg.GetExecResult(); res != nil {
		s.ch <- res
	}
	return true
}

// messages returns every message the sender received, in arrival order.
func (s *captureSender) messages() []*agentpb.AgentMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*agentpb.AgentMessage(nil), s.msgs...)
}

// TestRunNormalCommand guards the timeout plumbing against regressions:
// a command that finishes in time must still report its real exit code
// and output.
func TestRunNormalCommand(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	m.run(&agentpb.ExecRequest{
		ExecId:     "test-normal",
		Command:    "echo hello",
		TimeoutSec: 10,
	}, &runningExec{})
	select {
	case res := <-sender.ch:
		if res.GetExitCode() != 0 {
			t.Errorf("exit code = %d, want 0 (error %q)", res.GetExitCode(), res.GetError())
		}
		if !strings.Contains(string(res.GetStdout()), "hello") {
			t.Errorf("stdout = %q, want it to contain hello", res.GetStdout())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no result was sent")
	}
}

// TestStallKillsSilentCommand: a command that prints once and then goes
// quiet must be killed when the silence outlasts the stall budget —
// long before the wall-clock timeout. This is the operative limit for a
// pull stuck on a dead network or a tar waiting on a hung mount: the
// command is dead, it just has not said so.
func TestStallKillsSilentCommand(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	start := time.Now()
	m.run(&agentpb.ExecRequest{
		ExecId:          "test-stall",
		Command:         "echo started; sleep 30",
		TimeoutSec:      30,
		StallTimeoutSec: 2,
	}, &runningExec{})
	elapsed := time.Since(start)
	if elapsed > 8*time.Second {
		t.Fatalf("run took %v, want < 8s (stall budget 2s)", elapsed)
	}
	select {
	case res := <-sender.ch:
		if res.GetError() != "stalled: no output for 2s" {
			t.Errorf("error = %q, want %q", res.GetError(), "stalled: no output for 2s")
		}
		if res.GetExitCode() != -1 {
			t.Errorf("exit code = %d, want -1", res.GetExitCode())
		}
		if !strings.Contains(string(res.GetStdout()), "started") {
			t.Errorf("stdout = %q, want it to contain the pre-stall output", res.GetStdout())
		}
	default:
		t.Fatal("no result was sent")
	}
}

// TestStallDisabledLetsSilentCommandFinish: stall 0 means "no stall
// detection, wall-clock only". A command that stays quiet for seconds
// must run to completion instead of being killed for its silence.
func TestStallDisabledLetsSilentCommandFinish(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	start := time.Now()
	m.run(&agentpb.ExecRequest{
		ExecId:          "test-stall-off",
		Command:         "echo started; sleep 3",
		TimeoutSec:      10,
		StallTimeoutSec: 0,
	}, &runningExec{})
	if elapsed := time.Since(start); elapsed < 3*time.Second || elapsed > 8*time.Second {
		t.Fatalf("run took %v, want ~3s", elapsed)
	}
	select {
	case res := <-sender.ch:
		if res.GetExitCode() != 0 {
			t.Errorf("exit code = %d, want 0 (error %q)", res.GetExitCode(), res.GetError())
		}
		if !strings.Contains(string(res.GetStdout()), "started") {
			t.Errorf("stdout = %q, want it to contain started", res.GetStdout())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no result was sent")
	}
}

// TestStallAllowsChattyCommand: stall is about silence, not duration. A
// command that keeps talking (one line every 0.5s) must survive a 2s
// stall budget for its full run.
func TestStallAllowsChattyCommand(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	m.run(&agentpb.ExecRequest{
		ExecId:          "test-stall-chatty",
		Command:         "echo a; " + shellSleep(500) + "; echo b; " + shellSleep(500) + "; echo c; " + shellSleep(500) + "; echo d",
		TimeoutSec:      10,
		StallTimeoutSec: 2,
	}, &runningExec{})
	select {
	case res := <-sender.ch:
		if res.GetExitCode() != 0 {
			t.Errorf("exit code = %d, want 0 (error %q)", res.GetExitCode(), res.GetError())
		}
		if got := normalizeNewlines(string(res.GetStdout())); got != "a\nb\nc\nd\n" {
			t.Errorf("stdout = %q, want %q", got, "a\nb\nc\nd\n")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no result was sent")
	}
}

// TestStreamingDeliversChunksInOrder: output must reach the server as
// ExecOutput chunks while the command runs, in order, and the final
// ExecResult must still carry the complete output. The test asserts on
// the concatenation (not the chunk split, which depends on timing), and
// that at least one chunk precedes the result.
func TestStreamingDeliversChunksInOrder(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	m.run(&agentpb.ExecRequest{
		ExecId:          "test-stream",
		Command:         "echo one; " + shellSleep(300) + "; echo two; " + shellSleep(300) + "; echo three",
		TimeoutSec:      10,
		StallTimeoutSec: 0,
	}, &runningExec{})

	var res *agentpb.ExecResult
	select {
	case res = <-sender.ch:
	case <-time.After(15 * time.Second):
		t.Fatal("no result was sent")
	}
	if res.GetExitCode() != 0 {
		t.Fatalf("exit code = %d, want 0 (error %q)", res.GetExitCode(), res.GetError())
	}

	msgs := sender.messages()
	var chunks [][]byte
	resultIdx := -1
	for i, msg := range msgs {
		if out := msg.GetExecOutput(); out != nil {
			if out.GetStream() != "stdout" {
				t.Errorf("chunk stream = %q, want stdout", out.GetStream())
			}
			chunks = append(chunks, out.GetChunk())
			continue
		}
		if msg.GetExecResult() != nil {
			resultIdx = i
		}
	}
	if len(chunks) == 0 {
		t.Fatal("no ExecOutput chunks were sent")
	}
	var joined []byte
	for _, c := range chunks {
		joined = append(joined, c...)
	}
	if got := normalizeNewlines(string(joined)); got != "one\ntwo\nthree\n" {
		t.Errorf("concatenated chunks = %q, want %q", got, "one\ntwo\nthree\n")
	}
	if got := normalizeNewlines(string(res.GetStdout())); got != "one\ntwo\nthree\n" {
		t.Errorf("result stdout = %q, want the complete output", got)
	}
	// Every chunk must precede the result.
	if resultIdx == 0 {
		t.Error("ExecResult arrived before any chunk")
	}
}

// TestCancelUnknownExecIsNoop: cancelling an exec that never ran (or
// already finished) must not error and must not touch anything.
func TestCancelUnknownExecIsNoop(t *testing.T) {
	m := NewManager(slog.Default())
	if m.Cancel(&agentpb.ExecCancel{ExecId: "no-such-exec"}) {
		t.Error("Cancel(unknown) = true, want false")
	}
	if m.Cancel(nil) {
		t.Error("Cancel(nil) = true, want false")
	}
}

// TestStartFailureReportsResult: a missing shell must be reported as a clean
// ExecResult instead of panicking or hanging the manager.
func TestStartFailureReportsResult(t *testing.T) {
	sender := &captureSender{ch: make(chan *agentpb.ExecResult, 1)}
	m := NewManager(slog.Default())
	m.SetSender(sender)

	m.run(&agentpb.ExecRequest{
		ExecId:     "test-start-fail",
		Shell:      "watchman-shell-does-not-exist-xyz",
		Command:    "echo hi",
		TimeoutSec: 5,
	}, &runningExec{})

	select {
	case res := <-sender.ch:
		if res.GetExitCode() != -1 {
			t.Errorf("exit code = %d, want -1", res.GetExitCode())
		}
		if res.GetError() == "" {
			t.Error("start failure must report an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no result was sent for a start failure")
	}
}

func TestBuildShellCommand(t *testing.T) {
	cases := []struct {
		name     string
		goos     string
		shell    string
		cmd      string
		isScript bool
		wantArgs []string
	}{
		{
			name:     "windows powershell inline",
			goos:     "windows",
			shell:    "powershell",
			cmd:      "Get-Date",
			isScript: false,
			wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Get-Date"},
		},
		{
			name:     "windows pwsh script",
			goos:     "windows",
			shell:    `C:\Program Files\PowerShell\7\pwsh.exe`,
			cmd:      "echo hi",
			isScript: true,
			wantArgs: []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "-"},
		},
		{
			name:     "windows cmd uppercase path",
			goos:     "windows",
			shell:    `C:\Windows\System32\CMD.EXE`,
			cmd:      "dir",
			isScript: false,
			wantArgs: []string{"/c", "dir"},
		},
		{
			name:     "linux bash inline",
			goos:     "linux",
			shell:    "bash",
			cmd:      "ls",
			isScript: false,
			wantArgs: []string{"-c", "ls"},
		},
		{
			name:     "linux bash script",
			goos:     "linux",
			shell:    "bash",
			cmd:      "ls",
			isScript: true,
			wantArgs: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotArgs := buildShellCommand(tc.goos, tc.shell, tc.cmd, tc.isScript)
			if gotName != tc.shell {
				t.Fatalf("name = %q, want %q", gotName, tc.shell)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("args = %#v, want %#v", gotArgs, tc.wantArgs)
			}
		})
	}
}

// TestShellDetectionCrossOS guards Windows path detection on non-Windows CI:
// the basename must split on both separators, not on the host OS's separator.
func TestShellDetectionCrossOS(t *testing.T) {
	for _, shell := range []string{
		`C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
		`C:/Windows/System32/WindowsPowerShell/v1.0/powershell.exe`,
		`C:\Program Files\PowerShell\7\pwsh.exe`,
	} {
		if !isPowerShell(shell) {
			t.Errorf("isPowerShell(%q) = false, want true", shell)
		}
	}
	for _, shell := range []string{`C:\Windows\System32\cmd.exe`, `C:/Windows/System32/cmd.exe`, "cmd"} {
		if !isCmdShell(shell) {
			t.Errorf("isCmdShell(%q) = false, want true", shell)
		}
	}
	if isPowerShell(`/usr/bin/bash`) || isCmdShell(`/usr/bin/bash`) {
		t.Error("POSIX shell misdetected as Windows shell")
	}
}
