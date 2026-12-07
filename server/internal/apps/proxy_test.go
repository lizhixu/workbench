package apps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/cert"
	"watchman/server/internal/network"
	"watchman/server/internal/rpc"
)

// TestResolveGatewayUpstream: 异地组网是网关模式的其中一条路径而非前置条件——
// 双方都在组网内走 100.x，否则直连应用主机的公网 IP，再回退内网 IP；绝不用
// 127.0.0.1（会指向网关自身造成流量黑洞）。
func TestResolveGatewayUpstream(t *testing.T) {
	cases := []struct {
		name                       string
		appMesh, gwMesh            string
		appPublicIP, appInternalIP string
		want                       string
		wantErr                    bool
	}{
		{
			name:    "both in mesh prefers overlay",
			appMesh: "100.64.0.5", gwMesh: "100.64.0.1",
			appPublicIP: "1.2.3.4", appInternalIP: "10.0.0.5",
			want: "100.64.0.5:8080",
		},
		{
			name:    "app in mesh but gateway not falls back to direct public",
			appMesh: "100.64.0.5", gwMesh: "",
			appPublicIP: "1.2.3.4", appInternalIP: "10.0.0.5",
			want: "1.2.3.4:8080",
		},
		{
			name:    "neither in mesh uses public IP",
			appMesh: "", gwMesh: "",
			appPublicIP: "1.2.3.4", appInternalIP: "10.0.0.5",
			want: "1.2.3.4:8080",
		},
		{
			name:    "no public IP falls back to internal",
			appMesh: "", gwMesh: "",
			appPublicIP: "", appInternalIP: "10.0.0.5",
			want: "10.0.0.5:8080",
		},
		{
			name:    "IPv6 public IP is bracketed for nginx",
			appMesh: "", gwMesh: "",
			appPublicIP: "2a13:9500:62:90::a", appInternalIP: "10.0.0.5",
			want: "[2a13:9500:62:90::a]:8080",
		},
		{
			name:    "IPv6 internal IP is bracketed",
			appMesh: "", gwMesh: "",
			appPublicIP: "", appInternalIP: "fd00::1",
			want: "[fd00::1]:8080",
		},
		{
			name:    "nothing resolvable errors instead of 127.0.0.1",
			appMesh: "", gwMesh: "",
			appPublicIP: "", appInternalIP: "",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		got, err := resolveGatewayUpstream(8080, tc.appMesh, tc.gwMesh, tc.appPublicIP, tc.appInternalIP)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: expected error, got upstream %q", tc.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
		if got == "127.0.0.1:8080" {
			t.Errorf("%s: upstream must never be loopback", tc.name)
		}
	}
}

// TestValidProxyDomain: the domain is interpolated verbatim into a root-
// written nginx server block, so anything outside strict hostname shape
// must be rejected.
func TestValidProxyDomain(t *testing.T) {
	valid := []string{
		"example.com",
		"api.example.com",
		"a-b.example.com",
		"app1.internal",
		"localhost",
		"x.co",
	}
	for _, d := range valid {
		if !validProxyDomain(d) {
			t.Errorf("validProxyDomain(%q) = false, want true", d)
		}
	}
	invalid := []string{
		"",
		"example.com; rm -rf /",
		"example.com\nserver_name evil",
		"exa mple.com",
		"example.com}",
		"${host}.example.com",
		"-lead.example.com",
		"trail-.example.com",
		"double..dot.com",
		".leading.com",
		"trailing.com.",
		"under_score.com",
		"UPPER.com", // caller lowercases first; raw upper is rejected
	}
	for _, d := range invalid {
		if validProxyDomain(d) {
			t.Errorf("validProxyDomain(%q) = true, want false", d)
		}
	}
}

// TestAppsForCertPush: renewal re-push target selection — identity first:
// an app binding whose CertID matches the renewed cert is always re-pushed.
// Legacy entries (empty CertID) fall back to deterministic FindByDomain.
// Target host is resolved per proxy mode: local → the app host, gateway → the recorded gateway host.
func TestAppsForCertPush(t *testing.T) {
	crt := &cert.Certificate{ID: "crt_target", Domains: []string{"api.example.com", "*.shop.org"}}
	apps := []*Application{
		{ID: "a1", Name: "local", HostID: "h1", ProxyDomains: []DomainBinding{{Domain: "api.example.com", CertID: "crt_target"}}, ProxyMode: "local"},
		{ID: "a2", Name: "gateway", HostID: "h2", ProxyDomains: []DomainBinding{{Domain: "www.shop.org", CertID: "crt_target"}}, ProxyMode: "gateway", ProxyGatewayHostID: "gw1"},
		{ID: "a3", Name: "unbound", HostID: "h3", ProxyDomains: nil, ProxyMode: "local"},
		{ID: "a4", Name: "unrelated", HostID: "h4", ProxyDomains: []DomainBinding{{Domain: "other.org", CertID: "crt_other"}}, ProxyMode: "local"},
		{ID: "a5", Name: "wildcard-other-cert", HostID: "h5", ProxyDomains: []DomainBinding{{Domain: "shop.org", CertID: "crt_other"}}, ProxyMode: "local"},
		{ID: "a6", Name: "gateway-no-host", HostID: "h6", ProxyDomains: []DomainBinding{{Domain: "api.example.com", CertID: "crt_target"}}, ProxyMode: "gateway", ProxyGatewayHostID: ""},
	}
	ph := NewProxyHandler(nil, nil, nil)
	got := ph.appsForCertPush(crt, apps)
	if len(got) != 3 {
		t.Fatalf("selected %d apps, want 3: %+v", len(got), got)
	}
	byID := map[string]repushTarget{}
	for _, tr := range got {
		byID[tr.app.ID] = tr
	}
	if byID["a1"].targetHost != "h1" {
		t.Errorf("local mode must target the app host, got %q", byID["a1"].targetHost)
	}
	if byID["a2"].targetHost != "gw1" {
		t.Errorf("gateway mode must target the gateway host, got %q", byID["a2"].targetHost)
	}
	if len(byID["a2"].bindings) != 1 || byID["a2"].bindings[0].Domain != "www.shop.org" {
		t.Errorf("domain must be normalized as bound, got %+v", byID["a2"].bindings)
	}
	if byID["a6"].targetHost != "h6" {
		t.Errorf("gateway without a recorded host falls back to the app host, got %q", byID["a6"].targetHost)
	}
	for _, id := range []string{"a3", "a4", "a5"} {
		if _, ok := byID[id]; ok {
			t.Errorf("app %s must not be selected (empty/unrelated/different cert)", id)
		}
	}
	// A nil certificate selects nothing.
	if ph.appsForCertPush(nil, apps) != nil {
		t.Error("nil certificate must select no apps")
	}
}

// TestRepushAppCertsGuards: the hub's OnRenewed callback fires with whatever
// wiring exists — nil cert / missing PEM / missing deps must all be silent
// no-ops instead of panicking inside the notify goroutine.
func TestRepushAppCertsGuards(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	ph.RepushAppCerts(nil)
	ph.RepushAppCerts(&cert.Certificate{Domains: []string{"a.example.com"}})
	ph.RepushAppCerts(&cert.Certificate{Domains: []string{"a.example.com"}, CertPEM: "x", KeyPEM: "y"})
	ph.RepushAppCerts(&cert.Certificate{Domains: []string{"a.example.com"}, CertPEM: "x", KeyPEM: "y"})
}

// TestUnbindProxyClearsGatewayHostID: unbinding must wipe the whole binding
// — the gateway host id included, or a stale id would survive into the next
// bind and mislead the app detail UI (and the renewal re-push host lookup).
func TestUnbindProxyClearsGatewayHostID(t *testing.T) {
	store := newTestStore(t)
	app := &Application{
		ID:                  "app_gw",
		Name:                "demo",
		HostID:              "h1",
		ProxyDomains:        []DomainBinding{{Domain: "www.example.com", CertID: "crt1"}},
		ProxyMode:           "gateway",
		ProxyUpstream:       "127.0.0.1:8080",
		ProxyUpstreamManual: true,
		ProxyGatewayHostID:  "gw1",
		Ports:               []PortMapping{{Host: 8080, Container: 80}},
	}
	if err := store.PutApp(app); err != nil {
		t.Fatalf("PutApp: %v", err)
	}
	// Offline registry: Hub() returns nil for every host, so the conf
	// removal loop skips — exactly the path a test environment exercises.
	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, store, nil)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	ph.Register(r.Group(""))
	req := httptest.NewRequest(http.MethodDelete, "/apps/app_gw/proxy", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("unbind: code = %d, body %s", w.Code, w.Body.String())
	}
	got, ok := store.GetApp("app_gw")
	if !ok {
		t.Fatal("app disappeared on unbind")
	}
	if len(got.ProxyDomains) != 0 || got.ProxyMode != "" || got.ProxyUpstream != "" || got.ProxyGatewayHostID != "" || got.ProxyUpstreamManual {
		t.Fatalf("unbind must clear the whole binding incl. gateway host and manual flag: %+v", got)
	}
}

// TestClassifyEnsureError: ensure failures the user can fix on the host (no
// docker / 80-443 occupied / pull failed) must map to their action hints;
// everything else must stay a non-sentinel error carrying a log excerpt so
// nothing is silently swallowed.
func TestClassifyEnsureError(t *testing.T) {
	sentinels := []error{errProxyDockerUnavailable, errProxyPortConflict, errProxyImagePull}
	cases := []struct {
		name        string
		exit        int32
		stdout      string
		stderr      string
		want        error
		wantExcerpt string
	}{
		{
			name: "docker binary missing",
			exit: proxyEnsureExitNoDocker, want: errProxyDockerUnavailable,
		},
		{
			name:   "daemon unreachable",
			exit:   proxyEnsureExitDaemonDown,
			stderr: "Cannot connect to the Docker daemon",
			want:   errProxyDockerUnavailable,
		},
		{
			name:   "pull access denied",
			exit:   proxyEnsureExitRunFailed,
			stderr: "Unable to find image 'nginx:alpine' locally\ndocker: pull access denied for nginx",
			want:   errProxyImagePull,
		},
		{
			name:   "registry timeout",
			exit:   proxyEnsureExitRunFailed,
			stderr: `docker: Error response from daemon: Get "https://registry-1.docker.io/v2/": dial tcp: i/o timeout`,
			want:   errProxyImagePull,
		},
		{
			name:   "port 80 conflict from nginx logs",
			exit:   proxyEnsureExitNotRunning,
			stdout: "STATUS=restarting\n2026/10/20 [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)",
			want:   errProxyPortConflict,
		},
		{
			name:   "port 443 conflict from nginx logs",
			exit:   proxyEnsureExitNotRunning,
			stdout: "STATUS=exited\nbind() to 0.0.0.0:443 failed (98: Address already in use)",
			want:   errProxyPortConflict,
		},
		{
			name:        "container death for another reason stays generic with log excerpt",
			exit:        proxyEnsureExitNotRunning,
			stdout:      "STATUS=exited\nnginx: [emerg] host not found in upstream",
			wantExcerpt: "host not found in upstream",
		},
		{
			name:        "docker run failure unrelated to pull stays generic",
			exit:        proxyEnsureExitRunFailed,
			stderr:      "docker: error response from daemon: driver failed",
			wantExcerpt: "driver failed",
		},
		{
			name:        "mkdir permission denied stays generic",
			exit:        proxyEnsureExitMkdirFailed,
			stderr:      "mkdir: cannot create directory '/opt/apps/nginx': Permission denied",
			wantExcerpt: "Permission denied",
		},
		{
			name:        "no output at all still errors with exit code",
			exit:        7,
			wantExcerpt: "exit 7",
		},
	}
	for _, tc := range cases {
		err := classifyEnsureError(tc.exit, tc.stdout, tc.stderr)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		if tc.want != nil {
			if !errors.Is(err, tc.want) {
				t.Errorf("%s: got %q, want sentinel %q", tc.name, err, tc.want)
			}
			continue
		}
		for _, s := range sentinels {
			if errors.Is(err, s) {
				t.Errorf("%s: generic failure must not classify as %q, got %q", tc.name, s, err)
			}
		}
		if tc.wantExcerpt != "" && !strings.Contains(err.Error(), tc.wantExcerpt) {
			t.Errorf("%s: error must carry the log excerpt %q, got %q", tc.name, tc.wantExcerpt, err)
		}
	}
	// Long logs are truncated so the API response stays readable.
	long := strings.Repeat("x", 400)
	err := classifyEnsureError(proxyEnsureExitNotRunning, long, "")
	if len(err.Error()) > 260 {
		t.Errorf("log excerpt must be truncated to ~200 chars, got %d", len(err.Error()))
	}
}

