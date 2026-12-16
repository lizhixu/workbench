//go:build !windows

package docker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// defaultDockerLookPath resolves the docker CLI from the process PATH. Unix
// hosts have no registry-style machine environment; a plain LookPath matches
// how systemd/init launches the agent.
func defaultDockerLookPath(name string) (string, error) {
	return exec.LookPath(name)
}

// dockerCommand builds a process-group isolated command whose entire process
// tree is killed when ctx expires, matching agent/internal/exec. This keeps
// timed-out CLI wrappers (such as podman-docker) or child helpers from
// lingering after timeout and holding storage locks or thrashing disk reads.
func dockerCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}
