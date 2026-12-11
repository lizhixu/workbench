package network

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

func newTestHandlers(t *testing.T) *Handlers {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	store, err := NewStore(dir, log)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	return NewHandlers(store, nil, nil)
}

func newTestHandlersWithHost(t *testing.T) (*Handlers, *rpc.Hub, string) {
	t.Helper()
	h := newTestHandlers(t)
	h.reg = rpc.NewRegistry("", slog.Default())
	token := h.reg.IssueEnrollToken()
	hub, resp, err := h.reg.Register(context.Background(), &agentpb.RegisterRequest{
		EnrollToken: token,
		Hostname:    "host-1",
	}, "")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	hub.MockConnectForTest()
	return h, hub, resp.GetAgentId()
}

// TestBuildJoinArgsQuotesInjection: user-controlled join parameters must be
// shell-quoted — an unquoted --hostname='x; rm -rf / #' would execute
// arbitrary commands on the remote host under a benign "join" audit record.
func TestBuildJoinArgsQuotesInjection(t *testing.T) {
	args := buildJoinArgs("bash", "tskey-auth-abc123", "https://hs.example.com", true,
		"10.0.0.0/8; evil", false, "web; rm -rf / #", false, NetfilterOn)
	cmd := strings.Join(args, " ")

	// Both hostile values must appear only inside single quotes.
	if !strings.Contains(cmd, "'web; rm -rf / #'") {
		t.Errorf("hostname not properly quoted: %q", cmd)
	}
	if !strings.Contains(cmd, "'10.0.0.0/8; evil'") {
		t.Errorf("advertise-routes not properly quoted: %q", cmd)
	}
	// After removing the quoted segments, no shell metacharacter may remain.
	rest := cmd
	for _, q := range []string{"'web; rm -rf / #'", "'10.0.0.0/8; evil'"} {
		rest = strings.Replace(rest, q, "", 1)
	}
	if strings.ContainsAny(rest, ";|&<>$`") {
		t.Fatalf("unquoted shell metacharacter remains: %q", rest)
	}
	// Values without special characters stay unquoted (byte-identical to before).
	for _, want := range []string{"--authkey=tskey-auth-abc123", "--login-server=https://hs.example.com"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("expected %q in %q", want, cmd)
		}
	}
	if !strings.Contains(cmd, "--accept-routes=true") || !strings.Contains(cmd, "--accept-dns=false") {
		t.Errorf("expected route/dns flags in %q", cmd)
	}
}

// TestValidateServerURL: shape checks for the login-server address.
// Reachability is probeControlPlane's job; this only rejects values
// that can never be a Headscale address.
func TestValidateServerURL(t *testing.T) {
	valid := []string{
		"",
		"http://198.51.100.20:18090",
		"https://headscale.example.com",
		"http://headscale.example.com:8080",
		"http://[::1]:18090",
		"http://198.51.100.20:18090/",
	}
	for _, u := range valid {
		if err := validateServerURL(u); err != nil {
			t.Errorf("validateServerURL(%q) = %v, want nil", u, err)
		}
	}
	invalid := []string{
		"198.51.100.20:18090",          // no scheme
		"ftp://headscale.example.com",  // wrong scheme
		"http://",                      // no host
		"http://user:pass@example.com", // userinfo
		"http://example.com/headscale", // path
		"http://example.com/?x=1",      // query
		"http://example.com:0",         // port out of range
		"http://example.com:70000",     // port out of range
		"http://::1",                   // bare IPv6 literal
	}
	for _, u := range invalid {
		if err := validateServerURL(u); err == nil {
			t.Errorf("validateServerURL(%q) = nil, want error", u)
		}
	}
}

