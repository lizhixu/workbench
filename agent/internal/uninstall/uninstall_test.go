package uninstall

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"watchman/proto/agentpb"
)

func TestSafeDataDir(t *testing.T) {
	cases := []struct {
		dir  string
		want bool
	}{
		{"/var/lib/watchman", true},
		{"/opt/watchman/data", true},
		{`C:\ProgramData\watchman`, true},
		{"", false},
		{"/", false},
		{"/usr", false},
		{"/var", false},
		{"/opt", false},
		{"/tmp", false},
		{"/home/user/data", false}, // no "watchman" in path
		{"/var/lib/Watchman", true},
	}
	for _, c := range cases {
		if got := safeDataDir(c.dir); got != c.want {
			t.Errorf("safeDataDir(%q) = %v, want %v", c.dir, got, c.want)
		}
	}
}

// TestHandleRemovesDataDir uses a fake exit func and a temp watchman dir
// to verify the data-dir removal path without touching the real system.
func TestHandleRemovesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}

	exited := make(chan int, 1)
	e := New(slog.Default(), dir)
	e.exitFunc = func(code int) { exited <- code }

	e.Handle(&agentpb.UninstallRequest{RemoveData: true})

	// Handle is async (2s grace delay); wait for the fake exit.
	select {
	case code := <-exited:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for uninstall to complete")
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("data dir still exists: %s", dir)
	}
}

// TestHandleKeepsDataDir verifies remove_data=false leaves the dir alone.
func TestHandleKeepsDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	exited := make(chan int, 1)
	e := New(slog.Default(), dir)
	e.exitFunc = func(code int) { exited <- code }

	e.Handle(&agentpb.UninstallRequest{RemoveData: false})

	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for uninstall to complete")
	}

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("data dir should be kept, stat err: %v", err)
	}
}

func TestBuildWindowsCleanupBatch(t *testing.T) {
	b := buildWindowsCleanupBatch(`C:\Program Files\Watchman\watchman-agent.exe`, `C:\ProgramData\Watchman`, true)
	for _, want := range []string{
		`del /f /q "C:\Program Files\Watchman\watchman-agent.exe"`,
		`del /f /q "C:\Program Files\Watchman\watchman-agent.exe.old"`,
		`del /f /q "C:\Program Files\Watchman\watchman-agent-watchdog.ps1"`,
		`rmdir /q "C:\Program Files\Watchman"`,
		`rmdir /s /q "C:\ProgramData\Watchman"`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("batch missing %q:\n%s", want, b)
		}
	}
	if strings.Contains(b, `rmdir /s /q "C:\Program Files\Watchman"`) {
		t.Errorf("official install dir must not use recursive rmdir /s:\n%s", b)
	}

	// Arbitrary parent directory that happens to contain "watchman" in an
	// ancestor path must only delete known files and never rmdir the directory.
	custom := buildWindowsCleanupBatch(`C:\Users\watchman-dev\tools\watchman-agent.exe`, `C:\ProgramData\Watchman`, false)
	for _, want := range []string{
		`del /f /q "C:\Users\watchman-dev\tools\watchman-agent.exe"`,
		`del /f /q "C:\Users\watchman-dev\tools\watchman-agent.exe.old"`,
		`del /f /q "C:\Users\watchman-dev\tools\watchman-agent-watchdog.ps1"`,
	} {
		if !strings.Contains(custom, want) {
			t.Errorf("custom dir batch missing %q:\n%s", want, custom)
		}
	}
	if strings.Contains(custom, `rmdir /q "C:\Users\watchman-dev\tools"`) || strings.Contains(custom, `rmdir /s /q "C:\Users\watchman-dev\tools"`) {
		t.Errorf("non-official install dir must not be rmdir'd: %s", custom)
	}
	if strings.Contains(custom, `rmdir /s /q "C:\ProgramData\Watchman"`) {
		t.Errorf("removeData=false must not remove state dir: %s", custom)
	}

	// Unsafe install/state dir (no "watchman" in path) must never be rmdir'd.
	unsafe := buildWindowsCleanupBatch(`C:\Temp\agent.exe`, `C:\ProgramData\Watchman`, false)
	if strings.Contains(unsafe, `rmdir /s /q "C:\Temp"`) || strings.Contains(unsafe, `rmdir /q "C:\Temp"`) {
		t.Errorf("unsafe install dir must not be rmdir'd: %s", unsafe)
	}
}

func TestHandleRefusesSharedServerDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watchman", "data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"agents.json", "settings.json", "agent-state.json", "traffic-state.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	exited := make(chan int, 1)
	e := New(slog.Default(), dir)
	e.SetStateFile(filepath.Join(dir, "agent-state.json"))
	e.exitFunc = func(code int) { exited <- code }

	e.Handle(&agentpb.UninstallRequest{RemoveData: true})

	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for uninstall to complete")
	}

	for _, keep := range []string{"agents.json", "settings.json"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Errorf("server file %s should be kept, stat err: %v", keep, err)
		}
	}
	for _, gone := range []string{"agent-state.json", "traffic-state.json"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("agent state file %s should be removed, stat err: %v", gone, err)
		}
	}
}

func TestHandleIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	done := make(chan struct{})
	e := New(slog.Default(), dir)
	e.exitFunc = func(int) {
		if calls.Add(1) == 1 {
			close(done)
		}
	}

	e.Handle(&agentpb.UninstallRequest{RemoveData: false})
	e.Handle(&agentpb.UninstallRequest{RemoveData: true})

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for uninstall")
	}
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("exitFunc called %d times, want 1", got)
	}
}
