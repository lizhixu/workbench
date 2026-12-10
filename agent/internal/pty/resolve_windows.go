package pty

import (
	"os"
	"strings"
	"unicode"
)

// statDir resolves a directory for resolveWindowsCwd. It is a variable so
// unit tests can run deterministically without creating Windows paths.
var statDir = os.Stat

func isPosixOnlyShell(shell string) bool {
	s := strings.ToLower(strings.TrimSpace(shell))
	if s == "" {
		return true
	}
	// A multi-token command line (e.g. "docker exec -it web /bin/sh") is a
	// container/remote command, never a request for a host shell. Treating
	// it as POSIX-only would hijack the container terminal to host
	// powershell.exe.
	if hasUnquotedWhitespace(s) {
		return false
	}
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	if idx := strings.LastIndexAny(s, `/\`); idx >= 0 {
		s = s[idx+1:]
	}
	switch s {
	case "bash", "sh", "zsh", "ash", "dash":
		return true
	}
	return false
}

// hasUnquotedWhitespace reports whether s contains whitespace outside quotes.
func hasUnquotedWhitespace(s string) bool {
	var quote rune
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote == 0:
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case unicode.IsSpace(r):
			return true
		}
	}
	return false
}

// splitWindowsWords splits a Windows command line on whitespace, honoring
// double quotes and treating backslash as a path separator rather than an
// escape character.
func splitWindowsWords(s string) []string {
	var words []string
	var cur strings.Builder
	quoted := false
	inWord := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			inWord = true
		case unicode.IsSpace(r) && !quoted:
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// isSingleExecutablePathWithSpaces reports whether shell is one executable
// path containing whitespace (e.g. `C:\Program Files\PowerShell\7\pwsh.exe`)
// rather than a multi-token command line (`powershell.exe -NoLogo`,
// `docker exec -it web /bin/sh`). Only the former may be wrapped in quotes.
func isSingleExecutablePathWithSpaces(shell string) bool {
	if !strings.ContainsAny(shell, " \t") {
		return false
	}
	if strings.HasPrefix(shell, `"`) && strings.HasSuffix(shell, `"`) {
		return false
	}
	words := splitWindowsWords(shell)
	if len(words) < 2 {
		return false
	}
	hasSep := false
	for _, w := range words {
		// Switches mean this is a command line with arguments, not a path.
		if strings.HasPrefix(w, "-") || (strings.HasPrefix(w, "/") && len(w) > 1) {
			return false
		}
		if strings.ContainsAny(w, `\/`) {
			hasSep = true
		}
	}
	return hasSep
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
	if isSingleExecutablePathWithSpaces(shell) {
		shell = `"` + shell + `"`
	}
	return shell
}

// resolveWindowsCwd maps empty, Unix-style paths (any leading "/" such as
// "/tmp", "/home/user", "/root", "/"), and non-existent directories to a
// valid Windows directory (user home -> SystemDrive root -> fallbackWd).
func resolveWindowsCwd(requested, homeDir, sysDrive, fallbackWd string) string {
	cwd := strings.TrimSpace(requested)
	if cwd != "" && !strings.HasPrefix(cwd, "/") && !strings.HasPrefix(cwd, `\`) {
		if info, err := statDir(cwd); err == nil && info.IsDir() {
			return cwd
		}
	}
	if home := strings.TrimSpace(homeDir); home != "" {
		if info, err := statDir(home); err == nil && info.IsDir() {
			return home
		}
	}
	if strings.TrimSpace(sysDrive) != "" {
		return strings.TrimRight(sysDrive, `\`) + `\`
	}
	return fallbackWd
}