// TestProbeControlPlane: TCP proves something listens; the Headscale
// fingerprint comes from the anonymous /key (with the capability version a
// real client sends) or /health endpoints.
func TestProbeControlPlane(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// A Headscale-shaped server: /key answers 200.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("test-public-key"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer hs.Close()
	h := probeControlPlane(ctx, hs.URL)
	if !h.Reachable || !h.IsHeadscale {
		t.Errorf("headscale server: reachable=%v is_headscale=%v, want both true (%+v)", h.Reachable, h.IsHeadscale, h)
	}
	if h.LatencyMs < 0 {
		t.Errorf("latency must be >= 0, got %d", h.LatencyMs)
	}

	// A real Headscale rejects a bare GET /key with 400 ("requested version
	// not supported") and only answers when the capability version is in the
	// query. Probing without it used to label every live Headscale as
	// "reachable, not a Headscale"; the probe must therefore carry ?v=.
	strict := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			if r.URL.Query().Get("v") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"publicKey":"abc"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer strict.Close()
	h = probeControlPlane(ctx, strict.URL)
	if !h.Reachable || !h.IsHeadscale {
		t.Errorf("strict headscale (400 on bare /key): reachable=%v is_headscale=%v, want both true (%+v)", h.Reachable, h.IsHeadscale, h)
	}

	// Headscale builds that reject our capability version still answer the
	// unauthenticated /health liveness endpoint with Headscale JSON.
	healthOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"databaseConnectivity":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer healthOnly.Close()
	h = probeControlPlane(ctx, healthOnly.URL)
	if !h.Reachable || !h.IsHeadscale {
		t.Errorf("health-only headscale: reachable=%v is_headscale=%v, want both true (%+v)", h.Reachable, h.IsHeadscale, h)
	}

	// Generic web services returning 200 "ok" or {"status":"ok"} on /health
	// must NOT be misidentified as Headscale.
	genericHealth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer genericHealth.Close()
	h = probeControlPlane(ctx, genericHealth.URL)
	if !h.Reachable || h.IsHeadscale {
		t.Errorf("generic /health server: reachable=%v is_headscale=%v, want true/false (%+v)", h.Reachable, h.IsHeadscale, h)
	}

	// Something else listens but answers neither endpoint: reachable, not a Headscale.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer other.Close()
	h = probeControlPlane(ctx, other.URL)
	if !h.Reachable || h.IsHeadscale {
		t.Errorf("non-headscale server: reachable=%v is_headscale=%v, want true/false (%+v)", h.Reachable, h.IsHeadscale, h)
	}

	// Nothing listens: unreachable with an actionable reason.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	h = probeControlPlane(ctx, closedURL)
	if h.Reachable {
		t.Errorf("closed port: reachable=true, want false (%+v)", h)
	}
	if h.Error == "" {
		t.Errorf("closed port: error must explain the failure")
	}

	// Garbage address: unreachable, never panics.
	h = probeControlPlane(ctx, "http://")
	if h.Reachable {
		t.Errorf("garbage URL: reachable=true, want false (%+v)", h)
	}
}

// TestUpdateConfigRejectsUnreachableControlPlane: saving a dead
// login-server address must fail fast with a machine-readable code,
// and the stored config must stay untouched. A forced save is the
// explicit escape hatch for operators who know better.
func TestUpdateConfigRejectsUnreachableControlPlane(t *testing.T) {
	h := newTestHandlers(t)

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/network/config", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.updateConfig(c)
		return w
	}

	dead := `{"control_plane":"headscale","server_url":"http://127.0.0.1:1","auth_key":"","accept_routes":true}`
	w := put(dead)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unreachable URL: status = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	var resp struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Code != "control_plane_unreachable" {
		t.Errorf("code = %q, want control_plane_unreachable", resp.Code)
	}
	if got := h.store.GetConfig().ServerURL; got != "" {
		t.Errorf("rejected save must not persist, stored server_url = %q", got)
	}

	// Force-save bypasses the probe and persists.
	w = put(`{"control_plane":"headscale","server_url":"http://127.0.0.1:1","auth_key":"","accept_routes":true,"force":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("force save: status = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if got := h.store.GetConfig().ServerURL; got != "http://127.0.0.1:1" {
		t.Errorf("force save must persist, stored server_url = %q", got)
	}

	// A malformed address is rejected even with force: the probe is
	// bypassable, the shape check is not.
	w = put(`{"control_plane":"headscale","server_url":"http://example.com/headscale","auth_key":"","force":true}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed URL with force: status = %d, want 400", w.Code)
	}
}

