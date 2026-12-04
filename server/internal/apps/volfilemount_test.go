package apps

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---- 单文件 bind 挂载（/host/app.toml:/app/app.toml）----
//
// 卷发现、打包、恢复与迁移此前一律把宿主路径当目录：恢复先 `mkdir -p`
// 配置文件路径（文件已存在时直接 "File exists" 失败，不存在则在该位置长出
// 一个目录，容器随后把目录挂到配置文件上）、迁移先 `mkdir -p` 再 `tar -C`
// 同样失败。这组测试钉住「文件就是文件」的口径。

func TestParseComposeDiscoverOutputSourceKind(t *testing.T) {
	stdout := strings.Join([]string{
		"CONTAINER_MOUNT|clewdr|bind||/etc/dokploy/clewdr.toml|/app/clewdr.toml|true|f",
		"CONTAINER_MOUNT|clewdr|bind||/opt/data|/data|true|d",
		"CONTAINER_MOUNT|clewdr|volume|clewdr_data|/var/lib/docker/volumes/clewdr_data/_data|/etc/clewdr|true|d",
		// 旧 Agent 只有 7 个字段：kind 必须是「未知」，不能猜成目录。
		"CONTAINER_MOUNT|clewdr|bind||/opt/old|/old|true",
	}, "\n")

	vols := parseComposeDiscoverOutput([]byte(stdout))
	byDst := map[string]DiscoveredVolume{}
	for _, v := range vols {
		byDst[v.ContainerPath] = v
	}
	if got := byDst["/app/clewdr.toml"].SourceKind; got != VolumeSourceFile {
		t.Errorf("file bind kind = %q, want %q", got, VolumeSourceFile)
	}
	if got := byDst["/data"].SourceKind; got != VolumeSourceDir {
		t.Errorf("dir bind kind = %q, want %q", got, VolumeSourceDir)
	}
	// 具名卷挂载点永远是目录，不携带文件判定（避免把卷挂载点误判成文件）。
	if got := byDst["/etc/clewdr"].SourceKind; got != "" {
		t.Errorf("named volume kind = %q, want empty", got)
	}
	if got := byDst["/old"].SourceKind; got != "" {
		t.Errorf("legacy 7-field mount kind = %q, want empty", got)
	}
}

func TestParseVolumeSourceKinds(t *testing.T) {
	out := parseVolumeSourceKinds([]byte("0|file\n1|dir\n2|-\nbogus\n3|file\n"))
	if out[0] != VolumeSourceFile || out[1] != VolumeSourceDir || out[3] != VolumeSourceFile {
		t.Errorf("parsed kinds = %v", out)
	}
	if _, ok := out[2]; ok {
		t.Errorf("unknown kind must stay absent, got %v", out)
	}
	if strings.Contains(volumeSourceKindsScript([]string{"/a", "/b"}), "-C ") {
		t.Error("kind probe must not extract anything")
	}
}

func TestVolumeBackupScriptFileSource(t *testing.T) {
	script := volumeBackupScript("/etc/app/app.toml", "/var/backups/x.tar.gz")
	if !strings.Contains(script, `tar -C "$(dirname '/etc/app/app.toml')" -czf '/var/backups/x.tar.gz' "$(basename '/etc/app/app.toml')"`) {
		t.Errorf("file source must be archived by basename from its parent:\n%s", script)
	}
	if !strings.Contains(script, `elif [ -f '/etc/app/app.toml' ]; then`) {
		t.Errorf("file source branch missing (a file must never take the dir branch):\n%s", script)
	}
	// 目录分支保持原样。
	dirScript := volumeBackupScript("/opt/data", "/var/backups/x.tar.gz")
	if !strings.Contains(dirScript, `tar -C '/opt/data' -czf '/var/backups/x.tar.gz' .`) {
		t.Errorf("dir source must keep the direct pack:\n%s", dirScript)
	}
}

