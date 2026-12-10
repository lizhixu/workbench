package pty

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestResolveWindowsShell(t *testing.T) {
	lookPS := func(name string) (string, error) {
		if name == "powershell.exe" {
			return `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`, nil
		}
		return "", errors.New("not found")
	}
	lookFail := func(string) (string, error) { return "", errors.New("not found") }

	for _, req := range []string{"", "bash", "/bin/bash", "/bin/sh", "zsh"} {
		got := resolveWindowsShell(req, lookPS)
		if got != `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe` {
			t.Errorf("resolveWindowsShell(%q) = %q, want powershell.exe", req, got)
		}
		if gotFail := resolveWindowsShell(req, lookFail); gotFail != "cmd.exe" {
			t.Errorf("resolveWindowsShell(%q) fallback = %q, want cmd.exe", req, gotFail)
		}
	}

	// Paths containing spaces must be quoted for CreateProcess / ConPTY.
	pwsh := `C:\Program Files\PowerShell\7\pwsh.exe`
	if got := resolveWindowsShell(pwsh, lookPS); got != `"`+pwsh+`"` {
		t.Errorf("space path not quoted: %q", got)
	}

	// Multi-token command lines must never be treated as a single path or
	// hijacked to a host shell: container terminals and explicit arguments
	// pass through untouched.
	for _, cmd := range []string{
		`docker exec -it web /bin/sh`,
		`docker exec -it web cmd.exe`,
		`powershell.exe -NoLogo`,
	} {
		if got := resolveWindowsShell(cmd, lookPS); got != cmd {
			t.Errorf("multi-token command %q was rewritten to %q", cmd, got)
		}
		if isPosixOnlyShell(cmd) {
			t.Errorf("isPosixOnlyShell(%q) = true, want false (multi-token command)", cmd)
		}
	}

	// Already-quoted path must not be double-quoted.
	quoted := `"` + pwsh + `"`
	if got := resolveWindowsShell(quoted, lookPS); got != quoted {
		t.Errorf("already-quoted path altered: %q", got)
	}
}

type fakeDirInfo struct{}

func (fakeDirInfo) Name() string       { return "dir" }
func (fakeDirInfo) Size() int64        { return 0 }
func (fakeDirInfo) Mode() os.FileMode  { return os.ModeDir }
func (fakeDirInfo) ModTime() time.Time { return time.Time{} }
func (fakeDirInfo) IsDir() bool        { return true }
func (fakeDirInfo) Sys() any           { return nil }

func TestResolveWindowsCwd(t *testing.T) {
	origStat := statDir
	t.Cleanup(func() { statDir = origStat })
	statDir = func(name string) (os.FileInfo, error) {
		switch name {
		case `C:\Users\Admin`, `D:\apps`:
			return fakeDirInfo{}, nil
		}
		return nil, os.ErrNotExist
	}

	if got := resolveWindowsCwd("/root", `C:\Users\Admin`, "C:", `C:\Windows`); got != `C:\Users\Admin` {
		t.Errorf("cwd /root = %q, want C:\\Users\\Admin", got)
	}
	if got := resolveWindowsCwd("/", "", "D:", `C:\Windows`); got != `D:\` {
		t.Errorf("cwd / without home = %q, want D:\\", got)
	}
	if got := resolveWindowsCwd(`D:\apps`, `C:\Users\Admin`, "C:", `C:\Windows`); got != `D:\apps` {
		t.Errorf("explicit cwd = %q, want D:\\apps", got)
	}

	// Any Unix-style path (not just "/" and "/root") is remapped.
	for _, unixPath := range []string{"/tmp", "/home/user", "/root", "/"} {
		if got := resolveWindowsCwd(unixPath, `C:\Users\Admin`, "C:", `C:\Windows`); got != `C:\Users\Admin` {
			t.Errorf("cwd %q = %q, want C:\\Users\\Admin", unixPath, got)
		}
	}

	// A non-existent Windows directory falls back to the home directory.
	if got := resolveWindowsCwd(`D:\missing`, `C:\Users\Admin`, "C:", `C:\Windows`); got != `C:\Users\Admin` {
		t.Errorf("nonexistent cwd = %q, want C:\\Users\\Admin", got)
	}

	// Missing home falls back to the SystemDrive root, then the working dir.
	if got := resolveWindowsCwd("/tmp", `C:\Users\Gone`, "C:", `C:\Windows`); got != `C:\` {
		t.Errorf("cwd with missing home = %q, want C:\\", got)
	}
	if got := resolveWindowsCwd("/tmp", "", "", `C:\Windows`); got != `C:\Windows` {
		t.Errorf("cwd with no fallbacks = %q, want C:\\Windows", got)
	}
}
