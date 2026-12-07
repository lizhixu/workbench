package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

func TestHeadscaleScripts(t *testing.T) {
	// 生成脚本：--user 是数值 ID（0.29.3 的 flag 是 uint64），flag 名是 --expiration。
	script := buildHeadscalePreAuthKeyScript("watchman-app_app_x", 7, true, "24h")
	for _, want := range []string{
		// distroless 镜像里二进制在 /ko-app/headscale，入口点必须从容器读。
		"docker inspect -f '{{.Path}}' \"$C\"",
		"docker exec \"$C\" \"$HS\" -c \"$CFG\" preauthkeys create --user 7 --reusable --expiration '24h'",
		"watchman-app_app_x",
		"/etc/headscale/config.yaml",
		// 容器未运行时给出可读原因而不是晦涩的 docker 报错。
		`if [ "$RUN" != "true" ]`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "--expiry") {
		t.Fatalf("script must not use the nonexistent --expiry flag:\n%s", script)
	}

	// 一次性密钥：不出现 --reusable；空有效期时也不拼 --expiration。
	oneOff := buildHeadscalePreAuthKeyScript("c1", 3, false, "")
	if strings.Contains(oneOff, "--reusable") {
		t.Fatalf("one-off key must not pass --reusable:\n%s", oneOff)
	}
	if strings.Contains(oneOff, "--expiration") {
		t.Fatalf("empty expiry must not render --expiration:\n%s", oneOff)
	}

	// 用户创建脚本：位置参数名、已存在容忍（0.29.3 报 sqlite 唯一约束错，老版本报 already exists）。
	user := buildHeadscaleUserEnsureScript("c1", "watchman")
	for _, want := range []string{`users create "$USER"`, `"already exist"`, `"UNIQUE constraint failed"`, `USER='watchman'`} {
		if !strings.Contains(user, want) {
			t.Fatalf("user script missing %q:\n%s", want, user)
		}
	}
	// 真实容器输出（0.29.3）：`constraint failed: UNIQUE constraint failed: users.name (2067)`
	if !strings.Contains(user, `*"UNIQUE constraint failed"*`) {
		t.Fatalf("user script must tolerate the sqlite uniqueness error:\n%s", user)
	}

	// 列用户脚本必须请求机器可读输出，否则服务端无法稳定解析 ID。
	list := buildHeadscaleListUsersScript("c1")
	if !strings.Contains(list, "users list -o json") {
		t.Fatalf("list script must use -o json:\n%s", list)
	}

	// 外部输入一律经 shellQuote：含引号的容器名不能被拼成命令注入。
	quoted := buildHeadscalePreAuthKeyScript("bad'); rm -rf /", 1, true, "24h")
	if strings.Contains(quoted, "docker exec bad')") {
		t.Fatalf("container name was not quoted:\n%s", quoted)
	}
}

func TestParseHeadscaleUserID(t *testing.T) {
	const out = `[
	{"id": 1, "name": "default"},
	{"id": 7, "name": "watchman"},
	{"id": "9", "name": "quoted-id"}
]`
	for _, tc := range []struct {
		user string
		id   uint64
		ok   bool
	}{
		{"watchman", 7, true},
		{"quoted-id", 9, true},
		{"default", 1, true},
		{"missing", 0, false},
	} {
		id, ok := parseHeadscaleUserID(out, tc.user)
		if ok != tc.ok || (ok && id != tc.id) {
			t.Fatalf("parseHeadscaleUserID(%q) = (%d,%v) want (%d,%v)", tc.user, id, ok, tc.id, tc.ok)
		}
	}
	if _, ok := parseHeadscaleUserID("not json", "watchman"); ok {
		t.Fatal("garbage output must not resolve a user")
	}
	if _, ok := parseHeadscaleUserID(`[{"id":0,"name":"watchman"}]`, "watchman"); ok {
		t.Fatal("id 0 must not be accepted")
	}
}