// TestUpdateConfigFlagsNodesOnServerURLChange: when the login-server
// address changes, online nodes keep dialing the old control plane
// until they re-join — the list must surface that drift instead of
// silently leaving them behind.
func TestUpdateConfigFlagsNodesOnServerURLChange(t *testing.T) {
	h := newTestHandlers(t)

	// Live Headscale-shaped server so the save-time probe passes.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer hs.Close()

	oldURL := "http://198.51.100.20:18090"
	if err := h.store.UpdateConfig(NetworkConfig{ControlPlane: "headscale", ServerURL: oldURL}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetNodeStatus(NodeStatus{
		HostID: "h1", Installed: true, Online: true, IP: "100.64.0.5", ServerURL: oldURL,
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetNodeStatus(NodeStatus{
		HostID: "h2", Installed: true, Online: false, IP: "",
	}); err != nil {
		t.Fatal(err)
	}

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/network/config", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.updateConfig(c)
		return w
	}

	// Same address again: nothing is flagged.
	w := put(`{"control_plane":"headscale","server_url":"` + oldURL + `","auth_key":"","accept_routes":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("same-URL save: status = %d, body = %s", w.Code, w.Body.String())
	}
	if st, _ := h.store.GetNodeStatus("h1"); st.NeedsRejoin {
		t.Errorf("unchanged address must not flag nodes")
	}

	// Address changes: the online node is flagged, the offline one is not.
	w = put(`{"control_plane":"headscale","server_url":"` + hs.URL + `","auth_key":"","accept_routes":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("changed-URL save: status = %d, body = %s", w.Code, w.Body.String())
	}
	if st, _ := h.store.GetNodeStatus("h1"); !st.NeedsRejoin {
		t.Errorf("online node must be flagged needs_rejoin after address change")
	}
	if st, _ := h.store.GetNodeStatus("h2"); st.NeedsRejoin {
		t.Errorf("offline node must not be flagged")
	}
}

// TestJoinFailureHint: a join that died fetching the control key must
// say the control plane may be down, not just repeat tailscale's text.
func TestJoinFailureHint(t *testing.T) {
	cases := []struct {
		detail string
		want   bool
	}{
		{"fetching control key: connection timed out", true},
		{"error: control key expired", true},
		{"dial tcp 203.0.113.10:18090: connection refused", true},
		{"tailscale up failed: already logged in", false},
		{"", false},
	}
	for _, tc := range cases {
		got := joinFailureHint(tc.detail) != ""
		if got != tc.want {
			t.Errorf("joinFailureHint(%q) hinted=%v, want %v", tc.detail, got, tc.want)
		}
	}
}

// TestBuildJoinArgsResetOptIn: --reset must never appear unless explicitly requested.
func TestBuildJoinArgsResetOptIn(t *testing.T) {
	plain := strings.Join(buildJoinArgs("bash", "k", "", true, "", false, "", false, NetfilterOn), " ")
	if strings.Contains(plain, "--reset") {
		t.Errorf("--reset must not be present unless explicitly requested: %q", plain)
	}
	withReset := strings.Join(buildJoinArgs("bash", "k", "", true, "", false, "", true, NetfilterOn), " ")
	if !strings.Contains(withReset, "--reset") {
		t.Errorf("--reset missing when requested: %q", withReset)
	}
}

func TestShellQuoteArg(t *testing.T) {
	if got := shellQuoteArg("bash", "plain-host"); got != "plain-host" {
		t.Errorf("plain value must stay unquoted, got %q", got)
	}
	if got := shellQuoteArg("bash", "o'clock"); got != "'o'\\''clock'" {
		t.Errorf("posix quoting wrong: %q", got)
	}
	// PowerShell single-quoted strings escape a quote by doubling it.
	if got := shellQuoteArg("powershell", "o'clock"); got != "'o''clock'" {
		t.Errorf("powershell quoting wrong: %q", got)
	}
	if got := shellQuoteArg("powershell", "a; b"); got != "'a; b'" {
		t.Errorf("powershell quoting wrong: %q", got)
	}
	if got := shellQuoteArg("powershell", "o\u2019clock"); got != "'o''clock'" {
		t.Errorf("powershell smart quote normalization wrong: %q", got)
	}
	if got := shellQuoteArg("powershell", "a\r\nb\x00"); got != "ab" {
		t.Errorf("powershell control characters must be stripped: %q", got)
	}
	if got := shellQuoteArg("bash", "a\rb"); got != "'a\rb'" {
		t.Errorf("posix CR must trigger quoting: %q", got)
	}
}

func TestJoinNodeRejectsControlCharacters(t *testing.T) {
	h, _, hostID := newTestHandlersWithHost(t)
	for _, body := range []string{
		`{"auth_key":"k\ninject"}`,
		`{"auth_key":"k","server_url":"https://hs.example.com\r\nx"}`,
		`{"auth_key":"k","advertise_routes":"10.0.0.0/8\nx"}`,
		`{"auth_key":"k","hostname":"node\u0000x"}`,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/network/nodes/"+hostID+"/join", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "id", Value: hostID}}
		h.joinNode(c)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, w.Code)
		}
	}
}

func TestPingNodeRejectsControlCharacters(t *testing.T) {
	h, _, hostID := newTestHandlersWithHost(t)
	for _, body := range []string{
		`{"target":"node\r\nx"}`,
		`{"target":"node\u0000x"}`,
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/network/nodes/"+hostID+"/ping", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "id", Value: hostID}}
		h.pingNode(c)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %q: status = %d, want 400", body, w.Code)
		}
	}
}