// TestProxyEnsureScripts: the check/run scripts must carry the exact container
// name, both :ro mounts, host networking and the managed label — a drift here
// is the difference between a healthy proxy and a silent traffic blackhole.
func TestProxyEnsureScripts(t *testing.T) {
	check := proxyEnsureCheckScript()
	run := proxyEnsureRunScript()
	for _, s := range []string{check, run} {
		if !strings.Contains(s, nginxContainer) {
			t.Errorf("script must reference the container const %q:\n%s", nginxContainer, s)
		}
	}
	for _, want := range []string{
		"mkdir -p " + proxyConfigDir + " " + proxyCertDir,
		"command -v docker",
		"docker info",
		"{{.State.Status}}",
		"{{range .Mounts}}",
	} {
		if !strings.Contains(check, want) {
			t.Errorf("check script must contain %q:\n%s", want, check)
		}
	}
	for _, want := range []string{
		"docker rm -f " + nginxContainer,
		"--network host",
		"--label watchman.managed=proxy",
		"--restart unless-stopped",
		proxyConfigDir + ":/etc/nginx/conf.d:ro",
		proxyCertDir + ":/opt/apps/nginx/certs:ro",
		"nginx:alpine",
		"docker logs --tail 30 " + nginxContainer,
	} {
		if !strings.Contains(run, want) {
			t.Errorf("run script must contain %q:\n%s", want, run)
		}
	}
	// Host networking binds 80/443 directly; a -p mapping would double-bind
	// or drift out of sync with the host network decision.
	if strings.Contains(run, " -p ") {
		t.Errorf("run script must not publish ports under --network host:\n%s", run)
	}
	// The reserved name must stay out of the user app namespace.
	if strings.HasPrefix(nginxContainer, "watchman-app-") {
		t.Errorf("proxy container %q must not live in the user app namespace", nginxContainer)
	}
}

// TestProxyContainerHealthy: only running + both mounts present counts as
// healthy; stopped, mis-mounted or hand-recreated containers trigger a rebuild.
func TestProxyContainerHealthy(t *testing.T) {
	healthy := "running|" + proxyConfigDir + ":/etc/nginx/conf.d;" + proxyCertDir + ":/opt/apps/nginx/certs;"
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{"healthy", healthy, true},
		{"stopped", strings.Replace(healthy, "running", "exited", 1), false},
		{"restarting after crash loop", strings.Replace(healthy, "running", "restarting", 1), false},
		{"conf mount missing", "running|" + proxyCertDir + ":/opt/apps/nginx/certs;", false},
		{"cert mount missing", "running|" + proxyConfigDir + ":/etc/nginx/conf.d;", false},
		{"no separator", "running", false},
		{"empty", "", false},
		{"wrong mount target", "running|/opt/apps/nginx/conf.d:/etc/nginx/sites-enabled;", false},
	}
	for _, tc := range cases {
		if got := proxyContainerHealthy(tc.out); got != tc.want {
			t.Errorf("%s: proxyContainerHealthy(%q) = %v, want %v", tc.name, tc.out, got, tc.want)
		}
	}
}

