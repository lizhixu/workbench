package network

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ControlPlaneHealth is the result of probing a Headscale login server.
// Reachable means something answers on the address; IsHeadscale means the
// answer carried a Headscale fingerprint (see headscaleProbePaths).
type ControlPlaneHealth struct {
	ServerURL   string    `json:"server_url"`
	Reachable   bool      `json:"reachable"`
	IsHeadscale bool      `json:"is_headscale"`
	LatencyMs   int64     `json:"latency_ms,omitempty"`
	CheckedAt   time.Time `json:"checked_at"`
	Error       string    `json:"error,omitempty"`
}

// validateServerURL checks the shape of a Headscale login-server
// address. An empty value is allowed (no --login-server flag: the
// client falls back to the Tailscale SaaS control plane). Reachability
// is probeControlPlane's job, not this function's.
func validateServerURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("控制面地址格式不正确：%v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("控制面地址须以 http:// 或 https:// 开头")
	}
	if u.User != nil {
		return fmt.Errorf("控制面地址不能包含用户名或密码")
	}
	if u.Host == "" {
		return fmt.Errorf("控制面地址缺少主机名")
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("控制面地址不能包含路径（登录地址即为服务根地址）")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("控制面地址不能包含查询参数或锚点")
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		// No port present: the whole host is the hostname. A bare IPv6
		// literal (too many colons) is rejected as ambiguous, mirroring
		// validateAgentGRPCHost — use [::1]:18090 instead.
		if !strings.Contains(u.Host, ":") {
			host, port = u.Host, ""
		} else {
			return fmt.Errorf("控制面地址主机格式不正确（IPv6 请用 [::1]:18090 形式）")
		}
	}
	if host == "" {
		return fmt.Errorf("控制面地址主机名不能为空")
	}
	if strings.ContainsAny(host, " \t/") {
		return fmt.Errorf("控制面地址主机名包含非法字符")
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("控制面地址端口必须在 1~65535 之间")
		}
	}
	return nil
}

// headscaleProbePaths are the anonymous endpoints that positively identify a
// Headscale, tried in order; the first 200 wins.
//
// /health leads because it is version-independent: a live Headscale answers it
// with 200 regardless of the client capability version (verified against a
// running Headscale, which rejected both a bare /key and /key?v=68 with
// "unsupported client version"). It is the same path the deployment template's
// health check uses.
//
// /key is the Noise public-key endpoint tailscaled itself fetches without
// authentication. It only answers when the capability version comes in through
// ?v= — a bare GET /key returns 400 ("capability version must be set"), which
// is exactly why every real Headscale used to be reported as "reachable but
// not a Headscale". It stays as the fallback for builds without /health.
var headscaleProbePaths = []string{"/health", "/key?v=68"}

// probeControlPlane checks whether a Headscale login server answers.
// A TCP connect proves something listens on the address; the endpoints in
// headscaleProbePaths answer without authentication, so a 200 there proves
// the listener is a Headscale. Any HTTP response at all counts as reachable —
// a 403 from a fronting proxy still means the address answers; only the
// Headscale confirmation stays false.
//
// The probe never takes longer than the caller's context deadline;
// the TCP dial itself is capped at 3 seconds.
func probeControlPlane(ctx context.Context, serverURL string) ControlPlaneHealth {
	health := ControlPlaneHealth{ServerURL: serverURL, CheckedAt: time.Now()}
	u, err := url.Parse(serverURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		health.Error = "控制面地址格式不正确"
		return health
	}
	host := u.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		if u.Scheme == "http" {
			host = net.JoinHostPort(host, "80")
		} else {
			host = net.JoinHostPort(host, "443")
		}
	}

	start := time.Now()
	d := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		health.Error = dialErrorText(err)
		return health
	}
	health.LatencyMs = time.Since(start).Milliseconds()
	_ = conn.Close()
	health.Reachable = true

	base := strings.TrimRight(serverURL, "/")
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, path := range headscaleProbePaths {
		status, body, err := probeHTTPResponse(ctx, client, base+path)
		if err != nil || status != http.StatusOK {
			continue
		}
		if path == "/health" && !isHeadscaleHealthBody(body) {
			continue
		}
		health.IsHeadscale = true
		break
	}
	return health
}

// isHeadscaleHealthBody checks that a 200 /health payload carries a Headscale
// health signature rather than an arbitrary reverse-proxy/web-app "ok" body.
// Live Headscale returns {"databaseConnectivity":true}; older/test fixtures
// may return {"status":"Pass"}.
func isHeadscaleHealthBody(body []byte) bool {
	var obj map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(body), &obj); err != nil || len(obj) == 0 {
		return false
	}
	if _, ok := obj["databaseConnectivity"]; ok {
		return true
	}
	if st, ok := obj["status"].(string); ok && strings.EqualFold(strings.TrimSpace(st), "pass") {
		return true
	}
	return false
}

// probeHTTPResponse performs one anonymous GET and returns the status code and
// up to 4 KiB of the response body (draining any remainder for keep-alive reuse).
func probeHTTPResponse(ctx context.Context, client *http.Client, target string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, body, nil
}

// dialErrorText turns a dial failure into an actionable Chinese reason.
func dialErrorText(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝：目标端口无服务监听"
	case strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded"):
		return "连接超时：目标地址不可达或端口被防火墙拦截"
	case strings.Contains(msg, "no such host"):
		return "域名无法解析"
	default:
		return "连接失败：" + msg
	}
}

// joinFailureHint maps a raw `tailscale up` failure to a control-plane
// hint when the output shows the control key could not be fetched.
// Without this the operator only sees tailscale's own timeout text and
// has to guess whether the client or the control plane is at fault.
func joinFailureHint(detail string) string {
	low := strings.ToLower(detail)
	if strings.Contains(low, "control key") ||
		(strings.Contains(low, "fetch") && strings.Contains(low, "timed out")) ||
		strings.Contains(low, "connection refused") {
		return "控制面可能不可达：请先在控制面设置里检测登录服务器是否可用"
	}
	return ""
}
