package install

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestFindAgentBinary(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "watchman-install-test-*")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Case 1: Binary not present
	_, err = FindAgentBinary(tmpDir, "linux", "amd64")
	if err == nil {
		// If running in repository with bin/watchman-agent present, it might find repo fallback, which is okay.
		t.Logf("FindAgentBinary found fallback binary")
	}

	// Case 2: Specific custom binary in binDir
	customBin := filepath.Join(tmpDir, "watchman-agent-linux-arm64")
	if err := os.WriteFile(customBin, []byte("fake-arm64-binary"), 0755); err != nil {
		t.Fatalf("write custom bin: %v", err)
	}

	found, err := FindAgentBinary(tmpDir, "linux", "arm64")
	if err != nil {
		t.Fatalf("expected to find arm64 binary: %v", err)
	}
	if found != customBin {
		t.Errorf("expected %s, got %s", customBin, found)
	}

	// Case 3: Windows binary in binDir
	winBin := filepath.Join(tmpDir, "watchman-agent-windows-amd64.exe")
	if err := os.WriteFile(winBin, []byte("fake-win-binary"), 0755); err != nil {
		t.Fatalf("write win bin: %v", err)
	}

	foundWin, err := FindAgentBinary(tmpDir, "windows", "amd64")
	if err != nil {
		t.Fatalf("expected to find windows binary: %v", err)
	}
	if foundWin != winBin {
		t.Errorf("expected %s, got %s", winBin, foundWin)
	}

	// Case 4: Windows ARM64 binary in binDir
	winArm64Bin := filepath.Join(tmpDir, "watchman-agent-windows-arm64.exe")
	if err := os.WriteFile(winArm64Bin, []byte("fake-win-arm64-binary"), 0755); err != nil {
		t.Fatalf("write win arm64 bin: %v", err)
	}

	foundWinArm64, err := FindAgentBinary(tmpDir, "windows", "arm64")
	if err != nil {
		t.Fatalf("expected to find windows/arm64 binary: %v", err)
	}
	if foundWinArm64 != winArm64Bin {
		t.Errorf("expected %s, got %s", winArm64Bin, foundWinArm64)
	}

	// Test AgentBinarySha256
	sha, err := AgentBinarySha256(tmpDir, "linux", "arm64")
	if err != nil {
		t.Fatalf("AgentBinarySha256 error: %v", err)
	}
	if len(sha) != 64 {
		t.Errorf("expected 64 hex characters, got %s", sha)
	}
}

func TestAgentBinary_RejectsCorruptFile(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tmpDir := t.TempDir()

	// Place a corrupt 100-byte agent file
	corruptAgent := filepath.Join(tmpDir, "watchman-agent-linux-arm64")
	if err := os.WriteFile(corruptAgent, []byte("this is corrupted text data"), 0755); err != nil {
		t.Fatalf("write file: %v", err)
	}

	h := NewHandler(nil, tmpDir)
	engine := gin.New()
	h.RegisterRoutes(engine)

	req := httptest.NewRequest("GET", "/api/v1/agent/binary?os=linux&arch=arm64", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)

	// Since the file is corrupt, ValidateFormat should fail and reject serving it
	if w.Code == http.StatusOK {
		t.Fatalf("expected error for corrupted agent binary, got HTTP 200")
	}
}

func TestInstallScriptIgnoresForwardedProto(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, "")
	engine := gin.New()
	h.RegisterRoutes(engine)

	// Forged header + plaintext request: the script must still use http,
	// because the panel is the outermost service and the header is never
	// trusted. An https script here would make agents try to download
	// from a TLS endpoint the panel does not serve.
	req := httptest.NewRequest("GET", "http://10.0.0.5:18789/install?token=test-token-123", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("install script: got status %d, want 200", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, `WATCHMAN_SERVER="http://10.0.0.5:18789"`) {
		t.Fatalf("forwarded https: script does not contain http server URL")
	}
	if body := w.Body.String(); strings.Contains(body, `WATCHMAN_SERVER="https://10.0.0.5:18789"`) {
		t.Fatalf("forwarded https: script must not contain https server URL")
	}

	// Direct TLS still yields https.
	req = httptest.NewRequest("GET", "http://10.0.0.5:18789/install?token=test-token-123", nil)
	req.TLS = &tls.ConnectionState{}
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("direct TLS install script: got status %d, want 200", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, `WATCHMAN_SERVER="https://10.0.0.5:18789"`) {
		t.Fatalf("direct TLS: script does not contain https server URL")
	}
}

