package apps

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

func TestParseComposeStatusOutput(t *testing.T) {
	tests := []struct {
		name        string
		stdout      string
		wantState   string
		wantStarted string
	}{
		{
			name:        "single running",
			stdout:      "running|2026-11-30T10:00:00Z\n",
			wantState:   "running",
			wantStarted: "2026-11-30T10:00:00Z",
		},
		{
			name:        "multi running picks earliest started_at",
			stdout:      "running|2026-11-30T10:05:00Z\nrunning|2026-11-30T10:01:00Z\n",
			wantState:   "running",
			wantStarted: "2026-11-30T10:01:00Z",
		},
		{
			name:        "mixed running and exited returns degraded",
			stdout:      "exited|2026-11-30T09:00:00Z\nrunning|2026-11-30T10:02:00Z\n",
			wantState:   "degraded",
			wantStarted: "2026-11-30T10:02:00Z",
		},
		{
			name:        "mixed running and restarting returns restarting",
			stdout:      "restarting|2026-11-30T10:04:00Z\nrunning|2026-11-30T10:02:00Z\n",
			wantState:   "restarting",
			wantStarted: "2026-11-30T10:02:00Z",
		},
		{
			name:        "all exited returns exited",
			stdout:      "exited|2026-11-30T08:00:00Z\nexited|0001-01-01T00:00:00Z\n",
			wantState:   "exited",
			wantStarted: "2026-11-30T08:00:00Z",
		},
		{
			name:        "missing or empty returns missing",
			stdout:      "missing\n\n",
			wantState:   "missing",
			wantStarted: "",
		},
		{
			// docker compose run 的一次性容器带 oneoff=True，跑完即退出；
			// 若计入聚合，运行中的栈会被打成 degraded。
			name:        "one-off containers are skipped",
			stdout:      "exited|2026-11-30T09:00:00Z|True\nrunning|2026-11-30T10:02:00Z|<no value>\n",
			wantState:   "running",
			wantStarted: "2026-11-30T10:02:00Z",
		},
		{
			name:        "service containers with oneoff False still count",
			stdout:      "exited|2026-11-30T09:00:00Z|False\nrunning|2026-11-30T10:02:00Z|False\n",
			wantState:   "degraded",
			wantStarted: "2026-11-30T10:02:00Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, started := parseComposeStatusOutput(tc.stdout)
			if st != tc.wantState {
				t.Fatalf("state = %q, want %q", st, tc.wantState)
			}
			if started != tc.wantStarted {
				t.Fatalf("startedAt = %q, want %q", started, tc.wantStarted)
			}
		})
	}
}

func newComposeStatusTestEnv(t *testing.T) (*AppHandlers, *Store) {
	return newComposeStatusTestEnvOS(t, "linux")
}

func newComposeStatusTestEnvOS(t *testing.T, hostOS string) (*AppHandlers, *Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	registerMigrateTestAgent(t, reg, "h1", hostOS)
	engine := NewEngine(reg, store, nil, slog.Default())
	return NewAppHandlers(reg, store, engine), store
}

