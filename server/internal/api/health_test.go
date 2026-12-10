package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"watchman/server/internal/ai"
	"watchman/server/internal/auth"
	"watchman/server/internal/backup"
	"watchman/server/internal/network"
	"watchman/server/internal/panelsec"
	"watchman/server/internal/rpc"
	"watchman/server/internal/settings"

	"github.com/gin-gonic/gin"
)

type healthPayload struct {
	OK                 bool                  `json:"ok"`
	Agents             int                   `json:"agents"`
	OnlineAgents       int                   `json:"online_agents"`
	Version            string                `json:"version"`
	AgentLatestVersion string                `json:"agent_latest_version"`
	OS                 string                `json:"os"`
	Arch               string                `json:"arch"`
	StartedAt          string                `json:"started_at"`
	UptimeSeconds      int64                 `json:"uptime_seconds"`
	Services           []SystemServiceStatus `json:"services"`
}

func getHealth(t *testing.T, r *gin.Engine, token string) (*httptest.ResponseRecorder, healthPayload) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/system/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var payload healthPayload
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode health response: %v\nbody: %s", err, w.Body.String())
		}
	}
	return w, payload
}

func TestSystemHealthReportsRuntimeAndServices(t *testing.T) {
	r, authStore, _ := newTestRouter(t)
	startedAt := time.Now().Add(-90 * time.Second).UTC().Truncate(time.Second)
	SetRuntimeInfo(RuntimeInfo{
		HTTPAddr:  "127.0.0.1:18080",
		GRPCAddr:  ":9090",
		GRPCTLS:   true,
		StartedAt: startedAt,
	})
	t.Cleanup(func() { SetRuntimeInfo(RuntimeInfo{}) })

	token := tokenFor(t, authStore, "health_admin", auth.RoleAdmin)
	w, payload := getHealth(t, r, token)
	if w.Code != http.StatusOK {
		t.Fatalf("health status = %d, body: %s", w.Code, w.Body.String())
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw health response: %v", err)
	}
	for _, key := range []string{
		"ok", "agents", "online_agents", "version", "agent_latest_version",
		"os", "arch", "started_at", "uptime_seconds", "services",
	} {
		if _, ok := raw[key]; !ok {
			t.Errorf("health response missing backward-compatible field %q", key)
		}
	}
	if !payload.OK || payload.Version == "" || payload.OS == "" || payload.Arch == "" {
		t.Fatalf("unexpected health payload: %+v", payload)
	}
	if payload.StartedAt != startedAt.Format(time.RFC3339) {
		t.Errorf("started_at = %q, want %q", payload.StartedAt, startedAt.Format(time.RFC3339))
	}
	if payload.UptimeSeconds < 0 {
		t.Errorf("uptime_seconds = %d, want >= 0", payload.UptimeSeconds)
	}

	wantKeys := []string{
		"http", "agent_grpc", "operator_grpc", "metrics", "alert",
		"auto_healer", "cert_hub", "scheduler", "ai", "network",
	}
	if len(payload.Services) != len(wantKeys) {
		t.Fatalf("services length = %d, want %d: %+v", len(payload.Services), len(wantKeys), payload.Services)
	}
	for i, want := range wantKeys {
		got := payload.Services[i]
		if got.Key != want {
			t.Errorf("services[%d].key = %q, want %q", i, got.Key, want)
		}
		if got.Name == "" || got.Detail == "" {
			t.Errorf("services[%d] missing name/detail: %+v", i, got)
		}
		switch got.Status {
		case "running", "disabled", "degraded":
		default:
			t.Errorf("services[%d] invalid status %q", i, got.Status)
		}
	}
	if payload.Services[0].Endpoint != "127.0.0.1:18080" {
		t.Errorf("http endpoint = %q, want fallback runtime addr", payload.Services[0].Endpoint)
	}
	if payload.Services[1].Endpoint != ":9090" || !strings.Contains(payload.Services[1].Detail, "TLS") {
		t.Errorf("agent_grpc row unexpected: %+v", payload.Services[1])
	}
	if payload.Services[2].Status != "disabled" {
		t.Errorf("operator_grpc status = %q, want disabled", payload.Services[2].Status)
	}
}

func TestSystemHealthNilStores(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	authStore, err := auth.NewStore(dir, "test-jwt-key")
	if err != nil {
		t.Fatalf("auth store: %v", err)
	}
	reg := rpc.NewRegistry(dir, log)
	r := Router(reg, log, authStore,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, "")
	token := tokenFor(t, authStore, "health_nil", auth.RoleViewer)
	w, payload := getHealth(t, r, token)
	if w.Code != http.StatusOK {
		t.Fatalf("health status = %d, body: %s", w.Code, w.Body.String())
	}
	if len(payload.Services) != 10 {
		t.Fatalf("services length = %d, want 10", len(payload.Services))
	}
	disabled := map[string]bool{
		"operator_grpc": true,
		"metrics":       true,
		"alert":         true,
		"auto_healer":   true,
		"cert_hub":      true,
		"scheduler":     true,
		"ai":            true,
		"network":       true,
	}
	for _, svc := range payload.Services {
		if disabled[svc.Key] && svc.Status != "disabled" {
			t.Errorf("%s status = %q, want disabled", svc.Key, svc.Status)
		}
		if svc.Category == "" || svc.Detail == "" {
			t.Errorf("%s missing category/detail: %+v", svc.Key, svc)
		}
	}
}

