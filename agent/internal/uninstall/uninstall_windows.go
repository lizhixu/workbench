//go:build windows

package uninstall

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000
)

// removeService deletes the agent's Scheduled Task registration and schedules
// post-exit cleanup. It returns true when the data dir removal was handed to
// the post-exit batch, so the caller must not remove it a second time.
//
// The official installer registers the agent as the Scheduled Task
// "WatchmanAgent" (NOT a Windows service), so sc.exe is the wrong tool
// here.
//
// IMPORTANT: we must NOT run "schtasks /End /TN WatchmanAgent" here — doing so
// terminates the task's entire process tree (including this running agent)
// before /Delete, watchdog termination, and post-exit batch scheduling can
// complete. Deleting the task definition first prevents the scheduler from
// restarting the watchdog when we kill it next, and we exit ourselves at the
// end of uninstall.
func (e *Executor) removeService(self string, removeData bool) bool {
	e.runCmd("schtasks", "/Delete", "/TN", "WatchmanAgent", "/F")
	e.runCmd("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command",
		`Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" -ErrorAction SilentlyContinue | Where-Object { $_.ProcessId -ne $PID -and $_.CommandLine -like '*watchman-agent-watchdog*' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }`)
	// Best-effort fallback for a manually registered service, if any.
	// No "sc.exe stop": that would kill this process mid-uninstall.
	e.runCmd("sc.exe", "delete", "watchman-agent")

	// Schedule self + watchdog + data dir deletion after exit: a running image
	// cannot be removed on Windows. The detached child cmd survives our exit.
	removeDirInBatch := removeData && runtimeDataDirAllowed(e.stateDir) && !containsServerData(e.stateDir)
	if self == "" && !removeDirInBatch {
		return false
	}
	batch, err := buildWindowsCleanupBatch(self, e.stateDir, removeDirInBatch)
	if err != nil {
		e.log.Warn("uninstall: refusing to schedule self-delete", "err", err)
		return false
	}
	if err := e.startDetached(batch); err != nil {
		e.log.Warn("uninstall: schedule self-delete failed", "err", err)
		return false
	}
	e.log.Info("uninstall: scheduled self-delete after exit", "remove_data_dir", removeDirInBatch)
	return removeDirInBatch
}

// startDetached launches the cleanup batch outside our process group and, when
// allowed, outside our job object (a Scheduled Task job may otherwise kill the
// child when the agent exits). If the job forbids breakaway, Start fails with
// access denied, so retry without CREATE_BREAKAWAY_FROM_JOB.
func (e *Executor) startDetached(batch string) error {
	base := uint32(createNewProcessGroup | detachedProcess)
	first := e.startBatch(batch, base|createBreakawayFromJob)
	if first == nil {
		return nil
	}
	e.log.Warn("uninstall: start cleanup with job breakaway failed; retrying without", "err", first)
	if err := e.startBatch(batch, base); err != nil {
		return fmt.Errorf("with breakaway: %v; without breakaway: %w", first, err)
	}
	return nil
}

func (e *Executor) startBatch(batch string, flags uint32) error {
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: flags,
		CmdLine:       `cmd.exe /S /C "` + batch + `"`,
	}
	return cmd.Start()
}

func (e *Executor) runCmd(name string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		e.log.Warn("uninstall: command failed", "cmd", name+" "+strings.Join(args, " "), "err", err, "out", strings.TrimSpace(string(out)))
	}
}
