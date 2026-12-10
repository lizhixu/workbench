//go:build windows

package exec

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// configureProcessGroup puts the command in its own process group so a
// timeout kill can reach the whole tree it spawns (shell plus children),
// not just the shell itself.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
}

// killProcessGroup kills the command's process tree. Windows has no
// kill(-pgid) equivalent, so taskkill /T walks the tree. The process may
// already be gone when the timeout fires; that is not an error.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return os.ErrProcessDone
	}
	out, err := exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).CombinedOutput()
	if err != nil {
		// Exit code 128 means the process is already gone across all Windows
		// locales (including zh-CN where the message is localized, not "not found").
		var exitErr *exec.ExitError
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 128) || bytes.Contains(bytes.ToLower(out), []byte("not found")) {
			return os.ErrProcessDone
		}
		// taskkill can fail for reasons unrelated to the process (restricted
		// environment/sandbox, missing permission), so fall back to killing
		// the direct child. ErrProcessDone is mapped so callers can treat an
		// already-exited process as benign.
		if killErr := cmd.Process.Kill(); killErr != nil {
			if errors.Is(killErr, os.ErrProcessDone) {
				return os.ErrProcessDone
			}
			return killErr
		}
		return nil
	}
	return nil
}