func TestRunJoinTaskPersistsNetfilterWarningBeforeExecFailure(t *testing.T) {
	h, hub, hostID := newTestHandlersWithHost(t)
	task, ok := h.tasks.Start(hostID, TaskKindJoin)
	if !ok {
		t.Fatal("Start failed")
	}
	done := make(chan struct{})
	go func() {
		h.runJoinTask(task, hub, joinTaskParams{
			shell:         "bash",
			authKey:       "k",
			netfilterMode: NetfilterAuto,
		})
		close(done)
	}()

	probeMsg, ok := hub.RecvForTest(2 * time.Second)
	if !ok {
		t.Fatal("probe exec was not sent")
	}
	probe := probeMsg.GetExec()
	if probe == nil || !strings.Contains(probe.GetCommand(), "===RESOLV===") {
		t.Fatalf("first exec is not the CGNAT probe: %+v", probeMsg)
	}
	hub.DispatchRespForTest(probe.GetExecId(), &agentpb.AgentMessage{
		Payload: &agentpb.AgentMessage_ExecResult{
			ExecResult: &agentpb.ExecResult{ExitCode: 127},
		},
	})

	joinMsg, ok := hub.RecvForTest(2 * time.Second)
	if !ok {
		t.Fatal("tailscale up exec was not sent")
	}
	joinExec := joinMsg.GetExec()
	if joinExec == nil || !strings.Contains(joinExec.GetCommand(), "tailscale up") {
		t.Fatalf("second exec is not tailscale up: %+v", joinMsg)
	}
	got, _ := h.tasks.Get(task.ID)
	if !strings.Contains(got.Warning, "CGNAT 探测失败") {
		t.Fatalf("probe warning was not persisted before tailscale up: %q", got.Warning)
	}

	hub.DispatchRespForTest(joinExec.GetExecId(), nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runJoinTask did not finish")
	}
	got, _ = h.tasks.Get(task.ID)
	if got.Status != TaskFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if !strings.Contains(got.Warning, "CGNAT 探测失败") {
		t.Fatalf("probe warning lost after tailscale up failure: %q", got.Warning)
	}
}

