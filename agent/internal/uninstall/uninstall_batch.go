package uninstall

import "strings"

// windowsDir returns the parent directory of a Windows path regardless of the
// host OS running unit tests.
func windowsDir(p string) string {
	idx := strings.LastIndexAny(p, `\/`)
	if idx <= 0 {
		return ""
	}
	// Preserve drive root like "C:\".
	if idx == 2 && len(p) >= 3 && p[1] == ':' {
		return p[:3]
	}
	return p[:idx]
}

// buildWindowsCleanupBatch constructs the detached cmd.exe cleanup command run
// after the Windows agent process exits: waits briefly for the process lock to
// clear, deletes the binary (plus any .old backup from self-upgrade and the
// watchdog launcher), and removes the watchman install/data directories when
// their paths pass safeDataDir.
func buildWindowsCleanupBatch(self, stateDir string, removeData bool) string {
	var parts []string
	parts = append(parts, "ping -n 4 127.0.0.1 >nul")
	if self != "" {
		parts = append(parts, `del /f /q "`+self+`"`)
		parts = append(parts, `del /f /q "`+self+`.old"`)
		if installDir := windowsDir(self); installDir != "" {
			sep := `\`
			if strings.HasSuffix(installDir, `\`) || strings.HasSuffix(installDir, `/`) {
				sep = ""
			}
			parts = append(parts, `del /f /q "`+installDir+sep+`watchman-agent-watchdog.ps1"`)
			if safeDataDir(installDir) {
				parts = append(parts, `rmdir /s /q "`+installDir+`"`)
			}
		}
	}
	if removeData && safeDataDir(stateDir) {
		parts = append(parts, `rmdir /s /q "`+stateDir+`"`)
	}
	return strings.Join(parts, " & ")
}
