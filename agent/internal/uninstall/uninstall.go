// Package uninstall implements agent self-uninstall.
//
// When the control plane unbinds a host with "uninstall agent" requested,
// the server sends an UninstallRequest over the existing agent stream.
// The agent then stops and removes its service registration, deletes its
// own binary and (optionally) its data dir, and exits.
//
// Safety: only well-known install paths from the official installer are
// ever removed. The data dir is removed recursively only when it is one of
// the official data roots (or a subdirectory of one); any other location
// only has the agent's own state files deleted. A dev agent run from an
// arbitrary path still exits, but no unrelated files are touched.
package uninstall

import (
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"watchman/proto/agentpb"
)

// Side effects are package-level variables so tests can replace them with
// stubs and never touch the real service registration, binary or process.
var (
	// removeServiceFn removes the service registration. It reports whether
	// the data dir removal has been delegated to a post-exit cleanup (Windows).
	removeServiceFn = func(e *Executor, self string, removeData bool) bool {
		return e.removeService(self, removeData)
	}
	// executableFn resolves the agent's own executable path.
	executableFn = os.Executable
	// removeBinaryFn deletes the agent binary (and its .old backup).
	removeBinaryFn = os.Remove
	// exitProcess terminates the process once uninstall completes.
	exitProcess = os.Exit
	// graceDelay lets the stream close / disconnect propagate first.
	graceDelay = 2 * time.Second
	// dataDirAllowed decides whether the data dir may be removed recursively.
	dataDirAllowed = safeDataDir
	// runtimeDataDirAllowed additionally verifies, at runtime on the host OS,
	// that the data dir is a real directory (not a symlink/junction) whose
	// resolved path stays under this OS's official data roots.
	runtimeDataDirAllowed = safeRuntimeDataDir
)

// Executor performs the self-uninstall.
type Executor struct {
	log       *slog.Logger
	stateDir  string // agent data dir (dir of the -state file)
	stateFile string // exact -state file path, used when stateDir is shared or not whitelisted
	onStart   func() // called immediately once uninstall is accepted

	once     sync.Once
	exitFunc func(int)
}

// New creates an Executor. stateDir is the agent's data directory; it is
// removed only when req.RemoveData is set and the path is whitelisted.
func New(log *slog.Logger, stateDir string) *Executor {
	if log == nil {
		log = slog.Default()
	}
	return &Executor{log: log, stateDir: stateDir, exitFunc: exitProcess}
}

// SetStateFile records the agent's exact -state file path so a shared or
// non-whitelisted directory only has the agent's own state files removed
// instead of being wiped.
func (e *Executor) SetStateFile(path string) {
	e.stateFile = path
}

// SetOnStart registers a callback invoked once when uninstall begins (before
// the grace delay), e.g. to prevent the dialer from reconnecting if the
// stream closes during cleanup.
func (e *Executor) SetOnStart(fn func()) {
	e.onStart = fn
}

// Handle runs the uninstall asynchronously: it waits briefly so the
// server observes the disconnect, then removes the installation and
// exits the process. It never returns an error to the caller — failures
// are logged and the process still exits. Repeated calls are no-ops.
func (e *Executor) Handle(req *agentpb.UninstallRequest) {
	e.once.Do(func() {
		removeData := req != nil && req.GetRemoveData()
		e.log.Info("uninstall requested by server", "remove_data", removeData)
		if e.onStart != nil {
			e.onStart()
		}
		delay := graceDelay
		go func() {
			time.Sleep(delay)
			e.run(removeData)
			e.exitFunc(0)
		}()
	})
}

func (e *Executor) run(removeData bool) {
	self, err := executableFn()
	if err != nil {
		e.log.Warn("uninstall: cannot determine own executable", "err", err)
		self = ""
	} else if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}

	dataScheduled := removeServiceFn(e, self, removeData)

	// On Windows, a running executable is locked in place and is deleted by the
	// detached post-exit cleanup batch scheduled in removeService.
	if self != "" && runtime.GOOS != "windows" {
		if err := removeBinaryFn(self); err != nil && !os.IsNotExist(err) {
			e.log.Warn("uninstall: remove own binary failed", "path", self, "err", err)
		} else {
			e.log.Info("uninstall: removed own binary", "path", self)
		}
		_ = removeBinaryFn(self + ".old")
	}

	switch {
	case !removeData:
		e.log.Info("uninstall: keeping data dir", "dir", e.stateDir)
	case dataScheduled:
		// Removed once, by the post-exit batch; do not also delete it here
		// (that produced a misleading "removed" log before the real removal).
		e.log.Info("uninstall: data dir removal scheduled after exit", "dir", e.stateDir)
	default:
		e.removeDataDir()
	}
}

