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

type sideEffects struct {
	serviceCalls atomic.Int32
	binaryCalls  atomic.Int32
}

// stubSideEffects replaces every real side effect (service removal, binary
// deletion, executable lookup, grace delay) with stubs and restores them on
// cleanup, so Handle tests are safe on Linux and Windows dev machines.
func stubSideEffects(t *testing.T) *sideEffects {
	t.Helper()
	s := &sideEffects{}
	fakeExe := filepath.Join(t.TempDir(), "watchman-agent-fake")
	oldSvc, oldBin, oldExe, oldExit, oldGrace, oldAllowed, oldRuntime :=
		removeServiceFn, removeBinaryFn, executableFn, exitProcess, graceDelay, dataDirAllowed, runtimeDataDirAllowed
	removeServiceFn = func(*Executor, string, bool) bool { s.serviceCalls.Add(1); return false }
	removeBinaryFn = func(string) error { s.binaryCalls.Add(1); return nil }
	executableFn = func() (string, error) { return fakeExe, nil }
	exitProcess = func(int) { t.Error("real exit must not be used in tests") }
	graceDelay = 0
	runtimeDataDirAllowed = func(string) bool { return true }
	t.Cleanup(func() {
		removeServiceFn, removeBinaryFn, executableFn, exitProcess, graceDelay, dataDirAllowed, runtimeDataDirAllowed =
			oldSvc, oldBin, oldExe, oldExit, oldGrace, oldAllowed, oldRuntime
	})
	return s
}

func newTestExecutor(dir string) (*Executor, chan int) {
	exited := make(chan int, 1)
	e := New(slog.Default(), dir)
	e.exitFunc = func(code int) { exited <- code }
	return e, exited
}

func waitExit(t *testing.T, exited chan int) int {
	t.Helper()
	select {
	case code := <-exited:
		return code
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for uninstall to complete")
		return -1
	}
}