func TestParseHeadscalePreAuthKey(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{"bare hskey", "hskey-auth-abcdefghijklmnopqrstu\n", "hskey-auth-abcdefghijklmnopqrstu"},
		{"legacy tskey", "PreAuthKey: tskey-auth-1234567890abcdef\n", "tskey-auth-1234567890abcdef"},
		{"table output", "ID | Key\n1  | hskey-auth-zyxwvutsrqponmlk\n", "hskey-auth-zyxwvutsrqponmlk"},
		// 兜底只接受仍带 -auth- 片段的单行 token（未来换前缀也能用）。
		{"fallback unknown prefix", "xyz-auth-abcdefghijklmnop\n", "xyz-auth-abcdefghijklmnop"},
		// 无 -auth- 的裸 token 一律不当密钥：宁可报错，也不让操作员复制一段日志。
		{"fallback rejects bare token", "abcdefghijklmnopqrstuvwx\n", ""},
		{"fallback rejects hex digest", "0123456789abcdef0123456789abcdef\n", ""},
		{"junk output", "cannot open database\n", ""},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseHeadscalePreAuthKey(tc.out); got != tc.want {
				t.Fatalf("parse = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNormalizeHeadscaleExpiry(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "24h", true}, // 缺省
		{"24h", "24h", true},
		{"720h", "720h", true},
		{"30m", "30m", true},
		{"90s", "90s", true},
		{" 12h ", "12h", true},
		// headscale 的 --expiration 是 Go duration，没有 d 单位：换算成小时再下发。
		{"1d", "24h", true},
		{"7d", "168h", true},
		{"30d", "720h", true},
		// 非法值一律拒绝，不猜。
		{"0d", "", false},
		{"24", "", false},
		{"1y", "", false},
		{"1w", "", false},
		{"-1h", "", false},
		{"24h30m", "", false},
		{"1.5h", "", false},
		{"123456h", "", false}, // 超过 5 位数字
	}
	for _, tc := range tests {
		got, ok := normalizeHeadscaleExpiry(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("normalizeHeadscaleExpiry(%q) = (%q,%v) want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func newHeadscaleTestEnv(t *testing.T, hostOS string, withAgent bool) (*AppHandlers, *Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store, err := NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	if withAgent {
		registerMigrateTestAgent(t, reg, "h1", hostOS)
	}
	engine := NewEngine(reg, store, nil, nil)
	return NewAppHandlers(reg, store, engine), store
}

func putHeadscaleApp(t *testing.T, store *Store, app *Application) {
	t.Helper()
	if app.ID == "" {
		app.ID = "app_hs"
	}
	if app.HostID == "" {
		app.HostID = "h1"
	}
	if app.Name == "" {
		app.Name = "headscale"
	}
	if err := store.PutApp(app); err != nil {
		t.Fatalf("PutApp: %v", err)
	}
}

func callPreAuthKey(h *AppHandlers, appID, body string) *httptest.ResponseRecorder {
	r := gin.New()
	r.POST("/apps/:id/headscale/preauthkey", h.generateHeadscalePreAuthKey)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/apps/"+appID+"/headscale/preauthkey", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestGenerateHeadscalePreAuthKeyGating(t *testing.T) {
	t.Run("non-headscale app is rejected before any exec", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "nginx"})
		execCalled := false
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			execCalled = true
			return &agentpb.ExecResult{ExitCode: 0}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })

		if w := callPreAuthKey(h, "app_hs", `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if execCalled {
			t.Fatal("non-headscale app must not run headscale commands")
		}
	})

	t.Run("agent offline returns 503", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", false)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		if w := callPreAuthKey(h, "app_hs", `{}`); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("windows host is rejected", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "windows", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		if w := callPreAuthKey(h, "app_hs", `{}`); w.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("invalid user or expiry returns 400", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		for _, body := range []string{`{"user":"bad user"}`, `{"user":"x;y"}`, `{"expiry":"24"}`, `{"expiry":"1y"}`, `{"expiry":"0d"}`, `{"expiry":"1w"}`} {
			if w := callPreAuthKey(h, "app_hs", body); w.Code != http.StatusBadRequest {
				t.Fatalf("body %s: code=%d want 400 (%s)", body, w.Code, w.Body.String())
			}
		}
	})
}

func callApplyPreAuthKey(h *AppHandlers, appID, body string) *httptest.ResponseRecorder {
	r := gin.New()
	r.POST("/apps/:id/headscale/preauthkey/apply", h.applyHeadscalePreAuthKeyToNetwork)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/apps/"+appID+"/headscale/preauthkey/apply", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func TestApplyHeadscalePreAuthKeyToNetwork(t *testing.T) {
	const key = "hskey-auth-abcdefghijklmnopqrstuvwxyz"

	t.Run("writes the validated key through the injected saver", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{
			SourceType:     "template",
			TemplateID:     "headscale",
			TemplateParams: map[string]string{"SERVER_URL": "https://hs.example.com"},
		})
		var saved string
		h.SetNetworkPreset(
			func() (string, bool) { return "https://hs.example.com", false },
			func(k string) error {
				saved = k
				return nil
			},
		)
		w := callApplyPreAuthKey(h, "app_hs", `{"key":"`+key+`"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if saved != key {
			t.Fatalf("saved = %q, want %q", saved, key)
		}
		body := w.Body.String()
		for _, want := range []string{
			`"auth_key_set":true`,
			`"server_url_match":true`,
			`"app_server_url":"https://hs.example.com"`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("body missing %s: %s", want, body)
			}
		}
	})

	t.Run("reports a mismatch but still writes the key", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{
			SourceType:     "template",
			TemplateID:     "headscale",
			TemplateParams: map[string]string{"SERVER_URL": "https://hs-a.example.com"},
		})
		saved := ""
		h.SetNetworkPreset(
			func() (string, bool) { return "https://hs-b.example.com:8443", false },
			func(k string) error { saved = k; return nil },
		)
		w := callApplyPreAuthKey(h, "app_hs", `{"key":"`+key+`"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if saved != key {
			t.Fatalf("key should still be written, got %q", saved)
		}
		if !strings.Contains(w.Body.String(), `"server_url_match":false`) {
			t.Fatalf("body = %s", w.Body.String())
		}
	})

	t.Run("rejects malformed or empty keys without touching the store", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		called := false
		h.SetNetworkPreset(
			func() (string, bool) { return "", false },
			func(string) error {
				called = true
				return nil
			},
		)
		for _, body := range []string{`{}`, `{"key":"   "}`, `{"key":"not-a-key"}`, `{"key":"hskey-auth-短"}`, `{"key":"` + key + ` extra"}`} {
			if w := callApplyPreAuthKey(h, "app_hs", body); w.Code != http.StatusBadRequest {
				t.Fatalf("body %s: code=%d want 400 (%s)", body, w.Code, w.Body.String())
			}
		}
		if called {
			t.Fatal("invalid key must not reach the network store")
		}
	})

	t.Run("accepts fallback prefix key consistent with parser", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		var saved string
		h.SetNetworkPreset(
			func() (string, bool) { return "", false },
			func(k string) error { saved = k; return nil },
		)
		const fallbackKey = "xyz-auth-abcdefghijklmnop"
		if w := callApplyPreAuthKey(h, "app_hs", `{"key":"`+fallbackKey+`"}`); w.Code != http.StatusOK {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if saved != fallbackKey {
			t.Fatalf("saved=%q want %q", saved, fallbackKey)
		}
	})

	t.Run("missing saver returns 503", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		if w := callApplyPreAuthKey(h, "app_hs", `{"key":"`+key+`"}`); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("non-headscale app returns 400", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "nginx"})
		h.SetNetworkPreset(
			func() (string, bool) { return "", false },
			func(string) error { return nil },
		)
		if w := callApplyPreAuthKey(h, "app_hs", `{"key":"`+key+`"}`); w.Code != http.StatusBadRequest {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestSameHeadscaleInstance(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"https://hs.example.com", "https://hs.example.com", true},
		{"https://hs.example.com", "http://hs.example.com:8080", true}, // scheme/port 不同不影响实例身份
		{"https://HS.example.com/", "https://hs.example.com", true},
		{"hs.example.com", "https://hs.example.com", true}, // 缺 scheme 按 http 解析
		{"https://a.example.com", "https://b.example.com", false},
		{"http://localhost:18090", "http://127.0.0.1:18090", true}, // 回环写法归一
		{"http://[::1]:18090", "http://127.0.0.1:18090", true},     // IPv6 回环同理
		{"", "https://b.example.com", true},                        // 未配置视为未知，不误报
		{"https://a.example.com", "", true},
	}
	for _, tc := range tests {
		if got := sameHeadscaleInstance(tc.a, tc.b); got != tc.want {
			t.Fatalf("sameHeadscaleInstance(%q,%q)=%v want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestGenerateHeadscalePreAuthKeySuccess(t *testing.T) {
	h, store := newHeadscaleTestEnv(t, "linux", true)
	putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})

	var cmds []string
	prev := execOnAgent
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		cmds = append(cmds, command)
		stdout := ""
		switch len(cmds) {
		case 1: // users create
			stdout = "User created\n"
		case 2: // users list -o json
			stdout = `[{"id":1,"name":"default"},{"id":7,"name":"watchman"}]`
		case 3: // preauthkeys create
			stdout = "hskey-auth-abcdefghijklmnopqrstuvwxyz012345\n"
		}
		return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte(stdout)}, nil
	}
	t.Cleanup(func() { execOnAgent = prev })

	w := callPreAuthKey(h, "app_hs", `{"user":"watchman","reusable":true,"expiry":"720h"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Data struct {
			Key       string `json:"key"`
			User      string `json:"user"`
			UserID    uint64 `json:"user_id"`
			Reusable  bool   `json:"reusable"`
			Expiry    string `json:"expiry"`
			Container string `json:"container"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.Key != "hskey-auth-abcdefghijklmnopqrstuvwxyz012345" {
		t.Fatalf("key = %q", body.Data.Key)
	}
	if body.Data.User != "watchman" || body.Data.UserID != 7 || !body.Data.Reusable || body.Data.Expiry != "720h" {
		t.Fatalf("unexpected meta: %+v", body.Data)
	}
	if body.Data.Container != "watchman-app-app_hs" {
		t.Fatalf("container = %q", body.Data.Container)
	}
	if len(cmds) != 3 {
		t.Fatalf("expected 3 exec calls, got %d: %v", len(cmds), cmds)
	}
	for i, want := range []string{"users create", "users list -o json", "preauthkeys create --user 7 --reusable --expiration '720h'"} {
		if !strings.Contains(cmds[i], want) {
			t.Fatalf("command %d missing %q:\n%s", i, want, cmds[i])
		}
	}
}

// 回归：headscale 往 stderr 写版本/弃用提示时，`users list -o json` 的 stdout 仍是
// 合法 JSON。此前把两个流拼起来再 Unmarshal，会误报「定位不到用户」502。
func TestGenerateHeadscalePreAuthKeyToleratesStderrNoise(t *testing.T) {
	h, store := newHeadscaleTestEnv(t, "linux", true)
	putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})

	var cmds []string
	prev := execOnAgent
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		cmds = append(cmds, command)
		res := &agentpb.ExecResult{ExitCode: 0}
		switch len(cmds) {
		case 1: // users create
			res.Stdout = []byte("User created\n")
		case 2: // users list -o json：stdout 干净，stderr 有噪音
			res.Stdout = []byte(`[{"id":7,"name":"watchman"}]`)
			res.Stderr = []byte("WARN: config key deprecated, please migrate\n")
		case 3: // preauthkeys create
			res.Stdout = []byte("hskey-auth-abcdefghijklmnopqrstuvwxyz012345\n")
			res.Stderr = []byte("WARN: using default policy\n")
		}
		return res, nil
	}
	t.Cleanup(func() { execOnAgent = prev })

	w := callPreAuthKey(h, "app_hs", `{"user":"watchman","expiry":"7d"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "hskey-auth-abcdefghijklmnopqrstuvwxyz012345") {
		t.Fatalf("body = %s", w.Body.String())
	}
	// 7d 必须换算成 168h 再交给 CLI（Go duration 没有 d 单位）。
	if !strings.Contains(cmds[2], "--expiration '168h'") {
		t.Fatalf("expiry was not normalized to hours:\n%s", cmds[2])
	}
	if !strings.Contains(w.Body.String(), `"expiry":"168h"`) {
		t.Fatalf("body = %s", w.Body.String())
	}
}

func TestGenerateHeadscalePreAuthKeyUserLookupFails(t *testing.T) {
	h, store := newHeadscaleTestEnv(t, "linux", true)
	putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})

	var cmds []string
	prev := execOnAgent
	execOnAgent = func(_ context.Context, _ *rpc.Hub, _, command string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
		cmds = append(cmds, command)
		stdout := "User created\n"
		if len(cmds) == 2 {
			// 用户没进列表（例如创建被静默拒绝）：必须停下，不能用错 ID 建密钥。
			stdout = `[{"id":1,"name":"default"}]`
		}
		return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte(stdout)}, nil
	}
	t.Cleanup(func() { execOnAgent = prev })

	w := callPreAuthKey(h, "app_hs", `{"user":"watchman"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	if len(cmds) != 2 {
		t.Fatalf("must not create a key after a failed lookup, cmds=%v", cmds)
	}
	if !strings.Contains(w.Body.String(), "定位不到用户") {
		t.Fatalf("body = %s", w.Body.String())
	}
}

func TestGenerateHeadscalePreAuthKeyFailure(t *testing.T) {
	t.Run("exec error returns 502", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			return nil, errors.New("agent disconnected")
		}
		t.Cleanup(func() { execOnAgent = prev })
		if w := callPreAuthKey(h, "app_hs", `{}`); w.Code != http.StatusBadGateway {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("non-zero exit surfaces stderr", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			return &agentpb.ExecResult{ExitCode: 1, Stderr: []byte("Error: cannot open database")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })
		w := callPreAuthKey(h, "app_hs", `{}`)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "cannot open database") {
			t.Fatalf("stderr not surfaced: %s", w.Body.String())
		}
	})

	t.Run("unparseable output returns 502", func(t *testing.T) {
		h, store := newHeadscaleTestEnv(t, "linux", true)
		putHeadscaleApp(t, store, &Application{SourceType: "template", TemplateID: "headscale"})
		prev := execOnAgent
		execOnAgent = func(_ context.Context, _ *rpc.Hub, _, _ string, _, _ int32, _ *logBuffer) (*agentpb.ExecResult, error) {
			return &agentpb.ExecResult{ExitCode: 0, Stdout: []byte("done\n")}, nil
		}
		t.Cleanup(func() { execOnAgent = prev })
		if w := callPreAuthKey(h, "app_hs", `{}`); w.Code != http.StatusBadGateway {
			t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
		}
	})
}

func TestHeadscaleHelpers(t *testing.T) {
	// truncateForError must slice by runes so multi-byte Chinese characters are never split.
	got := truncateForError("错误信息测试内容", 4)
	if !strings.HasPrefix(got, "错误信息") || !strings.HasSuffix(got, "…") {
		t.Fatalf("truncateForError rune split: got %q", got)
	}

	// parseHeadscaleUserID falls back to unique case-insensitive match.
	id, ok := parseHeadscaleUserID(`[{"id":9,"name":"alice"}]`, "Alice")
	if !ok || id != 9 {
		t.Fatalf("case-insensitive fallback: got (%d,%v) want (9,true)", id, ok)
	}
	// Ambiguous case-insensitive matches must be rejected.
	if _, ok := parseHeadscaleUserID(`[{"id":9,"name":"alice"},{"id":10,"name":"ALICE"}]`, "Alice"); ok {
		t.Fatal("ambiguous case-insensitive match must return false")
	}
}