// containsServerData reports whether dir appears to be a watchman-server data
// directory (e.g. a control server running a self-managed local agent in the
// same data dir). We must never os.RemoveAll such a directory.
func containsServerData(dir string) bool {
	if dir == "" {
		return false
	}
	for _, marker := range []string{"agents.json", "settings.json", "users.json", "vault.json", "alerts.json", "audit.json"} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// removeDataDir deletes the agent data dir when it is whitelisted and not
// shared with a control server; otherwise only the agent's own state files.
func (e *Executor) removeDataDir() {
	dir := e.stateDir
	if !dataDirAllowed(dir) {
		e.log.Warn("uninstall: data dir not in whitelist; removing only agent state files", "dir", dir)
		e.removeStateFiles(false)
		return
	}
	if !runtimeDataDirAllowed(dir) {
		e.log.Warn("uninstall: data dir failed runtime path safety check; removing only agent state files", "dir", dir)
		e.removeStateFiles(false)
		return
	}
	if containsServerData(dir) {
		e.log.Warn("uninstall: refusing to remove shared control-server data dir; removing only agent state files", "dir", dir)
		e.removeStateFiles(true)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		e.log.Warn("uninstall: remove data dir failed", "dir", dir, "err", err)
	} else {
		e.log.Info("uninstall: removed data dir", "dir", dir)
	}
}

// removeStateFiles deletes only the agent's own files: the exact -state file
// and traffic-state.json next to it. includeLegacy additionally removes the
// conventional agent-state.json in a shared control-server dir.
func (e *Executor) removeStateFiles(includeLegacy bool) {
	var candidates []string
	if e.stateFile != "" {
		candidates = append(candidates, e.stateFile)
	}
	if e.stateDir != "" {
		candidates = append(candidates, filepath.Join(e.stateDir, "traffic-state.json"))
		if includeLegacy {
			candidates = append(candidates, filepath.Join(e.stateDir, "agent-state.json"))
		}
	}
	for _, p := range candidates {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			e.log.Warn("uninstall: remove agent state file failed", "path", p, "err", err)
		}
	}
}

// Official data roots that may be removed recursively (or any subdirectory).
var (
	posixDataRoots   = []string{"/var/lib/watchman", "/opt/watchman/data/agent"}
	windowsDataRoots = []string{`C:\ProgramData\Watchman`}
)

// safeDataDir reports whether dir is an official data root or a subdirectory
// of one. Any ".." segment is rejected outright, relative paths are rejected,
// and Windows paths compare case-insensitively. The check is purely lexical
// (path / manual cleaning instead of filepath.Clean) so it behaves the same
// on every host OS, including when Windows paths are tested on Linux.
func safeDataDir(dir string) bool {
	if dir == "" || hasDotDot(dir) {
		return false
	}
	if isWindowsAbs(dir) {
		return windowsDataDirAllowed(dir)
	}
	return posixDataDirAllowed(dir)
}

// windowsDataDirAllowed is the lexical Windows-root check, independent of the
// host OS so unit tests can run everywhere.
func windowsDataDirAllowed(dir string) bool {
	if !isWindowsAbs(dir) || hasDotDot(dir) {
		return false
	}
	clean := cleanWindows(dir)
	for _, root := range windowsDataRoots {
		if strings.EqualFold(clean, root) || strings.HasPrefix(strings.ToLower(clean), strings.ToLower(root)+`\`) {
			return true
		}
	}
	return false
}

// posixDataDirAllowed is the lexical POSIX-root check, independent of the
// host OS so unit tests can run everywhere.
func posixDataDirAllowed(dir string) bool {
	if dir == "" || hasDotDot(dir) {
		return false
	}
	if !strings.HasPrefix(dir, "/") || strings.Contains(dir, `\`) {
		return false
	}
	clean := path.Clean(dir)
	for _, root := range posixDataRoots {
		if clean == root || strings.HasPrefix(clean, root+"/") {
			return true
		}
	}
	return false
}

// safeRuntimeDataDir verifies the data dir on the host OS before recursive
// deletion: the path itself must not be a symlink/junction, and its resolved
// path must stay under this OS's official data roots. The lexical check is
// deliberately repeated here so a path that only looks safe (e.g. /var/lib
// on Windows, or C:\... on Linux) is rejected at runtime.
func safeRuntimeDataDir(dir string) bool {
	if !safeDataDir(dir) {
		return false
	}
	if !isRealDirectory(dir) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return windowsDataDirAllowed(resolved)
	}
	return posixDataDirAllowed(resolved)
}

// isRealDirectory reports whether path is an existing directory that is not
// itself a symlink/junction. Recursive deletion must never follow such a link.
func isRealDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir()
}

func hasDotDot(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// isWindowsAbs reports a drive-absolute path like C:\x or C:/x.
func isWindowsAbs(p string) bool {
	if len(p) < 3 || p[1] != ':' || (p[2] != '\\' && p[2] != '/') {
		return false
	}
	d := p[0]
	return (d >= 'A' && d <= 'Z') || (d >= 'a' && d <= 'z')
}

// cleanWindows normalizes separators and drops empty / "." segments. Callers
// must have rejected ".." already.
func cleanWindows(p string) string {
	var segs []string
	for _, seg := range strings.FieldsFunc(p[2:], func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg != "." {
			segs = append(segs, seg)
		}
	}
	return p[:2] + `\` + strings.Join(segs, `\`)
}
