package binval

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFileSha256(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "binval-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	filePath := filepath.Join(tmpDir, "test.bin")
	content := []byte("hello watchman binary verification")
	if err := os.WriteFile(filePath, content, 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	sum, err := FileSha256(filePath)
	if err != nil {
		t.Fatalf("FileSha256 error: %v", err)
	}
	if len(sum) != 64 {
		t.Errorf("expected 64 hex characters, got %s", sum)
	}
}

func TestValidateFormat_RejectsSmallFile(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "binval-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	filePath := filepath.Join(tmpDir, "tiny.bin")
	if err := os.WriteFile(filePath, []byte("short"), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	err = ValidateFormat(filePath, "linux", "amd64", 1024)
	if err == nil {
		t.Fatalf("expected error for small file, got nil")
	}
	if !strings.Contains(err.Error(), "低于安全下限") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestValidateFormat_RejectsNonExecutable(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "binval-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Create 2MB text file
	filePath := filepath.Join(tmpDir, "fake.bin")
	data := make([]byte, 2*1024*1024)
	copy(data, []byte("NOT_AN_ELF_OR_PE"))
	if err := os.WriteFile(filePath, data, 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	err = ValidateFormat(filePath, "linux", "amd64", 1024)
	if err == nil {
		t.Fatalf("expected error for fake linux binary, got nil")
	}
	if !strings.Contains(err.Error(), "合法的 Linux ELF") {
		t.Errorf("unexpected error message: %v", err)
	}

	err = ValidateFormat(filePath, "windows", "amd64", 1024)
	if err == nil {
		t.Fatalf("expected error for fake windows binary, got nil")
	}
	if !strings.Contains(err.Error(), "合法的 Windows PE") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestValidateFormat_SelfExecutable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skip("cannot resolve self executable")
	}

	// Should pass validation for host OS/arch with minSize=1
	err = ValidateFormat(exe, runtime.GOOS, runtime.GOARCH, 1)
	if err != nil {
		t.Errorf("self executable format validation failed: %v", err)
	}

	// Should fail if we ask for opposite arch or foreign OS
	wrongOS := "linux"
	if runtime.GOOS == "linux" {
		wrongOS = "windows"
	}
	err = ValidateFormat(exe, wrongOS, runtime.GOARCH, 1)
	if err == nil {
		t.Errorf("expected validation to fail for wrong OS %s, got nil", wrongOS)
	}
}

func TestSmokeTest_ForeignArchSkipped(t *testing.T) {
	ctx := context.Background()
	out, err := SmokeTest(ctx, "/path/does/not/matter", "linux", "arm64", "watchman")
	// If host is not linux/arm64, it should skip without error
	if runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		if err != nil {
			t.Errorf("expected skip for foreign arch, got error: %v", err)
		}
		if out != "" {
			t.Errorf("expected empty output for foreign arch, got %s", out)
		}
	}
}

// 升级与安装都先把新二进制落成无扩展名的暂存名（watchman-agent-new-<纳秒> /
// watchman-agent.exe.downloading），Windows 的 os/exec 会直接拒绝这种名字
// （"executable file not found in %PATH%"）。这里用测试二进制本身做样本，确认
// 暂存名能被真正执行：跳过扩展名之后，命令确实跑起来了（-version 不是测试
// 二进制的合法旗标，会回一行 flag 错误并以非零码退出），不再报找不到文件。
func TestSmokeTest_RunsWindowsStagingWithoutExtension(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only: 只有 Windows 的 os/exec 按扩展名解析可执行文件")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	staged := filepath.Join(t.TempDir(), "watchman-agent-new-1796314317853003600")
	if err := copyExecutable(self, staged); err != nil {
		t.Fatalf("copy test binary: %v", err)
	}

	out, err := SmokeTest(context.Background(), staged, runtime.GOOS, runtime.GOARCH, "")
	if _, serr := os.Stat(staged + ".exe"); !os.IsNotExist(serr) {
		t.Fatalf("试运行结束后临时 .exe 未清理: %v", serr)
	}
	if err == nil {
		return // 测试二进制恰好接受 -version 也不影响本用例的结论
	}
	if strings.Contains(err.Error(), "executable file not found") {
		t.Fatalf("暂存名仍无法执行: %v (输出: %s)", err, out)
	}
	if out == "" {
		t.Fatalf("暂存名没有真正执行（无任何输出）: %v", err)
	}
}
