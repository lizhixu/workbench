package apps

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/server/internal/githubapp"
	"watchman/server/internal/rpc"
	"watchman/server/internal/settings"
)

type fakeActionsSetupProvider struct {
	gotReq githubapp.ActionsSetupRequest
	res    *githubapp.ActionsSetupResult
	err    error
}

func (f *fakeActionsSetupProvider) SetupActions(_ context.Context, req githubapp.ActionsSetupRequest) (*githubapp.ActionsSetupResult, error) {
	f.gotReq = req
	if f.err != nil {
		return nil, f.err
	}
	return f.res, nil
}

func setupAppsActionsRouter(t *testing.T, role string, vaultFn ImageVaultFunc, runner ActionsSetupProvider) (*gin.Engine, *Store, *settings.Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := NewStore(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	sett, err := settings.NewStore(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	h := NewAppHandlers(rpc.NewRegistry(dir, log), store, nil)
	h.SetSettings(sett)
	h.SetImageAuthProber(nil, vaultFn)
	h.SetActionsSetup(runner)

	r := gin.New()
	authed := r.Group("", func(c *gin.Context) {
		c.Set("role", role)
		c.Set("username", "tester")
		c.Next()
	})
	h.RegisterAppRoutes(authed, authed, r.Group(""))
	return r, store, sett
}

func TestBuildActionsWorkflowYAML(t *testing.T) {
	ghcrApp := &Application{SourceType: "image", Image: "ghcr.io/acme/web:latest"}
	y1 := buildActionsWorkflowYAML(ghcrApp, "master", "", ".", DefaultActionsSecretPrefix, nil)
	if !strings.Contains(y1, "branches: [master]") || !strings.Contains(y1, "packages: write") ||
		!strings.Contains(y1, "secrets.GITHUB_TOKEN") || !strings.Contains(y1, "ghcr.io/acme/web:sha-${{ github.sha }}") {
		t.Fatalf("unexpected GHCR workflow YAML:\n%s", y1)
	}
	if strings.Contains(y1, "file:") {
		t.Fatalf("repo-root Dockerfile must not emit a file: line:\n%s", y1)
	}
	y1df := buildActionsWorkflowYAML(ghcrApp, "main", "edge/Dockerfile", ".", DefaultActionsSecretPrefix, nil)
	if !strings.Contains(y1df, "file: edge/Dockerfile") || !strings.Contains(y1df, "context: .") {
		t.Fatalf("workflow with custom Dockerfile must emit file: edge/Dockerfile:\n%s", y1df)
	}

	// 子目录 Dockerfile 必须同时给出对应构建上下文：context 停在仓库根时，
	// Dockerfile 里相对自身目录的 COPY 会在 runner 上解析到仓库根而 not found。
	y1ctx := buildActionsWorkflowYAML(ghcrApp, "main", "edge/Dockerfile", "edge", DefaultActionsSecretPrefix, nil)
	if !strings.Contains(y1ctx, "context: edge") || !strings.Contains(y1ctx, "file: edge/Dockerfile") {
		t.Fatalf("monorepo workflow must build with context: edge:\n%s", y1ctx)
	}

	privApp := &Application{SourceType: "image", Image: "registry.example.com:5000/team/api:v1"}
	y2 := buildActionsWorkflowYAML(privApp, "main", "", ".", DefaultActionsSecretPrefix, nil)
	if strings.Contains(y2, "packages: write") || !strings.Contains(y2, "registry: registry.example.com:5000") ||
		!strings.Contains(y2, "secrets.REGISTRY_USERNAME") || !strings.Contains(y2, "secrets.REGISTRY_PASSWORD") {
		t.Fatalf("unexpected custom registry workflow YAML:\n%s", y2)
	}

	cmpApp := &Application{SourceType: "raw_compose", ComposeContent: "services:\n  app:\n    image: docker.io/acme/svc:1.0\n"}
	y3 := buildActionsWorkflowYAML(cmpApp, "", "", ".", DefaultActionsSecretPrefix, nil)
	if !strings.Contains(y3, `{\"actor\":\"${{ github.actor }}\"}`) || strings.Contains(y3, `"tag"`) {
		t.Fatalf("raw_compose workflow must not override tag:\n%s", y3)
	}

	// Multi-image repo support: per-image cache scope, custom secret prefix and
	// build args so two apps sharing one repository never collide.
	yPrefixed := buildActionsWorkflowYAML(ghcrApp, "main", "backend/Dockerfile", ".", "WATCHMAN_BACKEND_", []string{
		"NPM_REGISTRY=https://registry.npmjs.org/",
		"APT_MIRROR=deb.debian.org",
	})
	for _, want := range []string{
		"secrets.WATCHMAN_BACKEND_WEBHOOK_URL",
		"secrets.WATCHMAN_BACKEND_WEBHOOK_TOKEN",
		"build-args: |",
		"NPM_REGISTRY=https://registry.npmjs.org/",
		"APT_MIRROR=deb.debian.org",
		"cache-from: type=gha,scope=ghcr-io-acme-web",
		"cache-to: type=gha,mode=max,scope=ghcr-io-acme-web",
	} {
		if !strings.Contains(yPrefixed, want) {
			t.Fatalf("workflow missing %q:\n%s", want, yPrefixed)
		}
	}
	if strings.Contains(yPrefixed, "secrets.WATCHMAN_WEBHOOK_URL") {
		t.Fatalf("custom prefix must replace the default secret namespace:\n%s", yPrefixed)
	}
}

func TestNormalizeActionsDockerfilePath(t *testing.T) {
	valid := map[string]string{
		"":                    "",
		"Dockerfile":          "Dockerfile",
		"edge/Dockerfile":     "edge/Dockerfile",
		"./edge/Dockerfile":   "edge/Dockerfile",
		"  edge/Dockerfile  ": "edge/Dockerfile",
	}
	for in, want := range valid {
		got, err := normalizeActionsDockerfilePath(in)
		if err != nil || got != want {
			t.Fatalf("normalizeActionsDockerfilePath(%q) = %q, %v; want %q, nil", in, got, err, want)
		}
	}
	invalid := []string{"../Dockerfile", "edge/../../Dockerfile", "/Dockerfile", `edge\Dockerfile`, ".", "..", "/", "edge/Dockerfile\nrun: bad", "edge/Dockerfile\rbad", "edge/\tDockerfile"}
	for _, in := range invalid {
		if got, err := normalizeActionsDockerfilePath(in); err == nil {
			t.Fatalf("normalizeActionsDockerfilePath(%q) = %q, nil; want error", in, got)
		}
	}
}

func TestNormalizeActionsBuildContext(t *testing.T) {
	valid := map[string]string{
		"":             ".",
		".":            ".",
		"./":           ".",
		"edge":         "edge",
		"  apps/web  ": "apps/web",
	}
	for in, want := range valid {
		got, err := normalizeActionsBuildContext(in)
		if err != nil || got != want {
			t.Fatalf("normalizeActionsBuildContext(%q) = %q, %v; want %q, nil", in, got, err, want)
		}
	}
	for _, in := range []string{"../edge", "edge/..", "/edge", `edge\web`, "edge\nrun: bad", "edge\rbad", "edge\tweb"} {
		if got, err := normalizeActionsBuildContext(in); err == nil {
			t.Fatalf("normalizeActionsBuildContext(%q) = %q, nil; want error", in, got)
		}
	}
}

func TestNormalizeActionsWorkflowPath(t *testing.T) {
	got, err := normalizeActionsWorkflowPath("")
	if err != nil || got != DefaultActionsWorkflowPath {
		t.Fatalf("empty workflow path should fall back to %q, got %q %v", DefaultActionsWorkflowPath, got, err)
	}
	custom, err := normalizeActionsWorkflowPath("  .github/workflows/watchman-deploy-edge.yml  ")
	if err != nil || custom != ".github/workflows/watchman-deploy-edge.yml" {
		t.Fatalf("valid workflow path rejected: %q %v", custom, err)
	}
	if _, err := normalizeActionsWorkflowPath(".github/workflows/watchman-deploy-edge.yaml"); err != nil {
		t.Fatalf("yaml suffix should be accepted: %v", err)
	}
	for _, bad := range []string{
		"watchman-deploy.yml",
		".github/workflows/../../evil.yml",
		".github/workflows/nested/deploy.yml",
		".github/workflows/deploy.txt",
		".github/workflows/deploy evil.yml",
	} {
		if got, err := normalizeActionsWorkflowPath(bad); err == nil {
			t.Fatalf("workflow path %q should be rejected, got %q", bad, got)
		}
	}
}

func TestNormalizeActionsSecretPrefix(t *testing.T) {
	got, err := normalizeActionsSecretPrefix("")
	if err != nil || got != DefaultActionsSecretPrefix {
		t.Fatalf("empty prefix should fall back to %q, got %q %v", DefaultActionsSecretPrefix, got, err)
	}
	if got, _ := normalizeActionsSecretPrefix("watchman_backend"); got != "WATCHMAN_BACKEND_" {
		t.Fatalf("prefix should be uppercased and underscore-terminated, got %q", got)
	}
	if got, _ := normalizeActionsSecretPrefix("WATCHMAN_EDGE_"); got != "WATCHMAN_EDGE_" {
		t.Fatalf("already terminated prefix changed: %q", got)
	}
	for _, bad := range []string{"1LEADING", "has space", "GITHUB_", "prefix-dash"} {
		if got, err := normalizeActionsSecretPrefix(bad); err == nil {
			t.Fatalf("prefix %q should be rejected, got %q", bad, got)
		}
	}
}

func TestParseActionsBuildArgs(t *testing.T) {
	got, err := parseActionsBuildArgs("NPM_REGISTRY=https://registry.npmjs.org/\n\n# 注释跳过\nAPT_MIRROR=deb.debian.org\nEMPTY=\n")
	if err != nil {
		t.Fatalf("valid build args rejected: %v", err)
	}
	want := []string{"NPM_REGISTRY=https://registry.npmjs.org/", "APT_MIRROR=deb.debian.org", "EMPTY="}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("build args = %#v; want %#v", got, want)
	}
	for _, bad := range []string{"NOEQUALS", "=value", "1KEY=v", "KEY WITH SPACE=v"} {
		if _, err := parseActionsBuildArgs(bad); err == nil {
			t.Fatalf("build args %q should be rejected", bad)
		}
	}
}

func TestSetupActionsHandler_ValidationAndSecrets(t *testing.T) {
	fake := &fakeActionsSetupProvider{
		res: &githubapp.ActionsSetupResult{
			Repo:           "acme/web",
			Branch:         "main",
			WorkflowPath:   ".github/workflows/watchman-deploy.yml",
			WorkflowAction: "created",
			Secrets:        []githubapp.SecretWriteResult{{Name: "WATCHMAN_WEBHOOK_TOKEN", Status: "created"}},
		},
	}
	vaultFn := func(id string) (string, string, bool) {
		if id == "v_reg" {
			return "reguser", "regpass", true
		}
		return "", "", false
	}

	rOp, store, sett := setupAppsActionsRouter(t, "operator", vaultFn, fake)
	_ = sett.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`"panel.example.com"`),
	})
	_ = store.PutApp(&Application{
		ID:              "app_ci",
		Name:            "demo",
		HostID:          "h1",
		SourceType:      "image",
		Image:           "registry.example.com/acme/web:latest",
		RegistryVaultID: "v_reg",
		CIRepo:          "acme/web",
		AutoDeploy:      true,
		WebhookToken:    "tok_abc",
		CreatedAt:       time.Now(),
	})

	// 1. Loopback URL (when domain not bound & request is localhost) is rejected cleanly.
	_ = sett.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`""`),
	})
	reqLoop := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{}`))
	reqLoop.Host = "127.0.0.1:18789"
	wLoop := httptest.NewRecorder()
	rOp.ServeHTTP(wLoop, reqLoop)
	if wLoop.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on loopback URL, got %d %s", wLoop.Code, wLoop.Body.String())
	}

	// Restore bound public domain.
	_ = sett.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`"panel.example.com"`),
	})

	// 2. Operator requesting include_registry_secrets=true is forbidden (403).
	reqPriv := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{"include_registry_secrets":true}`))
	reqPriv.Host = "panel.example.com"
	wPriv := httptest.NewRecorder()
	rOp.ServeHTTP(wPriv, reqPriv)
	if wPriv.Code != http.StatusForbidden {
		t.Fatalf("operator should not export Vault secrets, got %d %s", wPriv.Code, wPriv.Body.String())
	}

	// 3. Operator without include_registry_secrets succeeds for webhook URL + token.
	reqOk := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{}`))
	reqOk.Host = "panel.example.com"
	wOk := httptest.NewRecorder()
	rOp.ServeHTTP(wOk, reqOk)
	if wOk.Code != http.StatusOK {
		t.Fatalf("expected 200 for operator webhook setup, got %d %s", wOk.Code, wOk.Body.String())
	}
	if _, hasReg := fake.gotReq.Secrets["REGISTRY_PASSWORD"]; hasReg {
		t.Fatalf("REGISTRY_PASSWORD must not be included when include_registry_secrets is false")
	}
	if fake.gotReq.Secrets["WATCHMAN_WEBHOOK_TOKEN"] != "tok_abc" || !strings.HasSuffix(fake.gotReq.Secrets["WATCHMAN_WEBHOOK_URL"], "/api/v1/apps/webhook/_") {
		t.Fatalf("missing webhook secrets in request: %+v", fake.gotReq.Secrets)
	}

	// 4. Admin with include_registry_secrets=true includes REGISTRY_USERNAME/PASSWORD.
	rAdmin, storeAdmin, settAdmin := setupAppsActionsRouter(t, "admin", vaultFn, fake)
	_ = settAdmin.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`"panel.example.com"`),
	})
	_ = storeAdmin.PutApp(&Application{
		ID:              "app_ci",
		Name:            "demo",
		HostID:          "h1",
		SourceType:      "image",
		Image:           "registry.example.com/acme/web:latest",
		RegistryVaultID: "v_reg",
		CIRepo:          "acme/web",
		AutoDeploy:      true,
		WebhookToken:    "tok_abc",
		CreatedAt:       time.Now(),
	})
	reqAdmin := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{"include_registry_secrets":true}`))
	reqAdmin.Host = "panel.example.com"
	wAdmin := httptest.NewRecorder()
	rAdmin.ServeHTTP(wAdmin, reqAdmin)
	if wAdmin.Code != http.StatusOK {
		t.Fatalf("admin setup failed: %d %s", wAdmin.Code, wAdmin.Body.String())
	}
	if fake.gotReq.Secrets["REGISTRY_USERNAME"] != "reguser" || fake.gotReq.Secrets["REGISTRY_PASSWORD"] != "regpass" {
		t.Fatalf("admin registry secrets missing: %+v", fake.gotReq.Secrets)
	}
	var resp struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(wAdmin.Body.Bytes(), &resp); err != nil || !resp.OK {
		t.Fatalf("unexpected response: %s", wAdmin.Body.String())
	}

	// 5. Admin with dockerfile=edge/Dockerfile succeeds and the generated
	// workflow carries the file: line plus the matching build context (a
	// subdirectory Dockerfile resolved against the repository root fails with
	// `"/scripts": not found`).
	reqDF := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{"dockerfile":"edge/Dockerfile","build_context":"edge"}`))
	reqDF.Host = "panel.example.com"
	wDF := httptest.NewRecorder()
	rAdmin.ServeHTTP(wDF, reqDF)
	if wDF.Code != http.StatusOK {
		t.Fatalf("dockerfile setup failed: %d %s", wDF.Code, wDF.Body.String())
	}
	if fake.gotReq.BuildWorkflow == nil || !strings.Contains(fake.gotReq.BuildWorkflow("main"), "file: edge/Dockerfile") {
		t.Fatalf("generated workflow must contain file: edge/Dockerfile")
	}
	if y := fake.gotReq.BuildWorkflow("main"); !strings.Contains(y, "context: edge") {
		t.Fatalf("generated workflow must contain context: edge:\n%s", y)
	}

	// 6. Dockerfile escaping the repo is rejected with 400.
	reqBad := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{"dockerfile":"../Dockerfile"}`))
	reqBad.Host = "panel.example.com"
	wBad := httptest.NewRecorder()
	rAdmin.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("dockerfile with .. should be rejected, got %d %s", wBad.Code, wBad.Body.String())
	}

	// 7. Second app in the same repository: custom workflow file, custom secret
	// prefix and build args must flow through to the provider.
	reqMulti := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(`{"workflow_path":".github/workflows/watchman-deploy-edge.yml","secret_prefix":"watchman_edge","build_args":"PIP_INDEX_URL=https://pypi.org/simple"}`))
	reqMulti.Host = "panel.example.com"
	wMulti := httptest.NewRecorder()
	rAdmin.ServeHTTP(wMulti, reqMulti)
	if wMulti.Code != http.StatusOK {
		t.Fatalf("custom workflow setup failed: %d %s", wMulti.Code, wMulti.Body.String())
	}
	if fake.gotReq.WorkflowPath != ".github/workflows/watchman-deploy-edge.yml" {
		t.Fatalf("workflow_path not forwarded: %q", fake.gotReq.WorkflowPath)
	}
	if fake.gotReq.Secrets["WATCHMAN_EDGE_WEBHOOK_TOKEN"] != "tok_abc" {
		t.Fatalf("custom secret prefix not applied: %+v", fake.gotReq.Secrets)
	}
	if _, ok := fake.gotReq.Secrets["WATCHMAN_WEBHOOK_TOKEN"]; ok {
		t.Fatalf("default prefix must not be written when a custom prefix is given: %+v", fake.gotReq.Secrets)
	}
	yMulti := fake.gotReq.BuildWorkflow("main")
	for _, want := range []string{"secrets.WATCHMAN_EDGE_WEBHOOK_URL", "PIP_INDEX_URL=https://pypi.org/simple"} {
		if !strings.Contains(yMulti, want) {
			t.Fatalf("generated workflow missing %q:\n%s", want, yMulti)
		}
	}

	// 8. Invalid workflow path / secret prefix / build args are rejected with 400.
	for _, body := range []string{
		`{"workflow_path":"../evil.yml"}`,
		`{"workflow_path":".github/workflows/deploy.txt"}`,
		`{"secret_prefix":"GITHUB_"}`,
		`{"secret_prefix":"1bad"}`,
		`{"build_args":"NOEQUALS"}`,
		`{"build_context":"../edge"}`,
		`{"build_context":"/edge"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/apps/app_ci/actions/setup", strings.NewReader(body))
		req.Host = "panel.example.com"
		w := httptest.NewRecorder()
		rAdmin.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s should be 400, got %d %s", body, w.Code, w.Body.String())
		}
	}
}