// TestGetConfigMasksAuthKey: the enrollment credential must never be echoed
// back — this endpoint is reachable by any authenticated user, including
// read-only viewers.
func TestGetConfigMasksAuthKey(t *testing.T) {
	h := newTestHandlers(t)
	if err := h.store.UpdateConfig(NetworkConfig{
		ControlPlane: "headscale",
		ServerURL:    "https://hs.example.com",
		AuthKey:      "tskey-auth-SUPERSECRET",
	}); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/network/config", nil)
	h.getConfig(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if key, _ := resp.Data["auth_key"].(string); key != "" {
		t.Errorf("auth_key leaked in GET response: %q", key)
	}
	if set, _ := resp.Data["auth_key_set"].(bool); !set {
		t.Errorf("auth_key_set should be true, got %v", resp.Data["auth_key_set"])
	}
	if resp.Data["server_url"] != "https://hs.example.com" {
		t.Errorf("non-secret fields must stay visible: %v", resp.Data)
	}
}

// TestUpdateConfigKeepsKeyWhenEmpty: since GET never reveals the key, the
// frontend resubmits "" when the operator didn't change it — that must not
// wipe the stored credential.
func TestUpdateConfigKeepsKeyWhenEmpty(t *testing.T) {
	h := newTestHandlers(t)
	if err := h.store.UpdateConfig(NetworkConfig{ControlPlane: "headscale", AuthKey: "tskey-auth-ORIGINAL"}); err != nil {
		t.Fatal(err)
	}

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/network/config", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.updateConfig(c)
		return w
	}

	w := put(`{"control_plane":"headscale","server_url":"https://hs.example.com","auth_key":"","accept_routes":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if got := h.store.GetConfig().AuthKey; got != "tskey-auth-ORIGINAL" {
		t.Errorf("stored key was wiped/changed: %q", got)
	}
	// Response must be masked too.
	var resp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if key, _ := resp.Data["auth_key"].(string); key != "" {
		t.Errorf("auth_key leaked in PUT response: %q", key)
	}

	// A non-empty value rotates the key.
	w2 := put(`{"control_plane":"headscale","auth_key":"tskey-auth-NEW"}`)
	if w2.Code != http.StatusOK {
		t.Fatalf("status = %d", w2.Code)
	}
	if got := h.store.GetConfig().AuthKey; got != "tskey-auth-NEW" {
		t.Errorf("key rotation failed, got %q", got)
	}
}

// TestBuildInstallCommandAlpine: the Alpine (sh) install path must precheck
// the community repo (tailscale is not in main) and must start the OpenRC
// service with `start` first — a bare `restart` on a never-started service
// has unreliable exit codes and used to report failure on success.
func TestBuildInstallCommandAlpine(t *testing.T) {
	cmd := buildInstallCommand("sh")
	for _, want := range []string{
		"setup-apkrepos",
		"community",
		"/etc/apk/repositories",
		"rc-service tailscale start",
		"apk add tailscale",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("alpine install command missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "; rc-service tailscale restart") {
		t.Errorf("alpine install must not use a bare restart as the terminal action:\n%s", cmd)
	}
}

// TestBuildInstallCommandOtherShells: the non-Windows paths are unchanged and
// PowerShell no longer points at the nonexistent `tailscale-setup-latest.msi`.
func TestBuildInstallCommandOtherShells(t *testing.T) {
	if cmd := buildInstallCommand("powershell"); strings.Contains(cmd, "tailscale-setup-latest.msi") {
		t.Errorf("powershell install must not use the dead latest MSI URL:\n%s", cmd)
	}
	if cmd := buildInstallCommand("bash"); !strings.Contains(cmd, "tailscale.com/install.sh") {
		t.Errorf("bash install command changed unexpectedly:\n%s", cmd)
	}
	// Unknown shells fall back to the systemd path.
	if cmd := buildInstallCommand("cmd"); !strings.Contains(cmd, "systemctl") {
		t.Errorf("default install command changed unexpectedly:\n%s", cmd)
	}
}

// TestBuildInstallCommandWindows: the installer must resolve the current MSI
// from Tailscale's stable metadata for the host architecture, fail loudly on a
// failed download or msiexec, clean up the temp file, and only then ensure the
// service is running.
func TestBuildInstallCommandWindows(t *testing.T) {
	cmd := buildInstallCommand("powershell")
	for _, want := range []string{
		"$ErrorActionPreference = 'Stop'",
		"$ProgressPreference = 'SilentlyContinue'",
		"https://pkgs.tailscale.com/stable/?mode=json",
		"Invoke-RestMethod -UseBasicParsing",
		"$env:PROCESSOR_ARCHITEW6432",
		"$env:PROCESSOR_ARCHITECTURE",
		"[Environment]::Is64BitOperatingSystem",
		"'arm64'",
		"'amd64'",
		"'x86'",
		"$meta.MSIs.$arch",
		"Join-Path $env:TEMP $pkg",
		"https://pkgs.tailscale.com/stable/$pkg",
		"msiexec.exe",
		"-PassThru",
		"$p.ExitCode -ne 0 -and $p.ExitCode -ne 3010",
		"Remove-Item -LiteralPath $msi -Force",
		"Get-Service -Name 'Tailscale'",
		"Start-Service -Name 'Tailscale'",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("windows install command missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "tailscale-setup-latest.msi") {
		t.Errorf("windows install must not use the dead latest MSI URL:\n%s", cmd)
	}
}

// TestWrapWindowsTailscalePath: only PowerShell `tailscale ...` commands get
// the PATH refresh; everything else must pass through byte-for-byte.
func TestWrapWindowsTailscalePath(t *testing.T) {
	const prefix = `$tsDir = Join-Path $env:ProgramFiles 'Tailscale'; if (Test-Path $tsDir) { $env:Path = "$tsDir;$env:Path" }; `

	for _, cmd := range []string{
		"tailscale version",
		"tailscale status --json",
		"tailscale up --authkey=tskey-auth-x",
		"tailscale ip -4",
		"tailscale ping --until-direct=false -c 3 100.64.0.2",
		"tailscale down",
		"tailscale logout",
	} {
		if got := wrapWindowsTailscalePath("powershell", cmd); got != prefix+cmd {
			t.Errorf("powershell %q\n got: %q\nwant: %q", cmd, got, prefix+cmd)
		}
	}

	for _, tc := range []struct{ shell, cmd string }{
		{"powershell", "Get-Service -Name 'Tailscale'"},
		{"powershell", "tailscaled --version"},
		{"bash", "tailscale version"},
		{"sh", "tailscale status --json"},
	} {
		if got := wrapWindowsTailscalePath(tc.shell, tc.cmd); got != tc.cmd {
			t.Errorf("%s %q must pass through unchanged, got %q", tc.shell, tc.cmd, got)
		}
	}
}