func TestResolveGRPCHost(t *testing.T) {
	cases := []struct{ serverURL, override, want string }{
		{"https://www.wx1.us.ci", "", "www.wx1.us.ci:9090"},
		{"http://10.0.0.5:18789", "", "10.0.0.5:9090"},
		{"https://www.wx1.us.ci", "198.51.100.20", "198.51.100.20:9090"},
		{"https://www.wx1.us.ci", "198.51.100.20:9090", "198.51.100.20:9090"},
		{"https://www.wx1.us.ci", "direct.example.com:19090", "direct.example.com:19090"},
		{"https://www.wx1.us.ci", "  198.51.100.20  ", "198.51.100.20:9090"},
		{"https://www.wx1.us.ci", "[::1]:9090", "[::1]:9090"},
	}
	for _, tc := range cases {
		if got := resolveGRPCHost(tc.serverURL, tc.override); got != tc.want {
			t.Errorf("resolveGRPCHost(%q, %q) = %q, want %q", tc.serverURL, tc.override, got, tc.want)
		}
	}
}

func TestInstallScriptUsesGRPCHostOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, "")
	h.GRPCHostOverride = func() string { return "198.51.100.20" }
	engine := gin.New()
	h.RegisterRoutes(engine)

	for _, osType := range []string{"linux", "windows"} {
		req := httptest.NewRequest("GET", "http://www.wx1.us.ci/install?os_type="+osType+"&token=test-token-123", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s install script: got status %d, want 200", osType, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, "198.51.100.20:9090") {
			t.Fatalf("%s install script does not use the grpc override", osType)
		}
		if strings.Contains(body, "www.wx1.us.ci:9090") {
			t.Fatalf("%s install script still derives grpc from the proxied panel domain", osType)
		}
		// The script must fail loudly at install time when the control
		// plane is unreachable, instead of leaving a retrying agent.
		if !strings.Contains(body, "cannot reach control plane") {
			t.Fatalf("%s install script lacks the connectivity pre-check", osType)
		}
		if osType == "linux" && !strings.Contains(body, `GRPC_PROBE_HOST="${WATCHMAN_GRPC%:*}"`) {
			t.Fatalf("linux install script probe host split is malformed (%% escaping)")
		}
		if osType == "linux" && !strings.Contains(body, "LimitNOFILE=65536") {
			t.Fatalf("linux install script systemd unit must set explicit LimitNOFILE")
		}
	}

	// Without an override the script keeps deriving from the panel URL.
	h.GRPCHostOverride = nil
	req := httptest.NewRequest("GET", "http://10.0.0.5:18789/install?token=test-token-123", nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("install script: got status %d, want 200", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, `WATCHMAN_GRPC="10.0.0.5:9090"`) {
		t.Fatalf("install script without override does not derive grpc from the panel URL")
	}
}

func TestInstallScriptValidatesParameters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, "")
	engine := gin.New()
	h.RegisterRoutes(engine)

	bad := []string{
		"/install?token=bad$token",
		"/install?token=ok&server=" + url.QueryEscape("http://example.com/$(id)"),
		"/install?token=ok&server=" + url.QueryEscape("http://example.com/\nid"),
		"/install?token=ok&server=" + url.QueryEscape(`http://example.com/"`),
		"/install?token=ok&server=" + url.QueryEscape("ftp://example.com"),
		"/install?token=ok&server=" + url.QueryEscape("http://example.com/a|b"),
		"/install?token=ok&server=" + url.QueryEscape("http://example.com:"),
		"/install?token=ok&server=" + url.QueryEscape("http://example.com:70000"),
	}
	for _, target := range bad {
		req := httptest.NewRequest("GET", target, nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, w.Code)
		}
	}

	req := httptest.NewRequest("GET", "/install?token=tok.en_1-2&server="+url.QueryEscape("https://panel.example.com:8443"), nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid parameters: status = %d, want 200", w.Code)
	}
}

func TestInstallScriptValidatesGRPCHostOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, "")
	engine := gin.New()
	h.RegisterRoutes(engine)

	for _, tc := range []struct {
		override string
		want     int
	}{
		{"198.51.100.20:9090", http.StatusOK},
		{"grpc.example.com", http.StatusOK},
		{"[::1]:9090", http.StatusOK},
		{"bad host", http.StatusBadRequest},
		{"host\r\ninject", http.StatusBadRequest},
		{"'evil'", http.StatusBadRequest},
		{"example.com:70000", http.StatusBadRequest},
		{"example.com:", http.StatusBadRequest},
		{"::1", http.StatusBadRequest},
	} {
		h.GRPCHostOverride = func() string { return tc.override }
		req := httptest.NewRequest("GET", "/install?token=ok", nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("grpc override %q: status = %d, want %d", tc.override, w.Code, tc.want)
		}
	}
}