// TestBindProxyRejectsWindowsHost: the ensure scripts assume a Linux host
// (docker run --network host, /opt paths); a Windows nginx host must get an
// explicit 400 before any docker exec or ACME issuance is attempted.
func TestBindProxyRejectsWindowsHost(t *testing.T) {
	store := newTestStore(t)
	// Register a Windows agent so both Hub() and GetAgent() resolve — the
	// bind must stop at the OS guard, never reach the ensure exec. The app's
	// HostID is the agent id (same as production data), known only after
	// registration, so the app is stored after.
	reg := rpc.NewRegistry(t.TempDir(), nil)
	token := reg.IssueEnrollToken()
	_, regResp, err := reg.Register(context.Background(), &agentpb.RegisterRequest{
		EnrollToken: token,
		Os:          "windows",
		Hostname:    "winbox",
	}, "")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := store.PutApp(&Application{
		ID: "app_win", Name: "demo", HostID: regResp.GetAgentId(),
		Ports: []PortMapping{{Host: 8080, Container: 80}},
	}); err != nil {
		t.Fatalf("PutApp: %v", err)
	}

	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("c1", []string{"x.example.com"}, "mock-cert", "mock-key")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	NewProxyHandler(reg, store, hub).Register(r.Group(""))
	req := httptest.NewRequest(http.MethodPut, "/apps/app_win/proxy",
		strings.NewReader(`{"domains":[{"domain":"x.example.com","cert_id":"c1"}],"mode":"local"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bind on Windows host: code = %d, want 400, body %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Linux") {
		t.Errorf("error must state the Linux-only limitation, body %s", w.Body.String())
	}
}

// TestBindProxyValidation: bind auto-resolves an omitted cert_id to the best
// usable covering certificate, and rejects non-existent certs, non-covering
// certs, certs without key material, and duplicate domains in the request —
// always before touching any host, so a rejected request must leave the stored
// binding untouched. A domain without a certificate is NOT a rejection anymore:
// it is bound over plain HTTP (covered by TestResolveProxyCerts and the async
// bind tests), and reaching the host stage without an agent yields 503.
func TestBindProxyValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newTestStore(t)
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("crt_example", []string{"example.com", "*.example.com"}, "mock-cert", "mock-key")
	_ = hub.StoreCertForTest("crt_nokey", []string{"nokey.com"}, "mock-cert", "")

	app := &Application{
		ID:     "app1",
		Name:   "app-one",
		HostID: "h1",
		Ports:  []PortMapping{{Host: 8080, Container: 80}},
	}
	if err := store.PutApp(app); err != nil {
		t.Fatalf("PutApp: %v", err)
	}

	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, store, hub)
	r := gin.New()
	ph.Register(r.Group(""))

	cases := []struct {
		name       string
		body       string
		wantCode   int
		wantSubstr string
	}{
		{
			name:       "empty domains",
			body:       `{"domains":[]}`,
			wantCode:   http.StatusBadRequest,
			wantSubstr: "至少绑定一个域名",
		},
		{
			name:       "duplicate domain in request",
			body:       `{"domains":[{"domain":"sub.example.com","cert_id":"crt_example"},{"domain":"sub.example.com","cert_id":"crt_example"}]}`,
			wantCode:   http.StatusBadRequest,
			wantSubstr: "在请求中重复",
		},
		{
			name:       "cert does not exist",
			body:       `{"domains":[{"domain":"sub.example.com","cert_id":"nonexistent"}]}`,
			wantCode:   http.StatusBadRequest,
			wantSubstr: "指定的证书不存在",
		},
		{
			name:       "cert does not cover domain",
			body:       `{"domains":[{"domain":"other.org","cert_id":"crt_example"}]}`,
			wantCode:   http.StatusBadRequest,
			wantSubstr: "所选证书不覆盖域名",
		},
		{
			name:       "cert missing key material",
			body:       `{"domains":[{"domain":"nokey.com","cert_id":"crt_nokey"}]}`,
			wantCode:   http.StatusConflict,
			wantSubstr: "证书材料缺失",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/apps/app1/proxy", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d, body = %s", w.Code, tc.wantCode, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantSubstr) {
				t.Fatalf("body %s does not contain %q", w.Body.String(), tc.wantSubstr)
			}
		})
	}
	// Every case is rejected before any host write, so nothing may land on the
	// stored app — a partially persisted binding would point nginx at a vhost
	// whose certificate files were never pushed.
	if got, ok := store.GetApp("app1"); !ok {
		t.Fatalf("GetApp: app not found")
	} else if len(got.ProxyDomains) != 0 || got.ProxyMode != "" || got.ProxyUpstream != "" {
		t.Errorf("rejected bind must persist nothing, got domains=%+v mode=%q upstream=%q",
			got.ProxyDomains, got.ProxyMode, got.ProxyUpstream)
	}
}

// TestBindProxyCrossAppConflict: binding a domain already bound by another app
// must return 409 Conflict.
func TestBindProxyCrossAppConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newTestStore(t)
	_ = store.PutApp(&Application{
		ID:           "app_existing",
		Name:         "ExistingApp",
		HostID:       "h1",
		ProxyDomains: []DomainBinding{{Domain: "clash.example.com", CertID: "crt1"}},
	})
	_ = store.PutApp(&Application{
		ID:     "app_new",
		Name:   "NewApp",
		HostID: "h1",
	})
	reg := rpc.NewRegistry(t.TempDir(), nil)
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("crt1", []string{"clash.example.com"}, "mock-cert", "mock-key")

	ph := NewProxyHandler(reg, store, hub)
	r := gin.New()
	ph.Register(r.Group(""))

	req := httptest.NewRequest(http.MethodPut, "/apps/app_new/proxy",
		strings.NewReader(`{"domains":[{"domain":"clash.example.com","cert_id":"crt1"}],"mode":"local"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409, body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "ExistingApp") {
		t.Fatalf("expected conflict message mentioning ExistingApp, got %s", w.Body.String())
	}
}

// TestRenderVhosts: renderVhosts generates an 80 redirect and 443 proxy server
// block for each domain when ForceHTTPS is on.
func TestRenderVhosts(t *testing.T) {
	bindings := []DomainBinding{
		{Domain: "a.example.com", CertID: "c1", ForceHTTPS: true},
		{Domain: "b.example.com", CertID: "c2", ForceHTTPS: true},
	}
	conf := renderVhosts(bindings, "127.0.0.1:8080", true, false)
	for _, d := range []string{"a.example.com", "b.example.com"} {
		if !strings.Contains(conf, "server_name "+d+";") {
			t.Errorf("conf must declare server_name %s:\n%s", d, conf)
		}
		if !strings.Contains(conf, proxyCertDir+"/"+d+".crt;") {
			t.Errorf("conf must reference cert for %s:\n%s", d, conf)
		}
		if !strings.Contains(conf, proxyCertDir+"/"+d+".key;") {
			t.Errorf("conf must reference key for %s:\n%s", d, conf)
		}
	}
	if !strings.Contains(conf, "proxy_pass http://127.0.0.1:8080;") {
		t.Errorf("conf must proxy_pass to upstream:\n%s", conf)
	}
	if !strings.Contains(conf, "Upgrade $http_upgrade;") {
		t.Errorf("websocket enabled must include Upgrade header:\n%s", conf)
	}
	if got := strings.Count(conf, "return 301 https://$host$request_uri;"); got != 2 {
		t.Errorf("forced domains must render one 301 each, got %d:\n%s", got, conf)
	}
}

// TestRenderVhostsForceHTTPS: a domain with ForceHTTPS off serves the app
// directly over plain HTTP on :80 instead of redirecting, and the two
// bindings in one file stay independent.
func TestRenderVhostsForceHTTPS(t *testing.T) {
	bindings := []DomainBinding{
		{Domain: "a.example.com", CertID: "c1", ForceHTTPS: true},
		{Domain: "b.example.com", CertID: "c2", ForceHTTPS: false},
	}
	conf := renderVhosts(bindings, "127.0.0.1:8080", true, false)
	if got := strings.Count(conf, "return 301 https://$host$request_uri;"); got != 1 {
		t.Errorf("exactly one forced domain must render a 301, got %d:\n%s", got, conf)
	}
	// Three proxy locations: a's :443, b's :80 and b's :443.
	if got := strings.Count(conf, "proxy_pass http://127.0.0.1:8080;"); got != 3 {
		t.Errorf("proxy_pass count = %d, want 3:\n%s", got, conf)
	}
	if !strings.Contains(conf, "proxy_set_header X-Forwarded-Proto http;") {
		t.Errorf("plain :80 vhost must advertise proto http:\n%s", conf)
	}
	if !strings.Contains(conf, "proxy_set_header X-Forwarded-Proto https;") {
		t.Errorf(":443 vhost must advertise proto https:\n%s", conf)
	}
	// The plain :80 vhost gets the same upload body limit as :443.
	if got := strings.Count(conf, "client_max_body_size 64m;"); got != 3 {
		t.Errorf("client_max_body_size count = %d, want 3:\n%s", got, conf)
	}
	// The 301 must sit in a's :80 block, not b's: the conf order is a's :80,
	// a's :443, b's :80, b's :443, so the first server block is a's.
	first := strings.Index(conf, "server {")
	second := strings.Index(conf[first+1:], "server {")
	if first < 0 || second < 0 || !strings.Contains(conf[first:first+second], "return 301") {
		t.Errorf("first :80 block must carry the 301:\n%s", conf)
	}

	// Websocket off: neither the plain :80 nor the :443 block upgrades.
	plain := renderVhosts([]DomainBinding{{Domain: "c.example.com", CertID: "c3"}}, "127.0.0.1:8080", false, false)
	if strings.Contains(plain, "Upgrade $http_upgrade;") {
		t.Errorf("websocket off must not emit Upgrade headers:\n%s", plain)
	}
	if !strings.Contains(plain, "proxy_pass http://127.0.0.1:8080;") {
		t.Errorf("unforced domain must still proxy on :80:\n%s", plain)
	}
}

// TestRenderVhostsHTTPOnly pins the no-HTTPS binding: a domain without a
// certificate renders a single :80 server block (no 443 listener, no cert
// paths), and force_https is ignored rather than redirecting to an HTTPS
// endpoint that does not exist. Mixed sets keep :443 for cert-bearing domains.
func TestRenderVhostsHTTPOnly(t *testing.T) {
	off := false
	conf := renderVhosts([]DomainBinding{
		{Domain: "plain.example.com", HTTPS: &off, ForceHTTPS: true},
		{Domain: "tls.example.com", CertID: "c1"},
	}, "127.0.0.1:8080", false, false)
	if strings.Contains(conf[:strings.Index(conf, "tls.example.com")], "listen 443") {
		t.Errorf("HTTP-only domain must not listen on 443:\n%s", conf)
	}
	if strings.Contains(conf[:strings.Index(conf, "tls.example.com")], "return 301") {
		t.Errorf("force_https without a certificate must not redirect:\n%s", conf)
	}
	if strings.Contains(conf[:strings.Index(conf, "tls.example.com")], "ssl_certificate") {
		t.Errorf("HTTP-only domain must not reference cert files:\n%s", conf)
	}
	if !strings.Contains(conf, "listen 443 ssl;") || !strings.Contains(conf, "ssl_certificate /opt/apps/nginx/certs/tls.example.com.crt;") {
		t.Errorf("cert-bearing domain must still serve :443:\n%s", conf)
	}
	if got := strings.Count(conf, "proxy_pass http://127.0.0.1:8080;"); got != 3 {
		t.Errorf("proxy_pass count = %d, want 3 (HTTP-only domain once + TLS domain on :80/:443):\n%s", got, conf)
	}
}

// TestRenderVhostsIPv6: on a host that reported IPv6 addresses each server
// block listens on both stacks; IPv4-only hosts render no [::] line at all,
// so nginx never fails to start on a kernel with IPv6 disabled.
func TestRenderVhostsIPv6(t *testing.T) {
	off := false
	bindings := []DomainBinding{
		{Domain: "plain.example.com", HTTPS: &off},
		{Domain: "tls.example.com", CertID: "c1"},
	}
	dual := renderVhosts(bindings, "127.0.0.1:8080", false, true)
	if got := strings.Count(dual, "listen [::]:80;"); got != 2 {
		t.Errorf("[::]:80 count = %d, want 2 (one per domain):\n%s", got, dual)
	}
	if got := strings.Count(dual, "listen [::]:443 ssl;"); got != 1 {
		t.Errorf("[::]:443 count = %d, want 1 (TLS domain only):\n%s", got, dual)
	}
	if !strings.Contains(dual, "listen 80;") || !strings.Contains(dual, "listen 443 ssl;") {
		t.Errorf("dual-stack render must keep the IPv4 listen lines:\n%s", dual)
	}
	// The HTTP-only domain's block must not gain a 443 listener of either
	// stack: it ends where the TLS domain's block begins.
	head := dual[:strings.Index(dual, "tls.example.com")]
	if strings.Contains(head, "listen 443") || strings.Contains(head, "[::]:443") {
		t.Errorf("HTTP-only domain must not listen on 443:\n%s", dual)
	}
	v4only := renderVhosts(bindings, "127.0.0.1:8080", false, false)
	if strings.Contains(v4only, "[::]") {
		t.Errorf("ipv6=false must not render any IPv6 listen line:\n%s", v4only)
	}
}

// TestBuildAcmeForwardVhostIPv6: the temporary HTTP-01 forward vhost needs
// the same dual-stack treatment, or the CA's IPv6 challenge fetch finds
// nothing listening on an IPv6-only serving host.
func TestBuildAcmeForwardVhostIPv6(t *testing.T) {
	dual := buildAcmeForwardVhost([]string{"api.example.com"}, "https://panel.example.com", "", false, true)
	if !strings.Contains(dual, "listen 80;") || !strings.Contains(dual, "listen [::]:80;") {
		t.Errorf("ipv6 forward vhost must listen on both stacks:\n%s", dual)
	}
	v4only := buildAcmeForwardVhost([]string{"api.example.com"}, "https://panel.example.com", "", false, false)
	if strings.Contains(v4only, "[::]") {
		t.Errorf("ipv6=false forward vhost must not render any IPv6 listen line:\n%s", v4only)
	}
}

// TestValidProxyUpstream: a manual upstream is interpolated verbatim into a
// root-written nginx config, so only IP/hostname:port survives — anything
// carrying shell/nginx metacharacters must be rejected before render.
func TestValidProxyUpstream(t *testing.T) {
	valid := []string{
		"127.0.0.1:8080",
		"100.64.0.5:9000",
		"1.2.3.4:1",
		"1.2.3.4:65535",
		"app.internal:8080",
		"[::1]:8080",
	}
	for _, u := range valid {
		if !validProxyUpstream(u) {
			t.Errorf("validProxyUpstream(%q) = false, want true", u)
		}
	}
	invalid := []string{
		"",
		"127.0.0.1",
		"127.0.0.1:",
		":8080",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"127.0.0.1:abc",
		"127.0.0.1:+8080",
		"127.0.0.1:+80",
		"127.0.0.1:8080; rm -rf /",
		"127.0.0.1:8080}",
		"127.0.0.1:8080\nserver_name evil",
		"ho st:8080",
		"example.com:8080#foo",
		"example.com:8080$var",
		"a:b:c:8080",
		"-lead.example.com:8080",
		"double..dot.com:8080",
	}
	for _, u := range invalid {
		if validProxyUpstream(u) {
			t.Errorf("validProxyUpstream(%q) = true, want false", u)
		}
	}
}

// TestGatewayStoredUpstreamWasComputed: the sync-time rule that tells a
// computed gateway upstream (still naming the previous app host) apart from
// a manual override that must survive a migration.
func TestGatewayStoredUpstreamWasComputed(t *testing.T) {
	cases := []struct {
		name                            string
		stored                          string
		oldMesh, oldPublic, oldInternal string
		firstPort                       int
		want                            bool
	}{
		{"computed mesh ip", "100.64.0.5:8080", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, true},
		{"computed public ip", "1.2.3.4:8080", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, true},
		{"computed internal ip", "10.0.0.5:8080", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, true},
		{"manual port differs from published", "100.64.0.5:9000", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, false},
		{"manual host unrelated to old host", "203.0.113.9:8080", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, false},
		{"old host offline yields no match", "100.64.0.5:8080", "", "", "", 8080, false},
		{"empty stored", "", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, false},
		{"unparseable stored", "not-an-upstream", "100.64.0.5", "1.2.3.4", "10.0.0.5", 8080, false},
	}
	for _, tc := range cases {
		got := gatewayStoredUpstreamWasComputed(tc.stored, tc.oldMesh, tc.oldPublic, tc.oldInternal, tc.firstPort)
		if got != tc.want {
			t.Errorf("%s: gatewayStoredUpstreamWasComputed(%q) = %v, want %v", tc.name, tc.stored, got, tc.want)
		}
	}
}

// TestSyncUpstreamPreservesManual: syncUpstream keeps a stored upstream
// (local always; gateway when it is not the old host's computed value) and
// falls back to defaultUpstream only for empty/malformed stored values.
func TestSyncUpstreamPreservesManual(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	local := &Application{ID: "a1", HostID: "h1", ProxyUpstream: "127.0.0.1:9000", Ports: []PortMapping{{Host: 8080, Container: 80}}}
	got, err := ph.syncUpstream(local, "local", "", "h0")
	if err != nil || got != "127.0.0.1:9000" {
		t.Errorf("local manual upstream: got %q, err %v, want 127.0.0.1:9000", got, err)
	}
	gw := &Application{ID: "a2", HostID: "h2", ProxyUpstream: "203.0.113.9:8080", Ports: []PortMapping{{Host: 8080, Container: 80}}}
	got, err = ph.syncUpstream(gw, "gateway", "gw1", "h0")
	if err != nil || got != "203.0.113.9:8080" {
		t.Errorf("gateway manual upstream: got %q, err %v, want 203.0.113.9:8080", got, err)
	}
	empty := &Application{ID: "a3", HostID: "h3", Ports: []PortMapping{{Host: 8080, Container: 80}}}
	got, err = ph.syncUpstream(empty, "local", "", "h0")
	if err != nil || got != "127.0.0.1:8080" {
		t.Errorf("local empty upstream: got %q, err %v, want 127.0.0.1:8080", got, err)
	}
}

// TestSyncUpstreamManualFlag: a gateway upstream flagged manual survives
// even when it names the old host on the first published port — the exact
// collision the old-host heuristic would otherwise recompute away. The
// old host's mesh IP is seeded through the network store so the heuristic
// would fire for an unflagged record; the unflagged twin must instead
// attempt recomputation (here it errors: nothing else resolves).
func TestSyncUpstreamManualFlag(t *testing.T) {
	ns, err := network.NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("network store: %v", err)
	}
	if err := ns.SetNodeStatus(network.NodeStatus{HostID: "h0", IP: "100.64.0.5"}); err != nil {
		t.Fatalf("SetNodeStatus: %v", err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, nil, nil)
	ph.SetNetworkStore(ns)
	manual := &Application{ID: "a1", HostID: "h2", ProxyUpstream: "100.64.0.5:8080", ProxyUpstreamManual: true, Ports: []PortMapping{{Host: 8080, Container: 80}}}
	got, err := ph.syncUpstream(manual, "gateway", "gw1", "h0")
	if err != nil || got != "100.64.0.5:8080" {
		t.Errorf("manual gateway upstream: got %q, err %v, want 100.64.0.5:8080", got, err)
	}
	legacy := &Application{ID: "a2", HostID: "h2", ProxyUpstream: "100.64.0.5:8080", Ports: []PortMapping{{Host: 8080, Container: 80}}}
	if got, err := ph.syncUpstream(legacy, "gateway", "gw1", "h0"); err == nil {
		t.Errorf("legacy gateway upstream naming old host must recompute, got %q without error", got)
	}
}

// TestFirstComposePublishedPort: the proxy upstream for a raw_compose app
// comes from the compose file itself (the app's Ports list is normally
// empty — the form ports do not apply to compose deploys). Services are
// scanned in name order; the first usable published host port wins.
func TestFirstComposePublishedPort(t *testing.T) {
	compose := func(body string) *Application {
		return &Application{ID: "a1", SourceType: "raw_compose", ComposeContent: body}
	}
	cases := []struct {
		name string
		app  *Application
		want int
	}{
		{"short host:container", compose("services:\n  certimate:\n    image: certimate/certimate:latest\n    ports:\n      - 8090:8090\n"), 8090},
		{"short ip:host:container", compose("services:\n  web:\n    image: nginx\n    ports:\n      - 127.0.0.1:9000:80\n"), 9000},
		{"short with protocol suffix", compose("services:\n  web:\n    image: nginx\n    ports:\n      - 8090:8090/tcp\n"), 8090},
		{"bare container port skipped", compose("services:\n  web:\n    image: nginx\n    ports:\n      - 8090\n"), 0},
		{"range skipped", compose("services:\n  web:\n    image: nginx\n    ports:\n      - 8090-8091:8090-8091\n"), 0},
		{"long syntax published", compose("services:\n  web:\n    image: nginx\n    ports:\n      - target: 80\n        published: 8081\n        protocol: tcp\n"), 8081},
		{"long syntax without published", compose("services:\n  web:\n    image: nginx\n    ports:\n      - target: 80\n"), 0},
		{"services in name order", compose("services:\n  zsvc:\n    image: a\n    ports:\n      - 9000:90\n  asvc:\n    image: b\n    ports:\n      - 7000:70\n"), 7000},
		{"first usable wins within service", compose("services:\n  web:\n    image: nginx\n    ports:\n      - 8090\n      - 8081:81\n"), 8081},
		{"invalid yaml", compose("services: [unclosed"), 0},
		{"empty compose", compose(""), 0},
		{"nil app", nil, 0},
	}
	for _, tc := range cases {
		if got := firstComposePublishedPort(tc.app); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	// Ports list still wins over the compose file when present.
	withPorts := compose("services:\n  web:\n    image: nginx\n    ports:\n      - 8090:8090\n")
	withPorts.Ports = []PortMapping{{Host: 3000, Container: 80}}
	if got := firstPublishedPort(withPorts); got != 3000 {
		t.Errorf("form ports win over compose: got %d, want 3000", got)
	}
}

// TestDefaultUpstreamComposePort: a raw_compose app with no Ports list gets
// its local upstream from the compose file instead of the 8080 fallback.
func TestDefaultUpstreamComposePort(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	app := &Application{
		ID: "app_c1641ea6306f1a92", HostID: "h1", SourceType: "raw_compose",
		ComposeContent: "services:\n  certimate:\n    image: certimate/certimate:latest\n    ports:\n      - 8090:8090\n",
	}
	got, err := ph.defaultUpstream(app, "local", "")
	if err != nil || got != "127.0.0.1:8090" {
		t.Errorf("local compose upstream: got %q, err %v, want 127.0.0.1:8090", got, err)
	}
	plain := &Application{ID: "a2", HostID: "h1"}
	got, err = ph.defaultUpstream(plain, "local", "")
	if err != nil || got != "127.0.0.1:8080" {
		t.Errorf("no-port fallback: got %q, err %v, want 127.0.0.1:8080", got, err)
	}
}

// TestSyncUpstreamRepairsFallbackSentinel: a stored non-manual
// 127.0.0.1:8080 is the "no port was known" sentinel, not a choice — the
// next local sync recomputes it once the compose file yields a real port.
// Manual values, genuinely-8080 apps and non-sentinel stored values are
// untouched.
func TestSyncUpstreamRepairsFallbackSentinel(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	compose8090 := "services:\n  certimate:\n    image: certimate/certimate:latest\n    ports:\n      - 8090:8090\n"
	compose8080 := "services:\n  web:\n    image: nginx\n    ports:\n      - 8080:80\n"
	cases := []struct {
		name string
		app  *Application
		want string
	}{
		{"sentinel repaired from compose", &Application{ID: "a1", HostID: "h1", SourceType: "raw_compose", ComposeContent: compose8090, ProxyUpstream: "127.0.0.1:8080"}, "127.0.0.1:8090"},
		{"manual sentinel kept", &Application{ID: "a2", HostID: "h1", SourceType: "raw_compose", ComposeContent: compose8090, ProxyUpstream: "127.0.0.1:8080", ProxyUpstreamManual: true}, "127.0.0.1:8080"},
		{"genuine 8080 unchanged", &Application{ID: "a3", HostID: "h1", SourceType: "raw_compose", ComposeContent: compose8080, ProxyUpstream: "127.0.0.1:8080"}, "127.0.0.1:8080"},
		{"non-sentinel stored kept", &Application{ID: "a4", HostID: "h1", SourceType: "raw_compose", ComposeContent: compose8090, ProxyUpstream: "127.0.0.1:9000"}, "127.0.0.1:9000"},
		{"no port anywhere keeps sentinel", &Application{ID: "a5", HostID: "h1", ProxyUpstream: "127.0.0.1:8080"}, "127.0.0.1:8080"},
	}
	for _, tc := range cases {
		got, err := ph.syncUpstream(tc.app, "local", "", "")
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, err %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

// TestReloadFailureImplicatesApp: compensation after a failed nginx -t must
// only fire when the output names this app's conf or cert files — another
// app's broken conf must not delete this app's good binding.
func TestReloadFailureImplicatesApp(t *testing.T) {
	conf := "/opt/apps/nginx/conf.d/watchman-app1.conf"
	cases := []struct {
		name   string
		output string
		pushed []string
		want   bool
	}{
		{"own conf full path", "nginx: [emerg] unexpected end in /opt/apps/nginx/conf.d/watchman-app1.conf:12", nil, true},
		{"own conf basename", "nginx: [emerg] directive error in watchman-app1.conf:3", nil, true},
		{"own cert missing", "nginx: [emerg] cannot load certificate \"/opt/apps/nginx/certs/a.example.com.crt\"", []string{"a.example.com"}, true},
		{"other app conf", "nginx: [emerg] unexpected end in /opt/apps/nginx/conf.d/watchman-app2.conf:12", []string{"a.example.com"}, false},
		{"other app cert", "nginx: [emerg] cannot load certificate \"/opt/apps/nginx/certs/b.example.com.crt\"", []string{"a.example.com"}, false},
		{"generic no file", "nginx: [emerg] unknown directive \"foo\"", []string{"a.example.com"}, false},
		{"empty output", "", []string{"a.example.com"}, false},
	}
	for _, tc := range cases {
		if got := reloadFailureImplicatesApp(tc.output, conf, tc.pushed); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestRenderVhostsWebsocketFlag: the stored ProxyWebSocket choice (not a
// hardcoded true) decides whether Upgrade/Connection headers render — a
// migration must not silently flip websocket support on.
func TestRenderVhostsWebsocketFlag(t *testing.T) {
	bindings := []DomainBinding{{Domain: "a.example.com", CertID: "c1"}}
	off := renderVhosts(bindings, "127.0.0.1:8080", false, false)
	if strings.Contains(off, "Upgrade $http_upgrade;") {
		t.Errorf("websocket=false must not render Upgrade header:\n%s", off)
	}
	on := renderVhosts(bindings, "127.0.0.1:8080", true, false)
	if !strings.Contains(on, "Upgrade $http_upgrade;") {
		t.Errorf("websocket=true must render Upgrade header:\n%s", on)
	}
}

// TestProxyUnbindScriptQuotesPaths: stored domains predate strict bind-time
// validation, so the unbind rm command must quote every path — a legacy
// dirty domain must never break out of the command.
func TestProxyUnbindScriptQuotesPaths(t *testing.T) {
	app := &Application{ID: "app1", ProxyDomains: []DomainBinding{{Domain: "a.example.com", CertID: "c1"}}}
	script := proxyUnbindScript(app, "/opt/apps/nginx/conf.d/watchman-app1.conf")
	for _, want := range []string{
		"'/opt/apps/nginx/conf.d/watchman-app1.conf'",
		"'/opt/apps/nginx/certs/a.example.com.crt'",
		"'/opt/apps/nginx/certs/a.example.com.key'",
		"docker exec watchman-proxy-nginx nginx -s reload",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("unbind script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "|| true") {
		t.Errorf("unbind script must not mask the reload result with || true:\n%s", script)
	}
}

// TestResolveProxyCerts: an empty cert_id means auto — the binding is
// materialized with the concrete ID of the best usable covering certificate,
// while every uncovered/unusable domain is collected into one missing list so
// the caller can batch-issue them. Explicit IDs keep the strict
// existence/coverage/key checks.
func TestResolveProxyCerts(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("crt_a", []string{"a.example.com"}, "cert", "key")
	_ = hub.StoreCertForTest("crt_wild", []string{"*.example.com"}, "cert", "key")
	_ = hub.StoreCertForTest("crt_nokey", []string{"nokey.test"}, "cert", "")

	pairs, missing, rerr := resolveProxyCerts(hub, []DomainBinding{
		{Domain: "a.example.com"},
		{Domain: "sub.example.com"},
		{Domain: "nokey.test"},
		{Domain: "nothing.org"},
	})
	if rerr != nil {
		t.Fatalf("auto resolve: unexpected error %v", rerr)
	}
	if len(missing) != 2 || missing[0] != "nokey.test" || missing[1] != "nothing.org" {
		t.Errorf("missing = %v, want [nokey.test nothing.org]", missing)
	}
	// Missing certificates no longer drop the domain: it is paired with a nil
	// certificate (served over plain HTTP) and reported in missing, so the bind
	// can go live immediately and upgrade later.
	if len(pairs) != 4 {
		t.Fatalf("pairs = %d, want 4 (HTTP-only pairs included)", len(pairs))
	}
	if pairs[0].binding.CertID != "crt_a" || !pairs[0].binding.Auto || pairs[0].crt == nil {
		t.Errorf("exact SAN should materialize crt_a as auto, got %+v", pairs[0].binding)
	}
	if pairs[1].binding.CertID != "crt_wild" || pairs[1].crt == nil || !pairs[1].binding.Auto {
		t.Errorf("wildcard should materialize crt_wild as auto, got binding=%+v", pairs[1].binding)
	}
	if pairs[2].crt != nil || pairs[2].binding.CertID != "" || pairs[3].crt != nil {
		t.Errorf("uncovered domains must stay HTTP-only (nil cert, empty id), got %+v / %+v", pairs[2], pairs[3])
	}

	// An explicit https=false skips certificate resolution entirely: no cert is
	// matched (even if a covering one exists), the binding is HTTP-only and the
	// domain is not reported as missing (nothing to issue).
	off := false
	pairs, missing, rerr = resolveProxyCerts(hub, []DomainBinding{{Domain: "a.example.com", HTTPS: &off, CertID: "crt_a"}})
	if rerr != nil || len(missing) != 0 || len(pairs) != 1 || pairs[0].crt != nil || pairs[0].binding.CertID != "" {
		t.Fatalf("https=false should yield a plain pair: pairs=%v missing=%v err=%v", pairs, missing, rerr)
	}

	// Explicit override is honored even when auto would pick a different cert,
	// and it is recorded as a deliberate choice (auto=false).
	pairs, missing, rerr = resolveProxyCerts(hub, []DomainBinding{{Domain: "a.example.com", CertID: "crt_wild"}})
	if rerr != nil || len(missing) != 0 || len(pairs) != 1 || pairs[0].binding.CertID != "crt_wild" || pairs[0].binding.Auto {
		t.Fatalf("explicit override: pairs=%v missing=%v err=%v", pairs, missing, rerr)
	}

	// The force-HTTPS choice is orthogonal to certificate resolution: it
	// survives both auto matching and an explicit override.
	pairs, missing, rerr = resolveProxyCerts(hub, []DomainBinding{
		{Domain: "a.example.com", ForceHTTPS: true},
		{Domain: "sub.example.com", CertID: "crt_wild", ForceHTTPS: true},
	})
	if rerr != nil || len(missing) != 0 || len(pairs) != 2 {
		t.Fatalf("force_https resolve: pairs=%v missing=%v err=%v", pairs, missing, rerr)
	}
	for _, p := range pairs {
		if !p.binding.ForceHTTPS {
			t.Errorf("resolveProxyCerts dropped force_https for %s: %+v", p.binding.Domain, p.binding)
		}
	}

	// Explicit failures keep their old classification.
	cases := []struct {
		name       string
		binding    DomainBinding
		wantStatus int
		wantSubstr string
	}{
		{name: "missing cert", binding: DomainBinding{Domain: "a.example.com", CertID: "nope"}, wantStatus: http.StatusBadRequest, wantSubstr: "指定的证书不存在"},
		{name: "cert does not cover", binding: DomainBinding{Domain: "b.org", CertID: "crt_a"}, wantStatus: http.StatusBadRequest, wantSubstr: "不覆盖域名"},
		{name: "cert missing key", binding: DomainBinding{Domain: "nokey.test", CertID: "crt_nokey"}, wantStatus: http.StatusConflict, wantSubstr: "证书材料缺失"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, rerr := resolveProxyCerts(hub, []DomainBinding{tc.binding})
			if rerr == nil {
				t.Fatalf("expected error, got nil")
			}
			if rerr.status != tc.wantStatus || !strings.Contains(rerr.msg, tc.wantSubstr) {
				t.Errorf("got status=%d msg=%q, want status=%d containing %q", rerr.status, rerr.msg, tc.wantStatus, tc.wantSubstr)
			}
		})
	}
}

// TestResolveBindingCertsHTTPOnly: a stored binding without a certificate is a
// valid plain-HTTP binding, not a broken record. It must resolve to a nil-cert
// pair instead of failing the whole vhost sync (host migration / renewal
// re-push would otherwise be blocked by one HTTP-only domain), and https=false
// must win over a covering certificate the hub happens to hold.
func TestResolveBindingCertsHTTPOnly(t *testing.T) {
	store := newTestStore(t)
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("crt_a", []string{"a.example.com"}, "cert", "key")
	off := false
	app := &Application{
		ID:     "app1",
		Name:   "app-one",
		HostID: "h1",
		ProxyDomains: []DomainBinding{
			{Domain: "nothing.org"},
			{Domain: "a.example.com", HTTPS: &off, CertID: "crt_a"},
		},
	}
	if err := store.PutApp(app); err != nil {
		t.Fatalf("PutApp: %v", err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, store, hub)
	pairs, err := ph.resolveBindingCerts(app)
	if err != nil {
		t.Fatalf("resolveBindingCerts: %v", err)
	}
	if len(pairs) != 2 {
		t.Fatalf("pairs = %d, want 2", len(pairs))
	}
	if pairs[0].crt != nil || pairs[0].binding.CertID != "" {
		t.Errorf("certless binding must stay HTTP-only, got %+v", pairs[0].binding)
	}
	if pairs[1].crt != nil || pairs[1].binding.CertID != "" {
		t.Errorf("https=false must ignore the covering certificate, got %+v", pairs[1].binding)
	}
}

// TestResolveBindingCertsPreservesForceHTTPS: the legacy freeze path (a stored
// binding with an empty cert_id resolved via FindByDomain) builds a fresh
// binding for the render — it must carry the stored force_https choice, or
// the next sync would silently drop the redirect for one render.
func TestResolveBindingCertsPreservesForceHTTPS(t *testing.T) {
	store := newTestStore(t)
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	_ = hub.StoreCertForTest("crt_a", []string{"a.example.com"}, "cert", "key")
	app := &Application{
		ID:           "app1",
		Name:         "app-one",
		HostID:       "h1",
		ProxyDomains: []DomainBinding{{Domain: "a.example.com", CertID: "", ForceHTTPS: true}},
	}
	if err := store.PutApp(app); err != nil {
		t.Fatalf("PutApp: %v", err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, store, hub)
	pairs, err := ph.resolveBindingCerts(app)
	if err != nil {
		t.Fatalf("resolveBindingCerts: %v", err)
	}
	if len(pairs) != 1 || !pairs[0].binding.ForceHTTPS {
		t.Fatalf("freeze path dropped force_https: pairs=%+v", pairs)
	}
	// The freeze only materializes CertID/Auto on the stored record; the
	// operator's force_https choice stays untouched.
	got, ok := store.GetApp("app1")
	if !ok {
		t.Fatalf("GetApp: app not found")
	}
	b := got.ProxyDomains[0]
	if b.CertID != "crt_a" || !b.Auto || !b.ForceHTTPS {
		t.Errorf("stored binding after freeze = %+v, want cert crt_a, auto, force_https", b)
	}
}

// TestProxyBindReqForceHTTPS: the bind request carries the per-domain
// force_https flag (absent = false = serve plain HTTP on :80).
func TestProxyBindReqForceHTTPS(t *testing.T) {
	var req proxyBindReq
	if err := json.Unmarshal([]byte(`{"domains":[{"domain":"a.example.com","cert_id":"crt_a","force_https":true},{"domain":"b.example.com"}]}`), &req); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(req.Domains) != 2 || !req.Domains[0].ForceHTTPS || req.Domains[1].ForceHTTPS {
		t.Errorf("force_https decode = %+v", req.Domains)
	}
}

// TestBuildAcmeForwardVhost pins the rendered temporary vhost: listen 80, the
// whitelist-validated server_name list, and a challenge location that
// forwards the original URI (proxy_pass without a URI part) to the panel base.
func TestBuildAcmeForwardVhost(t *testing.T) {
	got := BuildAcmeForwardVhost([]string{"api.example.com", "www.example.com"}, "https://panel.example.com")
	for _, want := range []string{
		"listen 80;",
		"server_name api.example.com www.example.com;",
		"location ^~ /.well-known/acme-challenge/",
		"proxy_pass https://panel.example.com;",
		"proxy_set_header Host $proxy_host;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("vhost missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "proxy_set_header Host $host;") {
		t.Error("challenge location must forward $proxy_host instead of $host to avoid SNI/Host mismatch")
	}
	if strings.Contains(got, "proxy_pass https://panel.example.com/;") {
		t.Error("proxy_pass must not carry a URI part, or the challenge path would be rewritten")
	}
}

// TestBuildAcmeForwardVhostPassThrough: the temporary vhost owns the domain's
// :80 name while it exists (the app's own vhost carries the same server_name
// after an HTTP-first bind), so it must keep normal traffic working instead of
// answering the whole site with 404 for the duration of the issuance.
func TestBuildAcmeForwardVhostPassThrough(t *testing.T) {
	got := buildAcmeForwardVhost([]string{"api.example.com"}, "https://panel.example.com", "10.0.0.5:8080", true, false)
	for _, want := range []string{
		"listen 80;",
		"server_name api.example.com;",
		"location ^~ /.well-known/acme-challenge/",
		"client_max_body_size 64m;",
		"location / {",
		"proxy_pass http://10.0.0.5:8080;",
		"proxy_set_header Upgrade $http_upgrade;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("pass-through vhost missing %q:\n%s", want, got)
		}
	}
	// The challenge location must still be reachable: ^~ wins over the prefix
	// location regardless of order, but emitting it first keeps the intent
	// obvious to anyone reading the generated file.
	if strings.Index(got, "acme-challenge") > strings.Index(got, "location / {") {
		t.Error("challenge location must precede the pass-through location")
	}
	// Without a known upstream (unbound domains, cert-center-only issuance) the
	// block answers challenges only — the historical behavior.
	if plain := buildAcmeForwardVhost([]string{"api.example.com"}, "https://panel.example.com", "", false, false); strings.Contains(plain, "location / {") {
		t.Error("no upstream means no pass-through location")
	}
	// Duplicate server_name resolution depends on this file sorting ahead of
	// watchman-<appID>.conf.
	if !strings.HasPrefix(acmeForwardConfName, "00-") {
		t.Errorf("forward conf %q must sort before the app vhosts", acmeForwardConfName)
	}
	// An https panel base needs SNI: without proxy_ssl_server_name nginx sends
	// no server name, so a name-based vhost (or a CDN/WAF in front of the
	// panel) answers with the wrong certificate and the CA sees 502.
	if !strings.Contains(got, "proxy_ssl_server_name on;") {
		t.Errorf("https panel base must enable SNI on the challenge upstream:\n%s", got)
	}
	if plain := buildAcmeForwardVhost([]string{"api.example.com"}, "http://panel.example.com:18080", "", false, false); strings.Contains(plain, "proxy_ssl_server_name") {
		t.Error("plain-http panel base must not emit TLS-only directives")
	}
}

// TestForwardUpstreamFor: the pass-through upstream is only mirrored when every
// requested domain belongs to one app served from the given host and that app
// has a persisted upstream; otherwise the vhost stays challenge-only.
func TestForwardUpstreamFor(t *testing.T) {
	store := newTestStore(t)
	for _, a := range []*Application{
		{ID: "a1", Name: "one", HostID: "h_app", ProxyMode: "local", ProxyUpstream: "127.0.0.1:8080",
			ProxyDomains: []DomainBinding{{Domain: "api.example.com"}, {Domain: "www.example.com"}}},
		{ID: "a2", Name: "two", HostID: "h_app", ProxyMode: "local", ProxyUpstream: "127.0.0.1:9090",
			ProxyDomains: []DomainBinding{{Domain: "other.example.com"}}},
		{ID: "a3", Name: "gw", HostID: "h_app3", ProxyMode: "gateway", ProxyGatewayHostID: "h_gw",
			ProxyUpstream: "10.0.0.9:8080",
			ProxyDomains:  []DomainBinding{{Domain: "shop.example.com"}}},
	} {
		if err := store.PutApp(a); err != nil {
			t.Fatal(err)
		}
	}
	ph := NewProxyHandler(nil, store, nil)

	if up, ws := ph.forwardUpstreamFor("h_app", []string{"API.example.com", "www.example.com"}); up != "127.0.0.1:8080" || !ws {
		t.Errorf("single owning app: upstream=%q ws=%v, want 127.0.0.1:8080 true", up, ws)
	}
	if up, _ := ph.forwardUpstreamFor("h_gw", []string{"shop.example.com"}); up != "10.0.0.9:8080" {
		t.Errorf("gateway binding is served from the gateway host: upstream=%q", up)
	}
	if up, _ := ph.forwardUpstreamFor("h_app", []string{"api.example.com", "other.example.com"}); up != "" {
		t.Errorf("domains spanning two apps must not borrow either upstream, got %q", up)
	}
	if up, _ := ph.forwardUpstreamFor("h_app", []string{"api.example.com", "unbound.example.com"}); up != "" {
		t.Errorf("a partially unbound set must not get a pass-through, got %q", up)
	}
	if up, _ := ph.forwardUpstreamFor("h_wrong", []string{"api.example.com"}); up != "" {
		t.Errorf("another host must not resolve an upstream, got %q", up)
	}
	if up, _ := NewProxyHandler(nil, nil, nil).forwardUpstreamFor("h_app", []string{"api.example.com"}); up != "" {
		t.Errorf("nil store must not resolve an upstream, got %q", up)
	}
}

// TestValidPanelBase: the forward target is interpolated into proxy_pass, so
// anything beyond scheme://host[:port] (paths, metacharacters, no scheme)
// must be rejected up front.
func TestValidPanelBase(t *testing.T) {
	for _, ok := range []string{"http://10.0.0.5:18080", "https://panel.example.com", "http://panel.local:80"} {
		if !validPanelBase(ok) {
			t.Errorf("validPanelBase(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "panel.example.com", "ftp://panel.example.com", "https://panel.example.com/path", "http://user:pass@host", "http://host;rm -rf /", "http://ho st"} {
		if validPanelBase(bad) {
			t.Errorf("validPanelBase(%q) = true, want false", bad)
		}
	}
}

// TestServingHostForDomains pins the renewal-side host resolution: local mode
// maps to the app host, gateway mode to the recorded gateway host, and
// unbound / unknown domains resolve nothing (http-01 then stays panel-local).
func TestServingHostForDomains(t *testing.T) {
	store := newTestStore(t)
	for _, a := range []*Application{
		{ID: "a_local", Name: "l", HostID: "h_app", ProxyMode: "local", ProxyDomains: []DomainBinding{{Domain: "api.example.com"}}},
		{ID: "a_gw", Name: "g", HostID: "h_app2", ProxyMode: "gateway", ProxyGatewayHostID: "h_gw", ProxyDomains: []DomainBinding{{Domain: "www.shop.org"}}},
	} {
		if err := store.PutApp(a); err != nil {
			t.Fatal(err)
		}
	}
	ph := NewProxyHandler(nil, store, nil)

	if host, ok := ph.ServingHostForDomains([]string{"api.example.com"}); !ok || host != "h_app" {
		t.Errorf("local binding: host=%q ok=%v, want h_app", host, ok)
	}
	if host, ok := ph.ServingHostForDomains([]string{"WWW.SHOP.ORG"}); !ok || host != "h_gw" {
		t.Errorf("gateway binding (case-insensitive): host=%q ok=%v, want h_gw", host, ok)
	}
	if _, ok := ph.ServingHostForDomains([]string{"unbound.example.com"}); ok {
		t.Error("unbound domain must not resolve a serving host")
	}
	if _, ok := ph.ServingHostForDomains(nil); ok {
		t.Error("empty identifier list must not resolve a serving host")
	}

	// No store (proxy handler without the app store): never resolves.
	if _, ok := NewProxyHandler(nil, nil, nil).ServingHostForDomains([]string{"api.example.com"}); ok {
		t.Error("nil store must not resolve a serving host")
	}
}

// TestPanelHostResolvesByHostname pins the panel-host resolution the http-01
// forward path depends on: the registered agent whose hostname matches this
// process's OS hostname is the panel host, and its public IP is the address
// a serving host can reach the panel at directly.
func TestPanelHostResolvesByHostname(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Skip("no OS hostname in this environment")
	}

	// No registry: never resolves.
	if _, _, ok := NewProxyHandler(nil, nil, nil).PanelHost(); ok {
		t.Error("nil registry must not resolve a panel host")
	}

	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, nil, nil)

	// No agents yet: nothing to match.
	if _, _, ok := ph.PanelHost(); ok {
		t.Error("empty registry must not resolve a panel host")
	}

	// An agent with a different hostname is not the panel host.
	tok := reg.IssueEnrollToken()
	if _, _, err := reg.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: "h_other", Hostname: "some-other-host", Os: "linux", PublicIp: "203.0.113.9",
		EnrollToken: tok,
	}, ""); err != nil {
		t.Fatalf("Register other: %v", err)
	}
	if _, _, ok := ph.PanelHost(); ok {
		t.Error("a differently-named agent must not resolve as the panel host")
	}

	// An agent with the panel hostname but no public IP still resolves as the
	// panel host (with empty public IP), so same-host 127.0.0.1 callbacks work.
	tok = reg.IssueEnrollToken()
	if _, _, err := reg.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: "h_noip", Hostname: hostname, Os: "linux",
		EnrollToken: tok,
	}, ""); err != nil {
		t.Fatalf("Register no-ip: %v", err)
	}
	hostID, ip, ok := ph.PanelHost()
	if !ok || hostID != "h_noip" || ip != "" {
		t.Fatalf("PanelHost (no-ip) = (%q, %q, %v), want (h_noip, \"\", true)", hostID, ip, ok)
	}

	// An agent with a public IP outranks one without.
	tok = reg.IssueEnrollToken()
	if _, _, err := reg.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: "h_panel", Hostname: hostname, Os: "linux", PublicIp: "203.0.113.45",
		EnrollToken: tok,
	}, ""); err != nil {
		t.Fatalf("Register panel: %v", err)
	}
	hostID, ip, ok = ph.PanelHost()
	if !ok || hostID != "h_panel" || ip != "203.0.113.45" {
		t.Fatalf("PanelHost = (%q, %q, %v), want (h_panel, 203.0.113.45, true)", hostID, ip, ok)
	}
}

// TestServingHostsForDomainsWithPanel pins the panel-domain and panel-IP
// addition: only when the panel host actually runs an application reverse
// proxy on :80/:443 does it get a forward vhost; otherwise local :80 stays
// free for the temporary ACME listener.
func TestServingHostsForDomainsWithPanel(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Skip("no OS hostname in this environment")
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	tok := reg.IssueEnrollToken()
	if _, _, err := reg.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: "h_panel", Hostname: hostname, Os: "linux", PublicIp: "203.0.113.45",
		EnrollToken: tok,
	}, ""); err != nil {
		t.Fatalf("Register panel: %v", err)
	}

	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID: "a_local", Name: "l", HostID: "h_app", ProxyMode: "local",
		ProxyDomains: []DomainBinding{{Domain: "api.example.com"}},
	}); err != nil {
		t.Fatal(err)
	}
	ph := NewProxyHandler(reg, store, nil)

	// Panel host has NO proxied apps yet: must NOT add h_panel.
	got := ph.ServingHostsForDomainsWithPanel([]string{"api.example.com", "panel.example.com"}, "panel.example.com")
	if _, ok := got["h_panel"]; ok {
		t.Errorf("panel without proxied apps: got %v, want no h_panel entry", got)
	}

	// Add a proxied app on h_panel: now h_panel owns :80 and receives the forward.
	if err := store.PutApp(&Application{
		ID: "a_panel_proxy", Name: "p", HostID: "h_panel", ProxyMode: "local",
		ProxyDomains: []DomainBinding{{Domain: "web.example.com"}},
	}); err != nil {
		t.Fatal(err)
	}

	got = ph.ServingHostsForDomainsWithPanel([]string{"api.example.com", "panel.example.com"}, "panel.example.com")
	if got["h_app"] == nil || len(got["h_app"]) != 1 || got["h_app"][0] != "api.example.com" {
		t.Errorf("app domain: got %v, want h_app=[api.example.com]", got)
	}
	if got["h_panel"] == nil || len(got["h_panel"]) != 1 || got["h_panel"][0] != "panel.example.com" {
		t.Errorf("panel domain: got %v, want h_panel=[panel.example.com]", got)
	}

	// Unbound panel (panelDomain=="") issuing an IP cert for its public IP.
	got = ph.ServingHostsForDomainsWithPanel([]string{"203.0.113.45"}, "")
	if got["h_panel"] == nil || len(got["h_panel"]) != 1 || got["h_panel"][0] != "203.0.113.45" {
		t.Errorf("panel IP cert: got %v, want h_panel=[203.0.113.45]", got)
	}

	// Panel domain not in the requested set: no addition.
	got = ph.ServingHostsForDomainsWithPanel([]string{"api.example.com"}, "panel.example.com")
	if _, ok := got["h_panel"]; ok {
		t.Errorf("panel domain not requested: got %v, want no h_panel entry", got)
	}

	// Panel host not enrolled: the panel domain stays unresolved instead of
	// guessing a host.
	phNoReg := NewProxyHandler(nil, store, nil)
	got = phNoReg.ServingHostsForDomainsWithPanel([]string{"panel.example.com"}, "panel.example.com")
	if len(got) != 0 {
		t.Errorf("no registry: got %v, want empty", got)
	}
}

