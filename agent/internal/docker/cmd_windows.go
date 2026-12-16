//go:build windows

package docker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/registry"
)

// defaultDockerLookPath resolves the docker CLI for the agent process. It
// tries the process PATH first, then falls back to the machine-wide PATH in
// the registry: the Windows agent is launched by the watchdog under Task
// Scheduler, so its process PATH is frozen at the time the scheduler (or
// watchdog) started. A docker CLI installed or added to PATH after that is
// invisible to exec.LookPath even though every new shell sees it.
func defaultDockerLookPath(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	if p := findExecutableInDirs(registryMachinePathDirs(), name+".exe", name); p != "" {
		return p, nil
	}
	return "", exec.ErrNotFound
}

// registryMachinePathDirs reads the machine-wide PATH from the registry and
// returns its expanded directory entries. It is the environment every newly
// spawned process on the host should see, regardless of what this process
// inherited at startup.
func registryMachinePathDirs() []string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	raw, _, err := k.GetStringValue("Path")
	if err != nil || raw == "" {
		return nil
	}
	var dirs []string
	for _, entry := range strings.Split(raw, ";") {
		entry = strings.TrimSpace(strings.Trim(entry, `"`))
		if entry == "" {
			continue
		}
		// Expand %VAR% placeholders against the current environment; the
		// values used in machine PATH (e.g. %SystemRoot%) are stable across
		// sessions, so stale inherited values are still correct here.
		dirs = append(dirs, os.ExpandEnv(entry))
	}
	return dirs
}

// findExecutableInDirs returns the first existing file matching one of names
// in dirs, or "" when none is found. Split out from the registry read so the
// lookup order is unit-testable without touching the registry.
func findExecutableInDirs(dirs []string, names ...string) string {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	return ""
}

// dockerCommand mirrors the Unix process-group isolation on Windows so a
// timed-out docker CLI invocation terminates its entire child process tree.
func dockerCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		if _, err := exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).CombinedOutput(); err != nil {
			// Avoid matching localized taskkill strings (e.g. zh-CN); probing
			// Process.Kill tells us in a locale-neutral way if it already exited.
			if killErr := cmd.Process.Kill(); errors.Is(killErr, os.ErrProcessDone) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