func TestSafeDataDir(t *testing.T) {
	cases := []struct {
		dir  string
		want bool
	}{
		{"/var/lib/watchman", true},
		{"/var/lib/watchman/", true},
		{"/var/lib/watchman/agent", true},
		{"/opt/watchman/data/agent", true},
		{"/opt/watchman/data/agent/sub", true},
		{`C:\ProgramData\Watchman`, true},
		{`c:\programdata\watchman`, true},
		{`C:\ProgramData\Watchman\`, true},
		{`C:/ProgramData/Watchman/state`, true},

		{"", false},
		{"/", false},
		{"/var", false},
		{"/var/lib", false},
		{"/var/lib/Watchman", false},
		{"/var/lib/watchman-agent", false},
		{"/var/lib/watchmanx", false},
		{"/opt/watchman", false},
		{"/opt/watchman/data", false},
		{"/opt/watchman/data/agent2", false},
		{"/home/watchman", false},
		{"/tmp/watchman", false},
		{"var/lib/watchman", false},
		{"/var/lib/watchman/../../etc", false},
		{"/var/lib/watchman/../watchman", false},
		{"/var/lib/watchman/..", false},
		{`C:\Users\watchman`, false},
		{`C:\ProgramData`, false},
		{`C:\ProgramData\WatchmanX`, false},
		{`C:\ProgramData\watchman-agent`, false},
		{`D:\ProgramData\Watchman`, false},
		{`C:\ProgramData\Watchman\..\..\Windows`, false},
		{`C:\ProgramData\Watchman\..`, false},
		{`C:ProgramData\Watchman`, false},
		{`\\server\share\Watchman`, false},
		{`\ProgramData\Watchman`, false},
	}
	for _, c := range cases {
		if got := safeDataDir(c.dir); got != c.want {
			t.Errorf("safeDataDir(%q) = %v, want %v", c.dir, got, c.want)
		}
	}
}

// TestHandleRemovesDataDir verifies the whitelisted data-dir removal path.
func TestHandleRemovesDataDir(t *testing.T) {
	s := stubSideEffects(t)
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	dataDirAllowed = func(d string) bool { return d == dir }

	e, exited := newTestExecutor(dir)
	e.Handle(&agentpb.UninstallRequest{RemoveData: true})
	if code := waitExit(t, exited); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("data dir still exists: %s", dir)
	}
	if s.serviceCalls.Load() != 1 {
		t.Fatalf("removeService stub calls = %d, want 1", s.serviceCalls.Load())
	}
}

// TestHandleNonWhitelistedDirRemovesOnlyStateFiles verifies a dir outside the
// whitelist is kept and only the -state file and traffic-state.json go.
func TestHandleNonWhitelistedDirRemovesOnlyStateFiles(t *testing.T) {
	stubSideEffects(t)
	dir := filepath.Join(t.TempDir(), "watchman")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"state.json", "traffic-state.json", "user-notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	e, exited := newTestExecutor(dir)
	e.SetStateFile(filepath.Join(dir, "state.json"))
	e.Handle(&agentpb.UninstallRequest{RemoveData: true})
	waitExit(t, exited)

	if _, err := os.Stat(filepath.Join(dir, "user-notes.txt")); err != nil {
		t.Fatalf("unrelated file must be kept, stat err: %v", err)
	}
	for _, gone := range []string{"state.json", "traffic-state.json"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should be removed, stat err: %v", gone, err)
		}
	}
}

// TestHandleKeepsDataDir verifies remove_data=false leaves the dir alone.
func TestHandleKeepsDataDir(t *testing.T) {
	stubSideEffects(t)
	dataDirAllowed = func(string) bool { return true }
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	e, exited := newTestExecutor(dir)
	e.Handle(&agentpb.UninstallRequest{RemoveData: false})
	waitExit(t, exited)

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("data dir should be kept, stat err: %v", err)
	}
}

// TestHandleSkipsDataDirWhenScheduled verifies the data dir is not removed
// in-process when the post-exit batch already owns its removal (Windows).
func TestHandleSkipsDataDirWhenScheduled(t *testing.T) {
	stubSideEffects(t)
	dataDirAllowed = func(string) bool { return true }
	removeServiceFn = func(*Executor, string, bool) bool { return true }
	dir := filepath.Join(t.TempDir(), "watchman-data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	e, exited := newTestExecutor(dir)
	e.Handle(&agentpb.UninstallRequest{RemoveData: true})
	waitExit(t, exited)

	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("scheduled data dir must not be removed in-process, stat err: %v", err)
	}
}

func TestBuildWindowsCleanupBatch(t *testing.T) {
	b, err := buildWindowsCleanupBatch(`C:\Program Files\Watchman\watchman-agent.exe`, `C:\ProgramData\Watchman`, true)
	if err != nil {
		t.Fatal(err)
	}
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

	custom, err := buildWindowsCleanupBatch(`C:\Users\watchman-dev\tools\watchman-agent.exe`, `C:\ProgramData\Watchman`, false)
	if err != nil {
		t.Fatal(err)
	}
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

	unsafe, err := buildWindowsCleanupBatch(`C:\Temp\agent.exe`, `C:\Users\watchman`, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(unsafe, `rmdir /s /q`) || strings.Contains(unsafe, `rmdir /q "C:\Temp"`) {
		t.Errorf("unsafe dirs must not be rmdir'd: %s", unsafe)
	}
}

func TestBuildWindowsCleanupBatchRejectsMetachars(t *testing.T) {
	cases := []struct {
		name       string
		self       string
		stateDir   string
		removeData bool
		wantErr    bool
	}{
		{"percent in exe", `C:\a%PATH%\watchman-agent.exe`, "", false, true},
		{"caret in exe", `C:\a^b\watchman-agent.exe`, "", false, true},
		{"ampersand in exe", `C:\a&b\watchman-agent.exe`, "", false, true},
		{"bang in exe", `C:\a!b\watchman-agent.exe`, "", false, true},
		{"quote in exe", `C:\a"b\watchman-agent.exe`, "", false, true},
		{"pipe in exe", `C:\a|b\watchman-agent.exe`, "", false, true},
		{"redirect in exe", `C:\a>b\watchman-agent.exe`, "", false, true},
		{"literal nul in exe", "C:\\a\x00b\\watchman-agent.exe", "", false, true},
		{"percent in removed data dir", "", `C:\ProgramData\Watchman\a%b`, true, true},
		{"bang in data dir not removed", `C:\Program Files\Watchman\watchman-agent.exe`, `C:\ProgramData\Watchman\a!b`, false, false},
		{"clean paths", `C:\Program Files\Watchman\watchman-agent.exe`, `C:\ProgramData\Watchman`, true, false},
	}
	for _, c := range cases {
		b, err := buildWindowsCleanupBatch(c.self, c.stateDir, c.removeData)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
		if err != nil && b != "" {
			t.Errorf("%s: batch must be empty on error, got %q", c.name, b)
		}
	}
}

func TestBuildWindowsCleanupBatchStripsTrailingBackslash(t *testing.T) {
	b, err := buildWindowsCleanupBatch(`C:\Program Files\Watchman\watchman-agent.exe`, `C:\ProgramData\Watchman\`, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b, `rmdir /s /q "C:\ProgramData\Watchman"`) {
		t.Fatalf("trailing backslash must be stripped before embedding:\n%s", b)
	}
	if strings.Contains(b, `Watchman\"`) {
		t.Fatalf("batch must not embed a quote-escaping trailing backslash:\n%s", b)
	}
}

func TestIsRealDirectoryRejectsSymlink(t *testing.T) {
	target := t.TempDir()
	if !isRealDirectory(target) {
		t.Fatalf("isRealDirectory rejected a real directory: %s", target)
	}
	link := filepath.Join(t.TempDir(), "watchman-data-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if isRealDirectory(link) {
		t.Fatalf("isRealDirectory accepted a symlink: %s", link)
	}
}

func TestSafeRuntimeDataDirRejectsNonWhitelisted(t *testing.T) {
	dir := t.TempDir()
	if safeRuntimeDataDir(dir) {
		t.Fatalf("safeRuntimeDataDir accepted a non-whitelisted dir: %s", dir)
	}
}

func TestHandleRefusesSharedServerDataDir(t *testing.T) {
	stubSideEffects(t)
	dataDirAllowed = func(string) bool { return true }
	dir := filepath.Join(t.TempDir(), "watchman", "data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"agents.json", "settings.json", "agent-state.json", "traffic-state.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	e, exited := newTestExecutor(dir)
	e.SetStateFile(filepath.Join(dir, "agent-state.json"))
	e.Handle(&agentpb.UninstallRequest{RemoveData: true})
	waitExit(t, exited)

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
	s := stubSideEffects(t)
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
	if got := s.serviceCalls.Load(); got != 1 {
		t.Fatalf("removeService called %d times, want 1", got)
	}
}
