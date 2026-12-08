package pty

import "strings"

func isPosixOnlyShell(shell string) bool {
	s := strings.ToLower(strings.TrimSpace(shell))
	if s == "" {
		return true
	}
	if idx := strings.LastIndexAny(s, `/\`); idx >= 0 {
		s = s[idx+1:]
	}
	switch s {
	case "bash", "sh", "zsh", "ash", "dash":
		return true
	}
	return false
}

// resolveWindowsShell maps empty or POSIX-only shell names (e.g. "/bin/bash"
// from default server settings) to powershell.exe / cmd.exe, and quotes paths
// containing spaces for CreateProcess / ConPTY.
func resolveWindowsShell(requested string, lookPath func(string) (string, error)) string {
	shell := strings.TrimSpace(requested)
	if isPosixOnlyShell(shell) {
		if lookPath != nil {
			if p, err := lookPath("powershell.exe"); err == nil && p != "" {
				shell = p
			} else {
				shell = "cmd.exe"
			}
		} else {
			shell = "cmd.exe"
		}
	}
	if strings.ContainsAny(shell, " \t") && !(strings.HasPrefix(shell, `"`) && strings.HasSuffix(shell, `"`)) {
		shell = `"` + shell + `"`
	}
	return shell
}

// resolveWindowsCwd maps empty or Unix-style root paths ("/", "/root") to a
// valid Windows directory (user home -> SystemDrive root -> fallbackWd).
func resolveWindowsCwd(requested, homeDir, sysDrive, fallbackWd string) string {
	cwd := strings.TrimSpace(requested)
	if cwd != "" && cwd != "/" && cwd != "/root" && cwd != `\` {
		return cwd
	}
	if strings.TrimSpace(homeDir) != "" {
		return homeDir
	}
	if strings.TrimSpace(sysDrive) != "" {
		return strings.TrimRight(sysDrive, `\`) + `\`
	}
	return fallbackWd
}
