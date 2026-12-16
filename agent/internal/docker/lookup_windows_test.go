//go:build windows

package docker

import (
	"os"
	"path/filepath"
	"testing"
)

// The machine PATH fallback must find docker.exe (or docker) in the first
// directory that contains it, skipping empty/nonexistent entries.
func TestFindExecutableInDirs(t *testing.T) {
	empty := t.TempDir()
	withDocker := t.TempDir()
	if err := os.WriteFile(filepath.Join(withDocker, "docker.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := findExecutableInDirs([]string{"", filepath.Join(empty, "missing"), empty, withDocker}, "docker.exe", "docker"); got != filepath.Join(withDocker, "docker.exe") {
		t.Fatalf("expected docker.exe in %s, got %q", withDocker, got)
	}
	if got := findExecutableInDirs([]string{empty}, "docker.exe", "docker"); got != "" {
		t.Fatalf("expected empty result when absent, got %q", got)
	}
}

// A directory named docker.exe must not be treated as the executable.
func TestFindExecutableInDirsSkipsDirectories(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "docker.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findExecutableInDirs([]string{dir}, "docker.exe"); got != "" {
		t.Fatalf("directory must not match executable, got %q", got)
	}
}
