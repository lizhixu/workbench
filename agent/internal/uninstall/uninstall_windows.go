//go:build windows

package uninstall

import (
	"os/exec"
	"strings"
	"syscall"
)

// removeService deletes the agent's Scheduled Task registration.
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
func (e *Executor) removeService(self string, removeData bool) {
	e.runCmd("schtasks", "/Delete", "/TN", "WatchmanAgent", "/F")
	e.runCmd("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command",
		`Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" -ErrorAction SilentlyContinue | Where-Object { $_.CommandLine -like '*watchman-agent-watchdog*' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }`)
	// Best-effort fallback for a manually registered service, if any.
	// No "sc.exe stop": that would kill this process mid-uninstall.
	e.runCmd("sc.exe", "delete", "watchman-agent")

	// Schedule self + watchdog + data dir deletion after exit: a running image
	// cannot be removed on Windows. The detached child cmd survives our exit.
	removeDirInBatch := removeData && safeDataDir(e.stateDir) && !containsServerData(e.stateDir)
	if self != "" || removeDirInBatch {
		batch := buildWindowsCleanupBatch(self, e.stateDir, removeDirInBatch)
		cmd := exec.Command("cmd.exe", "/C", batch)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			// CREATE_NEW_PROCESS_GROUP (0x200) | DETACHED_PROCESS (0x8)
			CreationFlags: 0x00000200 | 0x00000008,
		}
		if err := cmd.Start(); err != nil {
			e.log.Warn("uninstall: schedule self-delete failed", "err", err)
		} else {
			e.log.Info("uninstall: scheduled self-delete after exit")
		}
	}
}

func (e *Executor) runCmd(name string, args ...string) {
	cmd := exec.Command(name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		e.log.Warn("uninstall: command failed", "cmd", name+" "+strings.Join(args, " "), "err", err, "out", strings.TrimSpace(string(out)))
	}
}