func TestVolumeMultiRestoreScriptFileTargetText(t *testing.T) {
	dest := "/etc/dokploy/compose/ai-clewdr-jqvgez/code/clewdr.toml"
	script := volumeMultiRestoreScript("/var/backups/x.tar.gz", "/var/backups/safety", true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/clewdr.toml", DestIsFile: true}})

	if strings.Contains(script, `mkdir -p "$(dirname '`+dest+`')"`) == false {
		t.Errorf("file restore must create the parent directory:\n%s", script)
	}
	if !strings.Contains(script, `mv -f "$SRC" '`+dest+`'`) {
		t.Errorf("file restore must write the bytes back to the same path:\n%s", script)
	}
	if !strings.Contains(script, "IS_FILE=1") || !strings.Contains(script, "MTYPE=$(tar -tvf") {
		t.Errorf("file/dir verdict must be derived from the archive member type:\n%s", script)
	}
	if !strings.Contains(script, "pre-restore-0.orig") {
		t.Errorf("file target needs its own safety copy:\n%s", script)
	}
	// 目录分支仍保留原来的快照解包与清空逻辑（同一脚本里两类目标共存）。
	if !strings.Contains(script, "--strip-components=2 'volumes/vol_0'") {
		t.Errorf("dir branch lost the snapshot unpack:\n%s", script)
	}
}

// TestVolumeMultiRestoreScriptFileTargetRealUnpack runs the generated script
// through a real sh: a string assertion cannot prove the file's bytes landed
// at the exact path and that no directory was planted there.
func TestVolumeMultiRestoreScriptFileTargetRealUnpack(t *testing.T) {
	skipUnlessPOSIXPaths(t)
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh in this environment")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar in this environment")
	}

	cases := []struct {
		name     string
		preExist bool
		hint     bool
	}{
		{"文件已存在（按现有文件判定）", true, false},
		{"文件缺失（按归档成员类型判定）", false, false},
		{"文件缺失（按记录提示判定）", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "conf", "app.toml")
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.preExist {
				if err := os.WriteFile(dest, []byte("old = true"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// 面板快照布局：manifest.json 在根，单文件卷作为普通文件成员。
			arch := filepath.Join(dir, "vbk.tar")
			raw := writeTestTar(t, map[string]string{
				"manifest.json": "{}",
				"volumes/vol_0": "new = true\n",
			})
			if err := os.WriteFile(arch, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			script := volumeMultiRestoreScript(arch, filepath.Join(dir, "safety"), true,
				[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml", DestIsFile: tc.hint}})
			out, err := exec.Command("sh", "-c", script).CombinedOutput()
			if err != nil {
				t.Fatalf("restore script failed: %v\n%s", err, out)
			}
			st, err := os.Stat(dest)
			if err != nil {
				t.Fatalf("restored file missing: %v", err)
			}
			if st.IsDir() {
				t.Fatalf("restore planted a directory at the file path")
			}
			got, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "new = true\n" {
				t.Errorf("file content = %q, want the archived bytes", got)
			}
			if tc.preExist {
				if _, err := os.Stat(filepath.Join(dir, "safety", "pre-restore-0.orig")); err != nil {
					t.Errorf("pre-restore copy of the file missing: %v", err)
				}
			}
		})
	}
}

// A file mount restored from a bare tar (upload-records path) must also write
// back to the file, and must refuse an archive holding several files.
func TestVolumeMultiRestoreScriptFileTargetBareTar(t *testing.T) {
	skipUnlessPOSIXPaths(t)
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh in this environment")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar in this environment")
	}

	dir := t.TempDir()
	dest := filepath.Join(dir, "conf", "app.toml")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(dir, "bare.tar")
	if err := os.WriteFile(arch, writeTestTar(t, map[string]string{"app.toml": "new = 1\n"}), 0o644); err != nil {
		t.Fatal(err)
	}
	// A flat archive (single root-level member) restores with Strip 0:
	// the scan only ever emits Strip > 0 for a single top-level
	// directory (see restoreStripComponents). GNU tar silently drops
	// members with fewer components than --strip-components (exit 0),
	// so Strip 1 here would delete the only member and the restore
	// would see 0 files.
	script := volumeMultiRestoreScript(arch, filepath.Join(dir, "safety"), true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml", Strip: 0, DestIsFile: true}})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("bare-tar file restore failed: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "new = 1\n" {
		t.Fatalf("restored bytes = %q, err = %v", got, err)
	}

	// A wrapper directory is the real Strip 1 case for a file target:
	// the scan strips one component only when the archive has exactly
	// one top-level directory.
	wrap := filepath.Join(dir, "wrap.tar")
	if err := os.WriteFile(wrap, writeTestTar(t, map[string]string{"conf/app.toml": "new = 1\n"}), 0o644); err != nil {
		t.Fatal(err)
	}
	script = volumeMultiRestoreScript(wrap, filepath.Join(dir, "safety"), true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml", Strip: 1, DestIsFile: true}})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("wrapped-tar file restore failed: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "new = 1\n" {
		t.Fatalf("restored bytes = %q, err = %v", got, err)
	}

	// Two files cannot become one file: the script must fail instead of
	// silently picking one.
	multi := filepath.Join(dir, "multi.tar")
	if err := os.WriteFile(multi, writeTestTar(t, map[string]string{"a.conf": "a", "b.conf": "b"}), 0o644); err != nil {
		t.Fatal(err)
	}
	script = volumeMultiRestoreScript(multi, filepath.Join(dir, "safety"), true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml", DestIsFile: true}})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err == nil {
		t.Fatalf("multi-file archive must be rejected for a file target, got:\n%s", out)
	}
}

// A missing source is checked before the symlink is created: tar's own error
// ("volumes/vol_0: File removed before we read it") names the staging entry,
// so the operator cannot tell which host path has to be fixed.
func TestVolumeMultiBackupScriptChecksSourceExists(t *testing.T) {
	script := volumeMultiBackupScript("/var/lib/watchman/apps/app_x/pkg_vbk_1", "/var/backups/x.tar.gz", "{}",
		[]VolumeItemArchive{{
			VolumeSpec: "/etc/app/app.toml:/app/app.toml",
			HostPath:   "/etc/app/app.toml",
		}})

	guard := `if [ ! -e '/etc/app/app.toml' ]; then echo '挂载源不存在: /etc/app/app.toml' >&2; exit 1; fi`
	if !strings.Contains(script, guard) {
		t.Fatalf("missing-source guard not emitted:\n%s", script)
	}
	if strings.Index(script, guard) > strings.Index(script, "ln -s '/etc/app/app.toml'") {
		t.Errorf("guard must run before the symlink is created:\n%s", script)
	}
}

// The restore plan can carry no kind at all (the probe that classifies a bind
// source failed at backup time, or the archive was uploaded). A bare tar that
// holds exactly one member, no directory member, and whose basename equals the
// target's can only be that single file — treat it as one instead of mkdir-ing
// the file's path.
func TestVolumeMultiRestoreScriptInfersFileKindFromBareTar(t *testing.T) {
	skipUnlessPOSIXPaths(t)
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh in this environment")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar in this environment")
	}

	dir := t.TempDir()
	dest := filepath.Join(dir, "conf", "app.toml")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	arch := filepath.Join(dir, "bare.tar")
	if err := os.WriteFile(arch, writeTestTar(t, map[string]string{"app.toml": "new = 1\n"}), 0o644); err != nil {
		t.Fatal(err)
	}
	// No DestIsFile hint: exactly the "kind was never probed" shape.
	script := volumeMultiRestoreScript(arch, filepath.Join(dir, "safety"), true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml"}})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("inferred file restore failed: %v\n%s", err, out)
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("restored file missing: %v", err)
	}
	if st.IsDir() {
		t.Fatalf("restore planted a directory at the file path")
	}
	if got, _ := os.ReadFile(dest); string(got) != "new = 1\n" {
		t.Errorf("restored bytes = %q", got)
	}
}

// The inference must not fire when the archive carries a directory member: a
// real directory volume can hold exactly one file too, and flipping it to a
// file would rm -rf the directory and put a file in its place.
func TestVolumeMultiRestoreScriptKeepsDirWithDirMember(t *testing.T) {
	skipUnlessPOSIXPaths(t)
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh in this environment")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("no tar in this environment")
	}

	dir := t.TempDir()
	dest := filepath.Join(dir, "conf", "app.toml")
	arch := filepath.Join(dir, "wrapped.tar")
	if err := os.WriteFile(arch, writeTarWithDirEntry(t, "app.toml", "new = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := volumeMultiRestoreScript(arch, filepath.Join(dir, "safety"), true,
		[]RestoreTarget{{Index: 0, DestDir: dest, Spec: dest + ":/app/app.toml"}})
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("dir restore failed: %v\n%s", err, out)
	}
	st, err := os.Stat(dest)
	if err != nil || !st.IsDir() {
		t.Fatalf("a tar with a directory member must restore into a directory, stat=%v err=%v", st, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "app.toml")); err != nil {
		t.Errorf("file not unpacked inside the directory: %v", err)
	}
}

// writeTarWithDirEntry builds a tar that lists a directory member before a
// file whose basename matches a typical single-file target.
func writeTarWithDirEntry(t *testing.T, file, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
