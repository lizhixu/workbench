package apps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"watchman/server/internal/registry"
	"watchman/server/internal/repoinspect"
)

func init() { gin.SetMode(gin.TestMode) }

// callInspect builds a gin context carrying the given role/username and
// invokes one probe handler with a JSON body.
func callInspect(t *testing.T, h *AppHandlers, handler func(*gin.Context), role, username, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("role", role)
	c.Set("username", username)
	c.Request = httptest.NewRequest(http.MethodPost, "/apps/inspect", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return w
}

func TestInspectHandlersRejectViewer(t *testing.T) {
	called := false
	h := &AppHandlers{
		imageInspector: func(context.Context, string) (*registry.ImageMetadata, error) {
			called = true
			return &registry.ImageMetadata{}, nil
		},
		repoInspector: func(context.Context, string, repoinspect.InspectOptions) (*repoinspect.RepoMetadata, error) {
			called = true
			return &repoinspect.RepoMetadata{}, nil
		},
	}
	probeLimiter = newProbeRateLimiter(30, time.Minute)

	// Viewer is denied on both endpoints before the prober ever runs: the
	// repo probe runs with the admin's stored GitHub token, so a viewer
	// must not reach it with a guessable github.com/<owner>/<repo> URL.
	for name, tc := range map[string]struct {
		fn   func(*gin.Context)
		body string
	}{
		"image": {h.inspectImage, `{"image":"nginx:alpine"}`},
		"repo":  {h.inspectRepo, `{"repo_url":"https://github.com/o/r"}`},
	} {
		w := callInspect(t, h, tc.fn, "viewer", "mallory", tc.body)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s probe as viewer: status %d, want 403", name, w.Code)
		}
		if called {
			t.Errorf("%s probe as viewer reached the prober", name)
		}
	}

	// Operator (allowed to create apps) passes the gate.
	w := callInspect(t, h, h.inspectRepo, "operator", "op", `{"repo_url":"https://github.com/o/r"}`)
	if w.Code != http.StatusOK {
		t.Errorf("repo probe as operator: status %d, want 200", w.Code)
	}
	if !called {
		t.Error("repo probe as operator did not reach the prober")
	}
}

func TestInspectHandlersRateLimit(t *testing.T) {
	probeLimiter = newProbeRateLimiter(3, time.Minute)
	h := &AppHandlers{
		imageInspector: func(context.Context, string) (*registry.ImageMetadata, error) {
			return &registry.ImageMetadata{}, nil
		},
	}
	for i := 0; i < 3; i++ {
		w := callInspect(t, h, h.inspectImage, "operator", "op", `{"image":"nginx:alpine"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("probe %d: status %d, want 200", i+1, w.Code)
		}
	}
	w := callInspect(t, h, h.inspectImage, "operator", "op", `{"image":"nginx:alpine"}`)
	if w.Code != http.StatusTooManyRequests {
		t.Errorf("4th probe in window: status %d, want 429", w.Code)
	}
	// A different user has an independent quota.
	w = callInspect(t, h, h.inspectImage, "operator", "other", `{"image":"nginx:alpine"}`)
	if w.Code != http.StatusOK {
		t.Errorf("other user's probe: status %d, want 200", w.Code)
	}
	probeLimiter = newProbeRateLimiter(30, time.Minute)
}

// TestProbeLimiterProductionValue pins the production probe quota: 30 probes
// per user per minute (inspect.go's package-level probeLimiter). The
// mechanism tests above inject smaller limiters, so every test that
// reassigns probeLimiter must restore the production value before it
// returns — this assertion reads the shared variable and fails if a test
// leaks a different limiter or if the production value itself drifts.
func TestProbeLimiterProductionValue(t *testing.T) {
	if probeLimiter.limit != 30 {
		t.Errorf("production probe limit = %d, want 30", probeLimiter.limit)
	}
	if probeLimiter.window != time.Minute {
		t.Errorf("production probe window = %v, want 1m", probeLimiter.window)
	}
}

func TestInspectErrorsReturn200WithNullDataAndPassRegistryVault(t *testing.T) {
	probeLimiter = newProbeRateLimiter(30, time.Minute)
	var seenCreds *registry.Credentials
	h := &AppHandlers{
		imageAuthInspector: func(_ context.Context, _ string, opts registry.InspectOptions) (*registry.ImageMetadata, error) {
			seenCreds = opts.Credentials
			if opts.Credentials == nil {
				return nil, errors.New("镜像仓库拒绝匿名读取（可能为私有镜像）")
			}
			return &registry.ImageMetadata{ExposedPorts: []int{8080}}, nil
		},
		imageVault: func(id string) (string, string, bool) {
			if id == "v_ghcr" {
				return "octocat", "ghp_tok", true
			}
			if id == "v_nouser" {
				return "", "ghp_tok", true
			}
			return "", "", false
		},
		repoInspector: func(context.Context, string, repoinspect.InspectOptions) (*repoinspect.RepoMetadata, error) {
			return nil, errors.New("仓库不存在或未授权 (404 Not Found)")
		},
	}

	// Upstream image failure returns HTTP 200 with {data: null, error: ...} so CDNs do not replace the body with 502.
	w := callInspect(t, h, h.inspectImage, "operator", "u1", `{"image":"ghcr.io/octocat/priv:latest"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("failed image probe status = %d, want 200", w.Code)
	}
	var body struct {
		Data  *registry.ImageMetadata `json:"data"`
		Error string                  `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Data != nil || !strings.Contains(body.Error, "拒绝匿名读取") {
		t.Errorf("unexpected body: %+v", body)
	}

	// Missing username in Vault credential reports clear error before calling prober.
	w2 := callInspect(t, h, h.inspectImage, "operator", "u1", `{"image":"ghcr.io/octocat/priv:latest","registry_vault_id":"v_nouser"}`)
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "缺少用户名或密码/Token") {
		t.Errorf("incomplete cred: code=%d body=%s", w2.Code, w2.Body.String())
	}

	// Valid Vault credential forwards Username/Secret and succeeds.
	w3 := callInspect(t, h, h.inspectImage, "operator", "u1", `{"image":"ghcr.io/octocat/priv:latest","registry_vault_id":"v_ghcr"}`)
	if w3.Code != http.StatusOK {
		t.Fatalf("authed probe status = %d, want 200", w3.Code)
	}
	if seenCreds == nil || seenCreds.Username != "octocat" || seenCreds.Secret != "ghp_tok" {
		t.Errorf("seenCreds = %+v", seenCreds)
	}

	// Repo probe upstream error also returns 200 + error.
	w4 := callInspect(t, h, h.inspectRepo, "operator", "u1", `{"repo_url":"https://github.com/o/r"}`)
	if w4.Code != http.StatusOK || !strings.Contains(w4.Body.String(), "404 Not Found") {
		t.Errorf("repo error response: code=%d body=%s", w4.Code, w4.Body.String())
	}
}
