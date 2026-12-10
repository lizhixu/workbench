//go:build windows

// Package pty windows implementation using ConPTY.
package pty

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/UserExistsError/conpty"
)

type windowsPTY struct {
	c  *conpty.ConPty
	ex *exec.Cmd
}

func Open(cfg Config) (PTY, error) {
	commandLine := resolveWindowsShell(cfg.Shell, exec.LookPath)

	home, _ := os.UserHomeDir()
	wd, _ := os.Getwd()
	cwd := resolveWindowsCwd(cfg.Cwd, home, os.Getenv("SystemDrive"), wd)

	// A shell the operator configured explicitly but which does not exist
	// must surface as an error, not be silently replaced by the
	// powershell/cmd fallback below (that fallback is only for binaries
	// that exist but fail to launch).
	if name := commandExecutable(commandLine); name != "" {
		if _, lookErr := exec.LookPath(name); lookErr != nil {
			return nil, fmt.Errorf("start %q: %w", commandLine, lookErr)
		}
	}

	c, err := conpty.Start(commandLine, conpty.ConPtyDimensions(int(cfg.Cols), int(cfg.Rows)), conpty.ConPtyWorkDir(cwd))
	if err != nil {
		// Fall back through powershell.exe -> cmd.exe. Skip the host fallback
		// only when the requested shell already is cmd.exe, i.e. retrying it
		// would repeat the same failure.
		firstErr := err
		alreadyCmd := isCmdCommandLine(commandLine)
		if !alreadyCmd {
			c, err = conpty.Start("powershell.exe", conpty.ConPtyDimensions(int(cfg.Cols), int(cfg.Rows)), conpty.ConPtyWorkDir(cwd))
		}
		if err != nil && !alreadyCmd {
			c, err = conpty.Start("cmd.exe", conpty.ConPtyDimensions(int(cfg.Cols), int(cfg.Rows)), conpty.ConPtyWorkDir(cwd))
		}
		if err != nil {
			return nil, fmt.Errorf("start %q: %w", commandLine, firstErr)
		}
	}

	return &windowsPTY{c: c}, nil
}

// commandExecutable returns the unquoted executable (first word) of a
// Windows command line, or "" when the line is empty.
func commandExecutable(commandLine string) string {
	fields := splitWindowsWords(commandLine)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], `"`)
}

// isCmdCommandLine reports whether the requested command already targets
// cmd.exe, in which case retrying cmd.exe after a launch failure is pointless.
func isCmdCommandLine(commandLine string) bool {
	fields := splitWindowsWords(commandLine)
	if len(fields) == 0 {
		return false
	}
	name := strings.Trim(fields[0], `"`)
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	switch strings.ToLower(name) {
	case "cmd", "cmd.exe":
		return true
	}
	return false
}

func (w *windowsPTY) Read(p []byte) (int, error) {
	return w.c.Read(p)
}

func (w *windowsPTY) Write(p []byte) (int, error) {
	return w.c.Write(p)
}

func (w *windowsPTY) Resize(cols, rows uint16) error {
	return w.c.Resize(int(cols), int(rows))
}

func (w *windowsPTY) Close() error {
	w.c.Close()
	return nil
}