func TestInstallScriptRejectsNonHexUpgradePubKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, "")
	h.UpgradePubKey = "not-hex"
	engine := gin.New()
	h.RegisterRoutes(engine)

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest("GET", "/install?token=ok", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-hex pubkey: status = %d, want 400", w.Code)
	}

	h.UpgradePubKey = "deadBEEF"
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest("GET", "/install?token=ok", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("hex pubkey: status = %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), "-upgrade-pubkey deadBEEF") {
		t.Fatal("linux script missing upgrade pubkey")
	}
}

func TestInstallCmdForOS_NoCaretEscape(t *testing.T) {
	cases := []struct {
		serverURL string
		osType    string
		token     string
		want      string
	}{
		{
			serverURL: "https://www.wx1.us.ci",
			osType:    "windows",
			token:     "tok123",
			want:      "irm 'https://www.wx1.us.ci/install?os_type=windows&token=tok123' | iex",
		},
		{
			serverURL: "https://www.wx1.us.ci",
			osType:    "windows",
			token:     "",
			want:      "irm 'https://www.wx1.us.ci/install?os_type=windows&token=<TOKEN>' | iex",
		},
		{
			serverURL: "http://10.0.0.5:18789",
			osType:    "linux",
			token:     "tok123",
			want:      "curl -kfsSL 'http://10.0.0.5:18789/install?token=tok123' | sudo bash",
		},
	}
	for _, tc := range cases {
		got := InstallCmdForOS(tc.serverURL, tc.osType, tc.token)
		if got != tc.want {
			t.Errorf("InstallCmdForOS(%q, %q, %q) = %q, want %q", tc.serverURL, tc.osType, tc.token, got, tc.want)
		}
		if strings.Contains(got, "^&") {
			t.Errorf("InstallCmdForOS output must not contain cmd ^& escape: %q", got)
		}
	}

	script := windowsInstallScript("https://www.wx1.us.ci", "tok123", "", "")
	if strings.Contains(script, "^&") {
		t.Fatalf("windowsInstallScript header comments must not contain ^&")
	}
	if !strings.Contains(script, "#   Install:   irm 'https://www.wx1.us.ci/install?os_type=windows&token=tok123' | iex") {
		t.Fatalf("windowsInstallScript missing single-quoted Install comment")
	}
	if !strings.Contains(script, `irm 'https://www.wx1.us.ci/install?os_type=windows&token=tok123' -OutFile $f`) {
		t.Fatalf("windowsInstallScript missing single-quoted Uninstall command")
	}
}