func TestAppStatusComposeAndSingleContainer(t *testing.T) {
	t.Run("raw_compose inspects by compose project label", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_frps",
			Name:          "frps",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-frps",
			CurrentCommit: "compose",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var gotCmd string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			gotCmd = command
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("running|2026-11-30T10:00:00Z\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.GET("/apps/:id/status", h.appStatus)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps/app_frps/status", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(gotCmd, "label=com.docker.compose.project=watchman-app_frps") {
			t.Fatalf("command did not filter by compose project label: %s", gotCmd)
		}
		var body struct {
			Data struct {
				State     string `json:"state"`
				StartedAt string `json:"started_at"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.State != "running" || body.Data.StartedAt != "2026-11-30T10:00:00Z" {
			t.Fatalf("unexpected data: %+v", body.Data)
		}
	})

	t.Run("git compose inspects by compose project label", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_gitcmp",
			Name:          "gitcmp",
			HostID:        "h1",
			SourceType:    "git",
			BuildType:     "compose",
			ContainerName: "watchman-app-gitcmp",
			CurrentCommit: "abc1234",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var gotCmd string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			gotCmd = command
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("running|2026-11-30T11:00:00Z\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.GET("/apps/:id/status", h.appStatus)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps/app_gitcmp/status", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(gotCmd, "label=com.docker.compose.project=watchman-app_gitcmp") {
			t.Fatalf("command did not filter by compose project label: %s", gotCmd)
		}
		var body struct {
			Data struct {
				State string `json:"state"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.State != "running" {
			t.Fatalf("state=%q, want running", body.Data.State)
		}
	})

	t.Run("undeployed raw_compose with missing stdout returns undeployed", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_uninit",
			Name:          "uninit",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-uninit",
			CurrentCommit: "",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("missing\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.GET("/apps/:id/status", h.appStatus)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps/app_uninit/status", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Data struct {
				State string `json:"state"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.State != "undeployed" {
			t.Fatalf("state=%q, want undeployed", body.Data.State)
		}
	})

	t.Run("single container image app still inspects ContainerName", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_img",
			Name:          "nginx",
			HostID:        "h1",
			SourceType:    "image",
			Image:         "nginx:alpine",
			ContainerName: "watchman-app-nginx",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var gotCmd string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			gotCmd = command
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("running|2026-11-30T12:00:00Z\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.GET("/apps/:id/status", h.appStatus)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps/app_img/status", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(gotCmd, "com.docker.compose.project") || !strings.Contains(gotCmd, "'watchman-app-nginx'") {
			t.Fatalf("unexpected inspect cmd for single container: %s", gotCmd)
		}
		var body struct {
			Data struct {
				State string `json:"state"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.State != "running" {
			t.Fatalf("state=%q, want running", body.Data.State)
		}
	})
}

func TestContainerActionComposeRestartAndFallback(t *testing.T) {
	t.Run("raw_compose restart uses docker compose -f ... -p watchman-<id>", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_cmp_ctl",
			Name:          "frps",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-frps",
			CurrentCommit: "compose",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var cmds []string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			cmds = append(cmds, command)
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("restarted\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.POST("/apps/:id/restart", h.restartApp)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_cmp_ctl/restart", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if len(cmds) != 1 {
			t.Fatalf("expected 1 command, got %v", cmds)
		}
		if !strings.Contains(cmds[0], "docker compose -f '/var/lib/watchman/apps/app_cmp_ctl/compose.yaml' -p 'watchman-app_cmp_ctl' restart") {
			t.Fatalf("unexpected compose restart command: %s", cmds[0])
		}
		var resp struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.OK {
			t.Fatalf("expected ok=true, got %s", w.Body.String())
		}
	})

	t.Run("raw_compose restart falls back to label-based docker restart when compose fails", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_cmp_fb",
			Name:          "frps",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-frps",
			CurrentCommit: "compose",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var cmds []string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			cmds = append(cmds, command)
			if len(cmds) == 1 {
				return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("no configuration file provided")}, nil
			}
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("c1\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.POST("/apps/:id/restart", h.restartApp)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_cmp_fb/restart", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if len(cmds) != 2 {
			t.Fatalf("expected 2 commands (compose + fallback), got %v", cmds)
		}
		if !strings.Contains(cmds[1], "label=com.docker.compose.project=watchman-app_cmp_fb") || !strings.Contains(cmds[1], "docker restart $CIDS") {
			t.Fatalf("unexpected fallback command: %s", cmds[1])
		}
		var resp struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.OK {
			t.Fatalf("expected ok=true after fallback, got %s", w.Body.String())
		}
	})

	t.Run("git compose with build_context runs from the subdirectory", func(t *testing.T) {
		// 部署侧用的是 gitComposeLocation（cd repo/<build_context>），控制侧必须
		// 同口径：否则 compose.yaml 找不到，或相对 build/env_file 解析错目录。
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_mono",
			Name:          "mono",
			HostID:        "h1",
			SourceType:    "git",
			BuildType:     "compose",
			BuildContext:  "apps/web",
			Dockerfile:    "apps/web/compose.yaml",
			CurrentCommit: "abc1234",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		var cmds []string
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			cmds = append(cmds, command)
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("restarted\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.POST("/apps/:id/restart", h.restartApp)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_mono/restart", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if len(cmds) != 1 {
			t.Fatalf("expected 1 command, got %v", cmds)
		}
		want := "cd '/var/lib/watchman/apps/app_mono/repo/apps/web' && docker compose -f 'compose.yaml' -p 'watchman-app_mono' restart"
		if !strings.Contains(cmds[0], want) {
			t.Fatalf("command = %s, want contains %s", cmds[0], want)
		}
	})

	t.Run("undeployed compose app is rejected before touching the host", func(t *testing.T) {
		// ContainerName 在创建时就被派生填充，不能用它判断「已部署」。
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_fresh",
			Name:          "fresh",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-fresh",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		calls := 0
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			calls++
			return &agentpb.ExecResult{}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.POST("/apps/:id/stop", h.stopApp)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_fresh/stop", nil))
		if w.Code != http.StatusConflict {
			t.Fatalf("code=%d body=%s, want 409", w.Code, w.Body.String())
		}
		if calls != 0 {
			t.Fatalf("expected no agent exec for an undeployed app, got %d", calls)
		}
	})

	t.Run("fallback failure keeps ok=false and reports its own reason", func(t *testing.T) {
		h, store := newComposeStatusTestEnv(t)
		app := &Application{
			ID:            "app_cmp_fail",
			Name:          "frps",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-frps",
			CurrentCommit: "compose",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		calls := 0
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			calls++
			if calls == 1 {
				return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("no configuration file provided")}, nil
			}
			return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("no containers found")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.POST("/apps/:id/stop", h.stopApp)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_cmp_fail/stop", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			OK     bool   `json:"ok"`
			Stderr string `json:"stderr"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.OK {
			t.Fatalf("ok should stay false when both paths fail: %s", w.Body.String())
		}
		for _, want := range []string{"no configuration file provided", "no containers found"} {
			if !strings.Contains(resp.Stderr, want) {
				t.Fatalf("stderr = %q, want contains %q", resp.Stderr, want)
			}
		}
	})

	t.Run("compose status reports unsupported on a Windows host", func(t *testing.T) {
		h, store := newComposeStatusTestEnvOS(t, "windows")
		app := &Application{
			ID:            "app_win",
			Name:          "win",
			HostID:        "h1",
			SourceType:    "raw_compose",
			ContainerName: "watchman-app-win",
			CurrentCommit: "compose",
		}
		if err := store.PutApp(app); err != nil {
			t.Fatal(err)
		}

		calls := 0
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			calls++
			return &agentpb.ExecResult{}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		r := gin.New()
		r.GET("/apps/:id/status", h.appStatus)
		r.POST("/apps/:id/stop", h.stopApp)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/apps/app_win/status", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		var body struct {
			Data struct {
				State       string `json:"state"`
				Unsupported string `json:"unsupported"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Data.State != "unknown" || !strings.Contains(body.Data.Unsupported, "Linux") {
			t.Fatalf("unexpected status: %s", w.Body.String())
		}

		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/apps/app_win/stop", nil))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Linux") {
			t.Fatalf("code=%d body=%s, want 400 for Windows compose", w.Code, w.Body.String())
		}
		if calls != 0 {
			t.Fatalf("expected no agent exec on Windows compose, got %d", calls)
		}
	})
}
