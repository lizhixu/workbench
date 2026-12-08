//go:build windows

// Package pty windows implementation using ConPTY.
package pty

import (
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

	c, err := conpty.Start(commandLine, conpty.ConPtyDimensions(int(cfg.Cols), int(cfg.Rows)), conpty.ConPtyWorkDir(cwd))
	if err != nil {
		// Fallback: try with powershell.exe or cmd.exe if the requested shell failed.
		if strings.Contains(strings.ToLower(commandLine), "powershell") {
			c, err = conpty.Start("powershell.exe", conpty.ConPtyDimensions(int(cfg.Cols), int(cfg.Rows)), conpty.ConPtyWorkDir(cwd))
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}

	return &windowsPTY{c: c}, nil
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