func TestWindowsInstallScript_WatchdogSelfRelaunch(t *testing.T) {
	script := windowsInstallScript("http://10.0.0.5:18789", "tok123", "pubkeyhex", "")

	// A stray backtick before $ escapes the variable in PowerShell and breaks
	// the whole watchdog script at parse time (Go strings need no $ escaping,
	// so a "`$" in the generated script can only come from a bad template).
	// The existing substring checks below pass even with the bug, so this
	// assertion is the only guard that the watchdog body is valid PowerShell.
	if strings.Contains(script, "`$") {
		t.Fatalf("generated script must not contain backtick-escaped $ (breaks PowerShell parsing)")
	}
	if !strings.Contains(script, "while ($true)") {
		t.Errorf("watchdog body missing \"while ($true)\"")
	}
	if !strings.Contains(script, "$proc = Get-Process") {
		t.Errorf("watchdog body must assign the polled process to $proc")
	}

	// The scheduled task must launch the watchdog wrapper, not the agent
	// binary directly: the agent self-upgrade exits 0, which the Task
	// Scheduler treats as success and does not restart.
	if !strings.Contains(script, "watchman-agent-watchdog.ps1") {
		t.Fatalf("install script must write the watchdog wrapper")
	}
	if !strings.Contains(script, "New-ScheduledTaskAction -Execute \"powershell.exe\"") {
		t.Fatalf("scheduled task action must run powershell.exe (watchdog)")
	}
	if strings.Contains(script, "New-ScheduledTaskAction -Execute $WatchmanBin") {
		t.Fatalf("scheduled task must not launch the agent binary directly")
	}

	// Watchdog body must poll for the agent process and relaunch it when
	// missing, and carry the same enroll token / server / pubkey args.
	for _, want := range []string{
		"Get-Process -Name 'watchman-agent'",
		"Start-Process -FilePath",
		`-enroll "tok123"`,
		`-upgrade-pubkey "pubkeyhex"`,
		"C:\\ProgramData\\Watchman\\state.json",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("watchdog body missing %q", want)
		}
	}

	// Uninstall must stop the running task before unregistering it: a stop
	// after unregister cannot find the task and silently does nothing, so the
	// watchdog powershell.exe would survive the uninstall. The CIM kill is
	// the backstop for a watchdog whose task is already gone.
	if strings.Index(script, "Stop-ScheduledTask") > strings.Index(script, "Unregister-ScheduledTask") {
		t.Errorf("uninstall must Stop-ScheduledTask before Unregister-ScheduledTask")
	}
	if !strings.Contains(script, "Get-CimInstance Win32_Process") || !strings.Contains(script, "watchman-agent-watchdog") {
		t.Errorf("uninstall must kill the watchdog powershell process by command line")
	}

	// Reinstall / TLS 1.2 / ARM64 / short-token safety checks.
	for _, want := range []string{
		"[Net.SecurityProtocolType]::Tls12",
		"PROCESSOR_ARCHITECTURE -match 'ARM64'",
		"arch=$WatchmanArch",
		"if ($WatchmanToken.Length -gt 8)",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("windowsInstallScript missing %q", want)
		}
	}
	// Stop running agent/watchdog before Invoke-WebRequest overwrites the binary.
	stopIdx := strings.Index(script, `Get-Process -Name "watchman-agent" -ErrorAction SilentlyContinue | Stop-Process`)
	dlIdx := strings.Index(script, "Invoke-WebRequest -Uri \"$WatchmanServer/api/v1/agent/binary")
	if stopIdx == -1 || dlIdx == -1 || stopIdx > dlIdx {
		t.Errorf("windowsInstallScript must stop running watchman-agent before downloading new binary")
	}

	// Inside the -Uninstall block, the watchdog must be killed before the agent
	// process so the watchdog cannot relaunch the agent in the gap.
	uninstStart := strings.Index(script, "if ($Uninstall)")
	uninstEnd := strings.Index(script, "exit 0")
	if uninstStart == -1 || uninstEnd <= uninstStart {
		t.Fatalf("could not locate $Uninstall block")
	}
	uninstBlock := script[uninstStart:uninstEnd]
	wdKill := strings.Index(uninstBlock, "watchman-agent-watchdog")
	agKill := strings.Index(uninstBlock, `Get-Process -Name "watchman-agent"`)
	if wdKill == -1 || agKill == -1 || wdKill > agKill {
		t.Errorf("$Uninstall block must kill watchdog before stopping watchman-agent")
	}

	if got := strings.Count(script, "$_.ProcessId -ne $PID -and"); got != 2 {
		t.Errorf("both watchdog kill pipelines must exclude the current process, got %d guards", got)
	}
	if !strings.Contains(uninstBlock, "Stop-Process -Force -ErrorAction SilentlyContinue") {
		t.Errorf("$Uninstall block Stop-Process must use -ErrorAction SilentlyContinue")
	}
	if !strings.Contains(script, "-ExecutionTimeLimit (New-TimeSpan -Seconds 0)") {
		t.Errorf("scheduled task must have no execution time limit")
	}
}

func TestWindowsInstallScriptSingleQuotedValues(t *testing.T) {
	script := windowsInstallScript("https://p.example", "to\u2019k\r\n", "", "")
	for _, want := range []string{
		"$WatchmanServer = 'https://p.example'",
		"$WatchmanGrpc   = 'p.example:9090'",
		"$WatchmanToken  = 'to''k'",
		`-enroll "to''k"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("windows script missing %q", want)
		}
	}
	if strings.Contains(script, "\r") || strings.Contains(script, "\u2019") {
		t.Fatalf("windows script retained CR or a smart single quote")
	}
}

func TestLinuxInstallScript_UninstallUsesExactProcessMatch(t *testing.T) {
	script := linuxInstallScript("https://panel.example.com", "tok123", "", "")
	if !strings.Contains(script, `pkill -x "watchman-agent"`) {
		t.Errorf("linuxInstallScript uninstall must use exact pkill -x \"watchman-agent\"")
	}
	if strings.Contains(script, `pkill -f "watchman-agent"`) {
		t.Errorf("linuxInstallScript uninstall must not use broad pkill -f \"watchman-agent\"")
	}
}
