package pty

import (
	"errors"
	"testing"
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

	// Already-quoted path must not be double-quoted.
	quoted := `"` + pwsh + `"`
	if got := resolveWindowsShell(quoted, lookPS); got != quoted {
		t.Errorf("already-quoted path altered: %q", got)
	}
}

func TestResolveWindowsCwd(t *testing.T) {
	if got := resolveWindowsCwd("/root", `C:\Users\Admin`, "C:", `C:\Windows`); got != `C:\Users\Admin` {
		t.Errorf("cwd /root = %q, want C:\\Users\\Admin", got)
	}
	if got := resolveWindowsCwd("/", "", "D:", `C:\Windows`); got != `D:\` {
		t.Errorf("cwd / without home = %q, want D:\\", got)
	}
	if got := resolveWindowsCwd(`D:\apps`, `C:\Users\Admin`, "C:", `C:\Windows`); got != `D:\apps` {
		t.Errorf("explicit cwd = %q, want D:\\apps", got)
	}
}