func TestBuildSystemServicesDegradedCertState(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	settingsStore, err := settings.NewStore(dir, log)
	if err != nil {
		t.Fatalf("settings store: %v", err)
	}
	if err := settingsStore.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`"example.com"`),
	}); err != nil {
		t.Fatalf("SetMany domain: %v", err)
	}
	if err := settingsStore.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_ssl_enabled": json.RawMessage("true"),
	}); err != nil {
		t.Fatalf("SetMany ssl: %v", err)
	}
	certProvider := panelsec.NewCertProvider(settingsStore, nil, nil, log)
	h := &handlers{settings: settingsStore, panelCertProvider: certProvider}

	services := h.buildSystemServices()
	if len(services) != 10 {
		t.Fatalf("services length = %d, want 10", len(services))
	}
	httpSvc := services[0]
	if httpSvc.Status != "degraded" {
		t.Errorf("http status = %q, want degraded for invalid panel cert", httpSvc.Status)
	}
	if !strings.Contains(httpSvc.Detail, "HTTPS") || !strings.Contains(httpSvc.Detail, "example.com") {
		t.Errorf("http detail = %q, want HTTPS + bound domain", httpSvc.Detail)
	}
}

func TestSystemHealthSchedulerDegradedAndSecretsRedacted(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	authStore, err := auth.NewStore(dir, "test-jwt-key")
	if err != nil {
		t.Fatalf("auth store: %v", err)
	}
	reg := rpc.NewRegistry(dir, log)

	const (
		apiKey    = "sk-health-secret-api-key"
		headerKey = "health-secret-header"
		authKey   = "health-secret-network-auth-key"
	)
	aiAssistant := ai.NewAssistant(dir, ai.Config{
		Enabled:  true,
		BaseURL:  "https://llm.example.test/v1",
		Model:    "ops-model",
		Provider: "openai",
		APIKey:   apiKey,
		Headers:  map[string]string{"X-Custom-Auth": headerKey},
	}, reg, log)

	networkStore, err := network.NewStore(dir, log)
	if err != nil {
		t.Fatalf("network store: %v", err)
	}
	if err := networkStore.UpdateConfig(network.NetworkConfig{
		ControlPlane: "headscale",
		ServerURL:    "https://hs.example.test",
		AuthKey:      authKey,
		AcceptRoutes: true,
	}); err != nil {
		t.Fatalf("network config: %v", err)
	}
	if err := networkStore.SetNodeStatus(network.NodeStatus{HostID: "online-node", Installed: true, Online: true}); err != nil {
		t.Fatalf("set online node: %v", err)
	}
	if err := networkStore.SetNodeStatus(network.NodeStatus{HostID: "offline-node", Installed: true, Online: false}); err != nil {
		t.Fatalf("set offline node: %v", err)
	}

	policy := `{"enabled":true,"time":"03:15","retention":7,"last_error":"s3 upload failed"}`
	if err := os.WriteFile(filepath.Join(dir, "control-backup-policy.json"), []byte(policy), 0o600); err != nil {
		t.Fatalf("write backup policy: %v", err)
	}
	backupStore, err := backup.NewStore(dir, log)
	if err != nil {
		t.Fatalf("backup store: %v", err)
	}

	SetRuntimeInfo(RuntimeInfo{HTTPAddr: "127.0.0.1:19999", GRPCAddr: ":9090"})
	t.Cleanup(func() { SetRuntimeInfo(RuntimeInfo{}) })

	r := Router(reg, log, authStore,
		nil, nil, nil, aiAssistant, nil, nil, nil, nil, nil, nil, nil,
		backupStore, networkStore, nil, nil, nil, nil, nil, nil, nil, nil, "")
	token := tokenFor(t, authStore, "health_secrets", auth.RoleAdmin)
	w, payload := getHealth(t, r, token)
	if w.Code != http.StatusOK {
		t.Fatalf("health status = %d, body: %s", w.Code, w.Body.String())
	}

	var scheduler, aiSvc, networkSvc *SystemServiceStatus
	for i := range payload.Services {
		switch payload.Services[i].Key {
		case "scheduler":
			scheduler = &payload.Services[i]
		case "ai":
			aiSvc = &payload.Services[i]
		case "network":
			networkSvc = &payload.Services[i]
		}
	}
	if scheduler == nil || scheduler.Status != "degraded" || !strings.Contains(scheduler.Detail, "上次调度失败") {
		t.Fatalf("scheduler row = %+v, want degraded last-schedule error", scheduler)
	}
	if aiSvc == nil || aiSvc.Status != "running" || !strings.Contains(aiSvc.Detail, "openai/ops-model") {
		t.Fatalf("ai row = %+v, want running openai/ops-model", aiSvc)
	}
	if networkSvc == nil || networkSvc.Status != "running" || !strings.Contains(networkSvc.Detail, "1/2 个节点在线") {
		t.Fatalf("network row = %+v, want running 1/2 nodes", networkSvc)
	}

	body := w.Body.String()
	for _, secret := range []string{apiKey, headerKey, authKey} {
		if strings.Contains(body, secret) {
			t.Errorf("health payload leaked sensitive value %q: %s", secret, body)
		}
	}
}
