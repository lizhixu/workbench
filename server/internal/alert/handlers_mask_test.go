package alert

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"watchman/server/internal/auth"
)

func TestMaskWebhookURL(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"dingtalk", "https://oapi.dingtalk.com/robot/send?access_token=tok123", "https://oapi.dingtalk.com/********?********"},
		{"wecom", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k-secret", "https://qyapi.weixin.qq.com/********?********"},
		{"feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/hook-secret", "https://open.feishu.cn/********"},
		{"host only", "https://example.com", "https://example.com"},
		{"root path", "https://example.com/", "https://example.com"},
		{"trim spaces", "  https://example.com/x  ", "https://example.com/********"},
		{"empty", "", ""},
		{"no host", "not a url", "********"},
		{"parse error", "://bad", "********"},
		{"bad escape", "http://h/%zz", "********"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MaskWebhookURL(tc.in)
			if got != tc.want {
				t.Fatalf("MaskWebhookURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
			for _, secret := range []string{"tok123", "k-secret", "hook-secret"} {
				if strings.Contains(got, secret) {
					t.Fatalf("masked URL leaks %q: %q", secret, got)
				}
			}
		})
	}
}

func TestGetWebhookMasksByRole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const rawURL = "https://oapi.dingtalk.com/robot/send?access_token=tok123"
	store := newTestStore(t)
	if err := store.SetWebhook(WebhookConfig{Enabled: true, URL: rawURL, Secret: "s3cr3t"}); err != nil {
		t.Fatalf("SetWebhook: %v", err)
	}
	h := NewHandlers(store)

	// Implementation semantics: editors see the secret masked; viewers get it
	// blanked (not even its presence is revealed). Plaintext never leaks.
	cases := []struct {
		role       auth.Role
		wantURL    string
		wantSecret string
	}{
		{auth.RoleAdmin, rawURL, "********"},
		{auth.RoleOperator, rawURL, "********"},
		{auth.Role("viewer"), "https://oapi.dingtalk.com/********?********", ""},
		{auth.Role(""), "https://oapi.dingtalk.com/********?********", ""},
	}
	for _, tc := range cases {
		t.Run("role="+string(tc.role), func(t *testing.T) {
			r := gin.New()
			r.GET("/alerts/webhook", func(c *gin.Context) {
				c.Set("role", string(tc.role))
				c.Next()
			}, h.getWebhook)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/alerts/webhook", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
			}
			var resp struct {
				Data WebhookConfig `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Data.URL != tc.wantURL {
				t.Fatalf("url = %q, want %q", resp.Data.URL, tc.wantURL)
			}
			if resp.Data.Secret != tc.wantSecret {
				t.Fatalf("secret = %q, want %q", resp.Data.Secret, tc.wantSecret)
			}
			if strings.Contains(w.Body.String(), "s3cr3t") {
				t.Fatalf("response leaks secret: %s", w.Body.String())
			}
		})
	}
}

func TestEscapeMarkdown(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "admin", "admin"},
		{"html entities", "<font color=red>&", "&lt;font color=red&gt;&amp;"},
		{"emphasis", "*bold* _it_ ~s~", `\*bold\* \_it\_ \~s\~`},
		{"link", "[x](http://e.com)", `\[x\]\(http://e.com\)`},
		{"image", "![a](b)", `\!\[a\]\(b\)`},
		{"code heading table", "`c` # h | t", "\\`c\\` \\# h \\| t"},
		{"backslash", `a\b`, `a\\b`},
		{"newlines", "a\nb\r\nc", "a b  c"},
		{"multibyte", "管理员", "管理员"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EscapeMarkdown(tc.in); got != tc.want {
				t.Fatalf("EscapeMarkdown(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