// TestReconcileLocalProxiesSkipsOfflineHosts pins the startup reconcile's
// offline path: hosts with no live agent are skipped (log-only) and the call
// never blocks startup or panics. The online reload path is exercised by
// deployment, not unit tests — it needs a live agent hub.
func TestReconcileLocalProxiesSkipsOfflineHosts(t *testing.T) {
	store := newTestStore(t)
	for _, a := range []*Application{
		{ID: "a_local", Name: "l", HostID: "h_offline", ProxyMode: "local", ProxyDomains: []DomainBinding{{Domain: "api.example.com"}}},
		{ID: "a_gw", Name: "g", HostID: "h_app2", ProxyMode: "gateway", ProxyGatewayHostID: "gw_offline", ProxyDomains: []DomainBinding{{Domain: "www.shop.org"}}},
		{ID: "a_nodomain", Name: "n", HostID: "h_offline"},
	} {
		if err := store.PutApp(a); err != nil {
			t.Fatal(err)
		}
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	NewProxyHandler(reg, store, nil).ReconcileLocalProxies()

	// Nil store / nil registry are equally safe.
	NewProxyHandler(nil, nil, nil).ReconcileLocalProxies()
	NewProxyHandler(nil, store, nil).ReconcileLocalProxies()
	NewProxyHandler(reg, nil, nil).ReconcileLocalProxies()
}

func TestReconcileHostOnce(t *testing.T) {
	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID: "a1", Name: "a1", HostID: "h_proxied", ProxyMode: "local",
		ProxyDomains: []DomainBinding{{Domain: "api.example.com"}},
	}); err != nil {
		t.Fatal(err)
	}
	reg := rpc.NewRegistry(t.TempDir(), nil)
	ph := NewProxyHandler(reg, store, nil)

	// Host without proxied apps returns immediately and is not marked.
	ph.ReconcileHostOnce("h_plain")
	// Offline proxied host fails reconcile and is not marked reconciled.
	ph.ReconcileHostOnce("h_proxied")
	ph.reconciledMu.Lock()
	marked := ph.reconciledHosts["h_proxied"] || ph.reconciledHosts["h_plain"]
	ph.reconciledMu.Unlock()
	if marked {
		t.Fatal("failed or skipped reconcile must not mark host as reconciled")
	}
}

