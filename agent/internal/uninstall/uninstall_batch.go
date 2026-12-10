package uninstall

import (
	"fmt"
	"strings"
)

// batchUnsafeChars are characters cmd.exe interprets even inside double
// quotes (%VAR% expansion, ! delayed expansion, ^ escape) or that break out
// of the quoting (", & command separator, pipes, redirection, NUL,
// newlines). Paths containing them are refused rather than escaped.
// Parentheses stay allowed because Program Files (x86) is a valid install
// location.
const batchUnsafeChars = "%^&!\"\r\n|<>\x00"

func checkBatchPath(kind, p string) error {
	if i := strings.IndexAny(p, batchUnsafeChars); i >= 0 {
		return fmt.Errorf("%s path %q contains unsupported character %q for cleanup batch", kind, p, p[i])
	}
	return nil
}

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

// isOfficialWindowsInstallDir reports whether dir is the official Windows
// installer directory (<drive>:\Program Files\Watchman). Only that directory is
// eligible for an empty-directory rmdir on uninstall; arbitrary parent paths
// that merely contain "watchman" elsewhere (e.g. C:\Users\watchman-dev\tools)
// must never be removed.
func isOfficialWindowsInstallDir(dir string) bool {
	norm := strings.TrimRight(strings.ReplaceAll(dir, "/", `\`), `\`)
	if len(norm) < 3 || norm[1] != ':' {
		return false
	}
	drive := norm[0]
	if !((drive >= 'A' && drive <= 'Z') || (drive >= 'a' && drive <= 'z')) {
		return false
	}
	return strings.EqualFold(norm[2:], `\Program Files\Watchman`)
}

// buildWindowsCleanupBatch constructs the detached cmd.exe cleanup command run
// after the Windows agent process exits: waits briefly for the process lock to
// clear, deletes the binary (plus any .old backup from self-upgrade and the
// watchdog launcher), removes the official install directory only if empty,
// and removes the data directory when removeData && safeDataDir. It returns an
// error when a path it would embed contains cmd.exe metacharacters.
func buildWindowsCleanupBatch(self, stateDir string, removeData bool) (string, error) {
	if err := checkBatchPath("executable", self); err != nil {
		return "", err
	}
	// A trailing backslash before the closing quote escapes that quote for
	// cmd.exe, so the path must be embedded without it.
	stateDir = strings.TrimRight(stateDir, `\`)
	removeDir := removeData && safeDataDir(stateDir)
	if removeDir {
		if err := checkBatchPath("data dir", stateDir); err != nil {
			return "", err
		}
	}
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
			if isOfficialWindowsInstallDir(installDir) {
				parts = append(parts, `rmdir /q "`+installDir+`"`)
			}
		}
	}
	if removeDir {
		parts = append(parts, `rmdir /s /q "`+stateDir+`"`)
	}
	return strings.Join(parts, " & "), nil
}
