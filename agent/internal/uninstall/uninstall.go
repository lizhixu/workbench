// Package uninstall implements agent self-uninstall.
//
// When the control plane unbinds a host with "uninstall agent" requested,
// the server sends an UninstallRequest over the existing agent stream.
// The agent then stops and removes its service registration, deletes its
// own binary and (optionally) its data dir, and exits.
//
// Safety: only well-known install paths from the official installer are
// ever removed, and the data dir is removed only when its path looks like
// a watchman dir. A dev agent run from an arbitrary path still exits, but
// no unrelated files are touched.
package uninstall

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"watchman/proto/agentpb"
)

// Executor performs the self-uninstall.
type Executor struct {
	log       *slog.Logger
	stateDir  string // agent data dir (dir of the -state file)
	stateFile string // exact -state file path, used when stateDir is shared with server
	onStart   func() // called immediately once uninstall is accepted

	once     sync.Once
	exitFunc func(int)
}

// New creates an Executor. stateDir is the agent's data directory; it is
// removed only when req.RemoveData is set and the path is safe.
func New(log *slog.Logger, stateDir string) *Executor {
	if log == nil {
		log = slog.Default()
	}
	return &Executor{log: log, stateDir: stateDir, exitFunc: os.Exit}
}

// SetStateFile records the agent's exact -state file path so a shared
// directory (e.g. a control server's data dir) can remove only the agent's
// own state files instead of wiping the whole directory.
func (e *Executor) SetStateFile(path string) {
	e.stateFile = path
}

// SetOnStart registers a callback invoked once when uninstall begins (before
// the 2s grace delay), e.g. to prevent the dialer from reconnecting if the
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
		go func() {
			// Let the stream close / disconnect propagate first.
			time.Sleep(2 * time.Second)
			e.run(removeData)
			e.exitFunc(0)
		}()
	})
}

func (e *Executor) run(removeData bool) {
	self, err := os.Executable()
	if err != nil {
		e.log.Warn("uninstall: cannot determine own executable", "err", err)
	} else if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}

	e.removeService(self, removeData)

	// On Windows, a running executable is locked in place and is deleted by the
	// detached post-exit cleanup batch scheduled in removeService.
	if self != "" && runtime.GOOS != "windows" {
		if err := os.Remove(self); err != nil && !os.IsNotExist(err) {
			e.log.Warn("uninstall: remove own binary failed", "path", self, "err", err)
		} else {
			e.log.Info("uninstall: removed own binary", "path", self)
		}
		_ = os.Remove(self + ".old")
	}

	if removeData {
		e.removeDataDir()
	} else {
		e.log.Info("uninstall: keeping data dir", "dir", e.stateDir)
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

// removeDataDir deletes the agent data dir when it is safe to do so.
func (e *Executor) removeDataDir() {
	dir := e.stateDir
	if !safeDataDir(dir) {
		e.log.Warn("uninstall: refusing to remove data dir (unsafe path)", "dir", dir)
		return
	}
	if containsServerData(dir) {
		e.log.Warn("uninstall: refusing to remove shared control-server data dir; removing only agent state files", "dir", dir)
		cleanDir := filepath.Clean(dir)
		candidates := []string{
			filepath.Join(dir, "agent-state.json"),
			filepath.Join(dir, "traffic-state.json"),
		}
		if e.stateFile != "" && filepath.Clean(filepath.Dir(e.stateFile)) == cleanDir {
			candidates = append(candidates, e.stateFile)
		}
		for _, p := range candidates {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				e.log.Warn("uninstall: remove agent state file failed", "path", p, "err", err)
			}
		}
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		e.log.Warn("uninstall: remove data dir failed", "dir", dir, "err", err)
	} else {
		e.log.Info("uninstall: removed data dir", "dir", dir)
	}
}

// safeDataDir guards against catastrophic paths: the dir must be
// non-empty, absolute-ish, contain "watchman", and not be a system root.
func safeDataDir(dir string) bool {
	if dir == "" {
		return false
	}
	clean := filepath.Clean(dir)
	if clean == "." || clean == "/" || clean == "" {
		return false
	}
	if !strings.Contains(strings.ToLower(clean), "watchman") {
		return false
	}
	// Never allow top-level system dirs even if oddly named.
	for _, root := range []string{"/usr", "/etc", "/bin", "/sbin", "/var", "/opt", "/home", "/root", "/tmp"} {
		if clean == root {
			return false
		}
	}
	return true
}