func TestValidHTTP01ForwardIdentifier(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"example.com", "example.com", true},
		{"203.0.113.45", "203.0.113.45", true},
		{"2001:db8::1", "[2001:db8::1]", true},
		{"*.example.com", "", false},
		{"bad;name", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := validHTTP01ForwardIdentifier(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("validHTTP01ForwardIdentifier(%q) = (%q,%v) want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestSamePendingBindingUsesSubmittedIntent pins the comparison used to reuse
// a running ACME order. It must run against the request as submitted: after
// applyProxyBind the plan carries resolved cert ids, and comparing those with
// the stored intent (empty CertID for every missing domain) never matches —
// which used to start a second order on every re-save.
func TestSamePendingBindingUsesSubmittedIntent(t *testing.T) {
	yes, no := true, false
	pp := &ProxyPending{
		Domains: []DomainBinding{
			{Domain: "a.example.com", HTTPS: &yes},
			{Domain: "b.example.com", HTTPS: &no},
			{Domain: "c.example.com", HTTPS: &yes, ForceHTTPS: true},
		},
		Mode:          "local",
		GatewayHostID: "",
		Upstream:      "10.0.0.5:8080",
		WebSocket:     &yes,
	}
	submitted := []DomainBinding{
		{Domain: "a.example.com", HTTPS: &yes},
		{Domain: "b.example.com", HTTPS: &no},
		{Domain: "c.example.com", HTTPS: &yes, ForceHTTPS: true},
	}
	if !samePendingBinding(pp, submitted, "local", "", "10.0.0.5:8080", &yes, "", false) {
		t.Fatal("identical submitted intent must match, or a re-save duplicates the ACME order")
	}
	if samePendingBinding(pp, submitted, "local", "", "10.0.0.5:8080", &yes, "crt_existing", false) {
		t.Error("switching to merge_cert_id must be treated as a new intent")
	}
	if samePendingBinding(pp, submitted, "local", "", "10.0.0.5:8080", &yes, "", true) {
		t.Error("switching separate_certs must be treated as a new intent")
	}

	// Resolved cert ids are what the issuance changes; they must not reset the
	// match (keepPending compares against the submitted intent for this reason,
	// but the helper itself must not treat resolved ids as a difference only
	// when the submitted side says auto — an explicit id still counts).
	resolved := []DomainBinding{
		{Domain: "a.example.com", CertID: "crt_1", HTTPS: &yes},
		{Domain: "b.example.com", HTTPS: &no},
		{Domain: "c.example.com", CertID: "crt_2", HTTPS: &yes, ForceHTTPS: true},
	}
	if samePendingBinding(pp, resolved, "local", "", "10.0.0.5:8080", &yes, "", false) {
		t.Error("resolved ids on the submitted side must not masquerade as the stored intent")
	}

	if samePendingBinding(pp, submitted, "gateway", "", "10.0.0.5:8080", &yes, "", false) {
		t.Error("a different mode is a different intent")
	}
	if samePendingBinding(pp, submitted, "local", "", "10.0.0.5:9090", &yes, "", false) {
		t.Error("a different upstream is a different intent")
	}
	if samePendingBinding(pp, submitted, "local", "", "10.0.0.5:8080", &no, "", false) {
		t.Error("a different websocket choice is a different intent")
	}
	httpsOff := []DomainBinding{
		{Domain: "a.example.com", HTTPS: &no},
		{Domain: "b.example.com", HTTPS: &no},
		{Domain: "c.example.com", HTTPS: &yes, ForceHTTPS: true},
	}
	if samePendingBinding(pp, httpsOff, "local", "", "10.0.0.5:8080", &yes, "", false) {
		t.Error("turning HTTPS off for a pending domain must not match")
	}
	if samePendingBinding(nil, submitted, "local", "", "10.0.0.5:8080", &yes, "", false) {
		t.Error("nil pending never matches")
	}
}

// TestKeepPending: an identical save preserves the in-flight intent (so the
// upgrade still lands), the intent's own completion consumes it, and a changed
// request supersedes it.
func TestKeepPending(t *testing.T) {
	yes := true
	pp := &ProxyPending{
		Domains:   []DomainBinding{{Domain: "a.example.com", HTTPS: &yes}},
		Mode:      "local",
		Status:    ProxyPendingIssuing,
		CreatedAt: time.Now(),
	}
	intent := []DomainBinding{{Domain: "a.example.com", HTTPS: &yes}}
	plan := &proxyBindPlan{mode: "local"}
	wish := proxyIssueWish{}

	if !keepPending(pp, plan, intent, wish) {
		t.Fatal("identical save must keep the pending intent, else the issuance silently never lands")
	}
	plan.pendingEpoch = pp.CreatedAt
	if keepPending(pp, plan, intent, wish) {
		t.Error("the intent's completion must consume it")
	}
	plan.pendingEpoch = time.Time{}
	changed := []DomainBinding{{Domain: "a.example.com", HTTPS: new(bool)}}
	if keepPending(pp, plan, changed, wish) {
		t.Error("turning HTTPS off supersedes the intent")
	}
	if keepPending(pp, plan, intent, proxyIssueWish{mergeCertID: "crt_other"}) {
		t.Error("changing the merge target supersedes the intent")
	}
	if keepPending(pp, plan, intent, proxyIssueWish{separateCerts: true}) {
		t.Error("switching between bundled and per-domain issuance supersedes the intent")
	}
	// A request that says nothing about issuance (routine upstream save) must
	// not read as "switch to bundle" and abandon an in-flight merge.
	ppMerge := &ProxyPending{
		Domains:     []DomainBinding{{Domain: "a.example.com", HTTPS: &yes}},
		Mode:        "local",
		Status:      ProxyPendingIssuing,
		MergeCertID: "crt_target",
		CreatedAt:   time.Now(),
	}
	if !keepPending(ppMerge, plan, intent, proxyIssueWish{}) {
		t.Error("a save with no issuance intent must keep the stored merge target")
	}
	if keepPending(nil, plan, intent, wish) {
		t.Error("nil pending is never kept")
	}
}

// TestValidatePendingIssueBeforeApply: malformed auto-issue parameters must be
// rejected up front (400) instead of after the binding landed as a warning.
// A missing ACME account stays a warning — the binding is still useful over
// HTTP — so this helper must not require one.
func TestValidatePendingIssueBeforeApply(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	for _, bad := range []proxyBindReq{
		{Challenge: "bogus"},
		{Challenge: string(cert.ChallengeDNS01Manual)},
	} {
		if perr := ph.validatePendingIssue(bad); perr == nil || perr.status != http.StatusBadRequest {
			t.Errorf("challenge %q: want 400, got %+v", bad.Challenge, perr)
		}
	}
	if perr := ph.validatePendingIssue(proxyBindReq{Challenge: string(cert.ChallengeHTTP01)}); perr != nil {
		t.Errorf("valid challenge must not be rejected: %+v", perr)
	}
	if perr := ph.validatePendingIssue(proxyBindReq{}); perr != nil {
		t.Errorf("empty challenge means auto and must not be rejected: %+v", perr)
	}
}

func TestServingHostsForDomainsMultiHostAndWildcardSkip(t *testing.T) {
	store := newTestStore(t)
	for _, a := range []*Application{
		{ID: "a1", Name: "one", HostID: "h_app1", ProxyMode: "local", ProxyDomains: []DomainBinding{{Domain: "a.example.com"}}},
		{ID: "a2", Name: "two", HostID: "h_app2", ProxyMode: "gateway", ProxyGatewayHostID: "h_gw", ProxyDomains: []DomainBinding{{Domain: "b.example.com"}}},
	} {
		if err := store.PutApp(a); err != nil {
			t.Fatal(err)
		}
	}
	ph := NewProxyHandler(nil, store, nil)
	got := ph.ServingHostsForDomains([]string{"*.example.com", "a.example.com", "b.example.com"})
	if len(got) != 2 {
		t.Fatalf("ServingHostsForDomains len = %d, want 2 (%v)", len(got), got)
	}
	if len(got["h_app1"]) != 1 || got["h_app1"][0] != "a.example.com" {
		t.Errorf("h_app1 domains = %v", got["h_app1"])
	}
	if len(got["h_gw"]) != 1 || got["h_gw"][0] != "b.example.com" {
		t.Errorf("h_gw domains = %v", got["h_gw"])
	}
	// Wildcard-only input yields nothing for HTTP-01 forwarding.
	if gotWild := ph.ServingHostsForDomains([]string{"*.example.com"}); len(gotWild) != 0 {
		t.Errorf("wildcard-only must yield empty map, got %v", gotWild)
	}
	phWithReg := NewProxyHandler(rpc.NewRegistry(t.TempDir(), nil), store, nil)
	// InstallHTTP01Forward rejects wildcard-only after filtering.
	if _, err := phWithReg.InstallHTTP01Forward("h_app1", "https://panel.example.com", []string{"*.example.com"}); err == nil || !strings.Contains(err.Error(), "非通配符") {
		t.Errorf("InstallHTTP01Forward(wildcard-only) err = %v", err)
	}
}

func TestRepushAppCertsKicksPending(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	ph.RepushAppCerts(&cert.Certificate{ID: "c1", CertPEM: "cert", KeyPEM: "key"})
	select {
	case <-ph.pendingWake:
	default:
		t.Fatal("expected pendingWake signal")
	}
}

func TestValidateMergeCert(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreACMECertForTest("crt_app_acme", "acc_1", []string{"a.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreACMECertForTest("crt_other_app", "acc_1", []string{"other.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreCertForTest("crt_manual", []string{"m.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreACMECertForTest("crt_wc", "acc_1", []string{"*.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}

	ph := NewProxyHandler(nil, nil, hub)
	app := &Application{
		ID:           "app_1",
		Name:         "app1",
		ProxyDomains: []DomainBinding{{Domain: "a.example.com", CertID: "crt_app_acme"}},
	}
	pairs := []domainCertPair{{binding: DomainBinding{Domain: "a.example.com", CertID: "crt_app_acme"}}}

	// Valid app-owned ACME cert succeeds.
	if perr := ph.validateMergeCert(app, pairs, []string{"b.example.com"}, "crt_app_acme", ""); perr != nil {
		t.Fatalf("valid merge cert rejected: %+v", perr)
	}
	// Cert belonging to another app must be rejected.
	if perr := ph.validateMergeCert(app, pairs, []string{"b.example.com"}, "crt_other_app", ""); perr == nil || perr.status != http.StatusBadRequest {
		t.Fatalf("unrelated cert: want 400, got %+v", perr)
	}
	// Manual cert without auto-renew must be rejected.
	appWithManual := &Application{
		ID:           "app_2",
		ProxyDomains: []DomainBinding{{Domain: "m.example.com", CertID: "crt_manual"}},
	}
	if perr := ph.validateMergeCert(appWithManual, nil, []string{"b.example.com"}, "crt_manual", ""); perr == nil || perr.status != http.StatusBadRequest {
		t.Fatalf("manual cert: want 400, got %+v", perr)
	}
	// Wildcard + http-01 rejected.
	appWithWC := &Application{
		ID:           "app_3",
		ProxyDomains: []DomainBinding{{Domain: "*.example.com", CertID: "crt_wc"}},
	}
	if perr := ph.validateMergeCert(appWithWC, nil, []string{"b.example.com"}, "crt_wc", string(cert.ChallengeHTTP01)); perr == nil || perr.status != http.StatusBadRequest {
		t.Fatalf("wildcard + http-01: want 400, got %+v", perr)
	}
}

func TestMergeExpansionDropsUnboundDomains(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreACMECertForTest("crt_merge", "acc_1", []string{"a.example.com", "gone.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID:           "app_1",
		Name:         "web",
		HostID:       "h_app",
		ProxyMode:    "local",
		ProxyDomains: []DomainBinding{{Domain: "a.example.com", CertID: "crt_merge"}},
	}); err != nil {
		t.Fatal(err)
	}
	ph := NewProxyHandler(nil, store, hub)
	crt, ok := hub.Get("crt_merge")
	if !ok {
		t.Fatal("cert missing")
	}

	// The unbound identifier is dropped instead of being re-validated; the
	// bound one and the newly added one are kept.
	merged, dropped, perr := ph.mergeExpansionDomains(crt, []string{"b.example.com"})
	if perr != nil {
		t.Fatalf("mergeExpansionDomains: %+v", perr)
	}
	if len(merged) != 2 || merged[0] != "a.example.com" || merged[1] != "b.example.com" {
		t.Fatalf("merged = %v, want [a.example.com b.example.com]", merged)
	}
	if len(dropped) != 1 || dropped[0] != "gone.example.com" {
		t.Fatalf("dropped = %v, want [gone.example.com]", dropped)
	}

	// The panel's own domain is a live identifier even without an app binding.
	ph.SetPanelDomainProvider(func() string { return "gone.example.com" })
	merged, dropped, perr = ph.mergeExpansionDomains(crt, []string{"b.example.com"})
	if perr != nil || len(dropped) != 0 || len(merged) != 3 {
		t.Fatalf("panel domain must be kept: merged=%v dropped=%v err=%+v", merged, dropped, perr)
	}

	// A certificate with no live identifier cannot be expanded in place.
	ph.SetPanelDomainProvider(func() string { return "" })
	if err := hub.StoreACMECertForTest("crt_orphan", "acc_1", []string{"gone.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	orphan, _ := hub.Get("crt_orphan")
	if _, _, perr := ph.mergeExpansionDomains(orphan, []string{"b.example.com"}); perr == nil || perr.status != http.StatusBadRequest {
		t.Fatalf("all-unbound cert: want 400, got %+v", perr)
	}
}

func TestLiveCertDomains(t *testing.T) {
	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID:           "app_1",
		Name:         "web",
		HostID:       "h_app",
		ProxyMode:    "local",
		ProxyDomains: []DomainBinding{{Domain: "bound.example.com", CertID: "crt_1"}},
	}); err != nil {
		t.Fatal(err)
	}
	ph := NewProxyHandler(nil, store, nil)
	ph.SetPanelDomainProvider(func() string { return "panel.example.com" })

	in := []string{"bound.example.com", "panel.example.com", "gone.example.com", "*.wild.example.com", "203.0.113.10"}
	got := ph.LiveCertDomains(in)
	want := []string{"bound.example.com", "panel.example.com", "*.wild.example.com", "203.0.113.10"}
	if len(got) != len(want) {
		t.Fatalf("LiveCertDomains = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("LiveCertDomains = %v, want %v", got, want)
		}
	}

	// Without a store there is no binding view: the list is returned as is.
	plain := NewProxyHandler(nil, nil, nil)
	if out := plain.LiveCertDomains(in); len(out) != len(in) {
		t.Fatalf("no-store LiveCertDomains = %v, want unchanged", out)
	}
}

func TestSwitchCertBindings(t *testing.T) {
	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID:   "app_1",
		Name: "web-1",
		ProxyDomains: []DomainBinding{
			{Domain: "a.example.com", CertID: "crt_1", Auto: true},
			{Domain: "b.example.com", CertID: "crt_2"},
			{Domain: "unrelated.example.com", CertID: "crt_keep"},
		},
		ProxyPending: &ProxyPending{
			Domains:     []DomainBinding{{Domain: "a.example.com", CertID: "crt_1"}},
			MergeCertID: "crt_2",
		},
	}); err != nil {
		t.Fatal(err)
	}

	ph := NewProxyHandler(nil, store, nil)
	newCert := &cert.Certificate{
		ID:      "crt_merged",
		Domains: []string{"a.example.com", "b.example.com"},
	}
	apps, count := ph.SwitchCertBindings([]string{"crt_1", "crt_2"}, newCert)
	if len(apps) != 1 || apps[0] != "web-1" || count != 2 {
		t.Fatalf("SwitchCertBindings = (%v, %d), want ([web-1], 2)", apps, count)
	}

	got, ok := store.GetApp("app_1")
	if !ok {
		t.Fatal("app_1 missing")
	}
	if got.ProxyDomains[0].CertID != "crt_merged" || !got.ProxyDomains[0].Auto {
		t.Fatalf("domain 0 = %+v, want CertID=crt_merged Auto=true", got.ProxyDomains[0])
	}
	if got.ProxyDomains[1].CertID != "crt_merged" {
		t.Fatalf("domain 1 = %+v, want CertID=crt_merged", got.ProxyDomains[1])
	}
	if got.ProxyDomains[2].CertID != "crt_keep" {
		t.Fatalf("unrelated domain modified: %+v", got.ProxyDomains[2])
	}
	if got.ProxyPending.MergeCertID != "crt_merged" || got.ProxyPending.Domains[0].CertID != "crt_merged" {
		t.Fatalf("ProxyPending not updated: %+v", got.ProxyPending)
	}
}

func TestBindProxyMergeExpandsExistingCert(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.PutAccount(&cert.ACMEAccount{
		ID:           "acc_1",
		Name:         "CA",
		DirectoryURL: "http://127.0.0.1:1/dir",
		IsDefault:    true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := hub.StoreACMECertForTest("crt_existing", "acc_1", []string{"a.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}

	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID:           "app_1",
		Name:         "app1",
		HostID:       "h1",
		ProxyDomains: []DomainBinding{{Domain: "a.example.com", CertID: "crt_existing"}},
	}); err != nil {
		t.Fatal(err)
	}

	ph := NewProxyHandler(nil, store, hub)
	plan := &proxyBindPlan{
		app: store.apps["app_1"],
		domains: []DomainBinding{
			{Domain: "a.example.com", CertID: "crt_existing"},
			{Domain: "b.example.com"},
		},
		mode:       "local",
		targetHost: "h1",
	}
	req := proxyBindReq{
		AutoIssue:   true,
		MergeCertID: "crt_existing",
		Challenge:   string(cert.ChallengeDNS01),
	}
	pp, perr := ph.startPendingBind(plan, req, []string{"b.example.com"}, plan.domains, "")
	if perr != nil {
		t.Fatalf("startPendingBind: %+v", perr)
	}
	if pp == nil || pp.MergeCertID != "crt_existing" || pp.TaskID == "" {
		t.Fatalf("unexpected ProxyPending: %+v", pp)
	}
	task, ok := hub.GetTask(pp.TaskID)
	if !ok {
		t.Fatalf("task %s not found", pp.TaskID)
	}
	if len(task.Domains) != 2 || task.Domains[0] != "a.example.com" || task.Domains[1] != "b.example.com" {
		t.Fatalf("task domains = %v, want [a.example.com b.example.com]", task.Domains)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, ok := hub.GetTask(pp.TaskID)
		if !ok || cur.Status != cert.TaskRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestValidatePendingIssueRejectsMergeAndSeparate(t *testing.T) {
	ph := NewProxyHandler(nil, nil, nil)
	perr := ph.validatePendingIssue(proxyBindReq{
		MergeCertID:   "crt_existing",
		SeparateCerts: true,
	})
	if perr == nil || perr.status != http.StatusBadRequest {
		t.Fatalf("expected 400 when merge_cert_id and separate_certs both set, got %+v", perr)
	}
}

func TestBindProxySeparateCertsStartsPerDomainTasks(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.PutAccount(&cert.ACMEAccount{
		ID:           "acc_1",
		Name:         "CA",
		DirectoryURL: "http://127.0.0.1:1/dir",
		IsDefault:    true,
	}); err != nil {
		t.Fatal(err)
	}

	store := newTestStore(t)
	if err := store.PutApp(&Application{
		ID:     "app_1",
		Name:   "app1",
		HostID: "h1",
	}); err != nil {
		t.Fatal(err)
	}

	ph := NewProxyHandler(nil, store, hub)
	plan := &proxyBindPlan{
		app: store.apps["app_1"],
		domains: []DomainBinding{
			{Domain: "a.example.com"},
			{Domain: "b.example.com"},
		},
		mode:       "local",
		targetHost: "h1",
	}
	req := proxyBindReq{
		AutoIssue:     true,
		SeparateCerts: true,
		Challenge:     string(cert.ChallengeDNS01),
	}
	pp, perr := ph.startPendingBind(plan, req, []string{"a.example.com", "b.example.com"}, plan.domains, "")
	if perr != nil {
		t.Fatalf("startPendingBind: %+v", perr)
	}
	if pp == nil || !pp.SeparateCerts || len(pp.TaskIDs) != 2 || pp.TaskID != pp.TaskIDs[0] {
		t.Fatalf("unexpected ProxyPending: %+v", pp)
	}
	t0, ok0 := hub.GetTask(pp.TaskIDs[0])
	t1, ok1 := hub.GetTask(pp.TaskIDs[1])
	if !ok0 || !ok1 {
		t.Fatalf("missing tasks: ok0=%v ok1=%v", ok0, ok1)
	}
	if len(t0.Domains) != 1 || t0.Domains[0] != "a.example.com" {
		t.Fatalf("task 0 domains = %v, want [a.example.com]", t0.Domains)
	}
	if len(t1.Domains) != 1 || t1.Domains[0] != "b.example.com" {
		t.Fatalf("task 1 domains = %v, want [b.example.com]", t1.Domains)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c0, _ := hub.GetTask(pp.TaskIDs[0])
		c1, _ := hub.GetTask(pp.TaskIDs[1])
		if (c0 == nil || c0.Status != cert.TaskRunning) && (c1 == nil || c1.Status != cert.TaskRunning) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPendingTaskVerdictMultiTask(t *testing.T) {
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t1, err := hub.CreateIssueTaskWithError([]string{"a.example.com"}, "acc_1", "dns-01")
	if err != nil {
		t.Fatal(err)
	}
	t2, err := hub.CreateIssueTaskWithError([]string{"b.example.com"}, "acc_1", "dns-01")
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.UpdateIssueTaskWithError(t1.ID, func(tk *cert.IssueTask) {
		tk.Status = cert.TaskFailed
		tk.Error = "dns failed"
	}); err != nil {
		t.Fatal(err)
	}

	ph := NewProxyHandler(nil, nil, hub)
	pp := &ProxyPending{
		SeparateCerts: true,
		TaskID:        t1.ID,
		TaskIDs:       []string{t1.ID, t2.ID},
		CreatedAt:     time.Now(),
	}

	if reason, terminal := ph.pendingTaskVerdict(pp); terminal || reason != "" {
		t.Fatalf("while task 2 still running: got (%q, %v), want (\"\", false)", reason, terminal)
	}

	if err := hub.UpdateIssueTaskWithError(t2.ID, func(tk *cert.IssueTask) {
		tk.Status = cert.TaskSuccess
	}); err != nil {
		t.Fatal(err)
	}
	reason, terminal := ph.pendingTaskVerdict(pp)
	if !terminal || !strings.Contains(reason, "a.example.com") || !strings.Contains(reason, "dns failed") {
		t.Fatalf("after all tasks finished: got (%q, %v), want terminal failure mentioning a.example.com and dns failed", reason, terminal)
	}
}
