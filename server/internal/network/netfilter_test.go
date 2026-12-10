package network

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"watchman/proto/agentpb"
)

func TestNormalizeNetfilterMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", NetfilterAuto, true},
		{"  ", NetfilterAuto, true},
		{"auto", NetfilterAuto, true},
		{"AUTO", NetfilterAuto, true},
		{"on", NetfilterOn, true},
		{"nodivert", NetfilterNodivert, true},
		{"off", NetfilterOff, true},
		{" Off ", NetfilterOff, true},
		{"invalid", "", false},
		{"disable", "", false},
	}
	for _, tc := range cases {
		got, ok := normalizeNetfilterMode(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("normalizeNetfilterMode(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestDetectCGNATConflict(t *testing.T) {
	t.Run("aliyun internal DNS", func(t *testing.T) {
		out := `===RESOLV===
nameserver 100.100.2.136
nameserver 100.100.2.138
===ROUTES===
default via 172.16.0.1 dev eth0
172.16.0.0/20 dev eth0 proto kernel scope link src 172.16.0.10
`
		conflict, reasons := detectCGNATConflict(out)
		if !conflict {
			t.Fatalf("expected conflict, got false")
		}
		if len(reasons) != 2 || reasons[0] != "DNS 100.100.2.136" || reasons[1] != "DNS 100.100.2.138" {
			t.Fatalf("unexpected reasons: %v", reasons)
		}
	})

	t.Run("ubuntu systemd-resolved stub with upstream CGNAT DNS", func(t *testing.T) {
		out := `===RESOLV===
nameserver 127.0.0.53
options edns0 trust-ad

nameserver 100.100.2.136
===ROUTES===
default via 172.16.0.1 dev eth0
`
		conflict, reasons := detectCGNATConflict(out)
		if !conflict || len(reasons) != 1 || reasons[0] != "DNS 100.100.2.136" {
			t.Fatalf("expected DNS 100.100.2.136 conflict, got (%v, %v)", conflict, reasons)
		}
	})

	t.Run("aliyun VPC route on eth0", func(t *testing.T) {
		out := `===RESOLV===
nameserver 223.5.5.5
===ROUTES===
default via 172.16.0.1 dev eth0
100.64.0.0/10 via 172.16.0.1 dev eth0
100.100.0.0/16 via 172.16.0.1 dev eth0
`
		conflict, reasons := detectCGNATConflict(out)
		if !conflict || len(reasons) != 2 {
			t.Fatalf("expected 2 route conflicts, got (%v, %v)", conflict, reasons)
		}
	})

	t.Run("default gateway inside CGNAT", func(t *testing.T) {
		out := `===RESOLV===
nameserver 223.5.5.5
===ROUTES===
default via 100.64.0.1 dev eth0
10.0.0.0/8 via 100.64.0.1 dev eth0
`
		conflict, reasons := detectCGNATConflict(out)
		if !conflict || len(reasons) != 1 || reasons[0] != "网关 100.64.0.1 (eth0)" {
			t.Fatalf("expected gateway conflict, got (%v, %v)", conflict, reasons)
		}
	})

	t.Run("default via tailscale0 or MagicDNS gateway is ignored", func(t *testing.T) {
		out := `===ROUTES===
default via 100.64.0.1 dev tailscale0
default via 100.100.100.100 dev eth0
default via 172.16.0.1 dev eth0
`
		if conflict, reasons := detectCGNATConflict(out); conflict {
			t.Fatalf("expected no conflict, got %v", reasons)
		}
	})

	t.Run("tailscale MagicDNS and tailscale0/lo routes do not false positive", func(t *testing.T) {
		out := `===RESOLV===
# nameserver 100.100.2.136
; nameserver 100.100.2.138
nameserver 100.100.100.100
nameserver 223.5.5.5
===ROUTES===
default via 172.16.0.1 dev eth0
100.64.0.5 dev tailscale0 scope link
100.64.0.1 dev lo scope host
172.16.0.0/20 dev eth0 proto kernel scope link
10.0.0.0/8 via 172.16.0.1 dev eth0
`
		conflict, reasons := detectCGNATConflict(out)
		if conflict || len(reasons) != 0 {
			t.Fatalf("expected no conflict, got (%v, %v)", conflict, reasons)
		}
	})
}

func TestEvalCGNATProbe(t *testing.T) {
	if p := evalCGNATProbe(nil, errors.New("timeout")); !p.Failed {
		t.Errorf("exec error must mark probe failed: %+v", p)
	}
	if p := evalCGNATProbe(nil, nil); !p.Failed {
		t.Errorf("nil result must mark probe failed: %+v", p)
	}
	if p := evalCGNATProbe(&agentpb.ExecResult{ExitCode: 127}, nil); !p.Failed {
		t.Errorf("non-zero exit must mark probe failed: %+v", p)
	}
	p := evalCGNATProbe(&agentpb.ExecResult{Stdout: []byte("===RESOLV===\nnameserver 100.100.2.136\n===ROUTES===\n")}, nil)
	if p.Failed || !p.Conflict || len(p.Reasons) != 1 {
		t.Errorf("unexpected probe: %+v", p)
	}
	for _, out := range []string{
		"",
		"nameserver 100.100.2.136\n===ROUTES===\n",
		"===RESOLV===\nnameserver 100.100.2.136\n",
	} {
		if p := evalCGNATProbe(&agentpb.ExecResult{Stdout: []byte(out)}, nil); !p.Failed {
			t.Errorf("missing markers in %q must fail: %+v", out, p)
		}
	}
}

func TestCGNATProbeCmdDoesNotSwallowIPFailure(t *testing.T) {
	if strings.Contains(cgnatProbeCmd, "ip route show 2>/dev/null || true") {
		t.Fatal("route probe must fail loudly when every ip invocation fails")
	}
	for _, want := range []string{
		"ip -4 route show table main",
		"ip route show",
		"/sbin/ip -4 route show table main",
		"/sbin/ip route show",
		"===RESOLV===",
		"===ROUTES===",
	} {
		if !strings.Contains(cgnatProbeCmd, want) {
			t.Errorf("cgnatProbeCmd missing %q", want)
		}
	}
}

func TestResolveNetfilterMode(t *testing.T) {
	conflictProbe := cgnatProbe{Conflict: true, Reasons: []string{"DNS 100.100.2.136"}}

	t.Run("windows never passes netfilter-mode", func(t *testing.T) {
		for _, mode := range []string{"auto", "on", "nodivert", "off"} {
			for _, pr := range []cgnatProbe{conflictProbe, {Failed: true}} {
				res := resolveNetfilterMode(true, mode, false, pr)
				if res.EffectiveMode != "" || res.Warning != "" {
					t.Errorf("windows mode %q: got %+v, want empty", mode, res)
				}
			}
		}
	})

	t.Run("linux auto + probe failed -> omit flag with warning", func(t *testing.T) {
		for _, router := range []bool{false, true} {
			res := resolveNetfilterMode(false, NetfilterAuto, router, cgnatProbe{Failed: true})
			if res.EffectiveMode != "" || res.AutoMitigated || !strings.Contains(res.Warning, "CGNAT 探测失败，未调整 netfilter 模式") {
				t.Fatalf("router=%v: unexpected resolution: %+v", router, res)
			}
			args := strings.Join(buildJoinArgs("bash", "k", "", true, "", false, "", false, res.EffectiveMode), " ")
			if strings.Contains(args, "--netfilter-mode") {
				t.Fatalf("probe failure must not pass --netfilter-mode: %q", args)
			}
		}
	})

	t.Run("linux explicit mode ignores probe failure", func(t *testing.T) {
		res := resolveNetfilterMode(false, NetfilterOn, false, cgnatProbe{Failed: true})
		if res.EffectiveMode != NetfilterOn || res.Warning != "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux auto + conflict + regular node -> off with notice", func(t *testing.T) {
		res := resolveNetfilterMode(false, NetfilterAuto, false, conflictProbe)
		if res.EffectiveMode != NetfilterOff || !res.AutoMitigated || res.Notice == "" || res.Warning != "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux auto + conflict + router role -> on with warning", func(t *testing.T) {
		res := resolveNetfilterMode(false, NetfilterAuto, true, conflictProbe)
		if res.EffectiveMode != NetfilterOn || res.AutoMitigated || res.Warning == "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux auto + no conflict -> on", func(t *testing.T) {
		res := resolveNetfilterMode(false, NetfilterAuto, false, cgnatProbe{})
		if res.EffectiveMode != NetfilterOn || res.AutoMitigated || res.Notice != "" || res.Warning != "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux explicit off + router role -> off with warning", func(t *testing.T) {
		res := resolveNetfilterMode(false, NetfilterOff, true, cgnatProbe{})
		if res.EffectiveMode != NetfilterOff || res.Warning == "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux explicit nodivert/on honored", func(t *testing.T) {
		for _, m := range []string{NetfilterNodivert, NetfilterOn} {
			res := resolveNetfilterMode(false, m, true, conflictProbe)
			if res.EffectiveMode != m || res.Warning != "" {
				t.Fatalf("mode %q: unexpected resolution: %+v", m, res)
			}
		}
	})
}

func TestBuildJoinArgsNetfilterMode(t *testing.T) {
	bashOff := strings.Join(buildJoinArgs("bash", "k", "", true, "", false, "", false, NetfilterOff), " ")
	if !strings.Contains(bashOff, "--netfilter-mode=off") {
		t.Errorf("bash off missing flag: %q", bashOff)
	}

	shNodivert := strings.Join(buildJoinArgs("sh", "k", "", true, "", false, "", false, NetfilterNodivert), " ")
	if !strings.Contains(shNodivert, "--netfilter-mode=nodivert") {
		t.Errorf("sh nodivert missing flag: %q", shNodivert)
	}

	bashEmpty := strings.Join(buildJoinArgs("bash", "k", "", true, "", false, "", false, ""), " ")
	if strings.Contains(bashEmpty, "--netfilter-mode") {
		t.Errorf("empty mode must omit flag: %q", bashEmpty)
	}

	psOff := strings.Join(buildJoinArgs("powershell", "k", "", true, "", false, "", false, NetfilterOff), " ")
	if strings.Contains(psOff, "--netfilter-mode") {
		t.Errorf("powershell must never include --netfilter-mode: %q", psOff)
	}
}

func TestUpdateConfigNetfilterMode(t *testing.T) {
	h := newTestHandlers(t)

	// Default config exposes netfilter_mode = "auto".
	wGet := httptest.NewRecorder()
	cGet, _ := gin.CreateTestContext(wGet)
	cGet.Request = httptest.NewRequest(http.MethodGet, "/network/config", nil)
	h.getConfig(cGet)
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET status = %d", wGet.Code)
	}
	var getResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(wGet.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if getResp.Data["netfilter_mode"] != NetfilterAuto {
		t.Errorf("default netfilter_mode = %v, want %q", getResp.Data["netfilter_mode"], NetfilterAuto)
	}

	put := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/network/config", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		h.updateConfig(c)
		return w
	}

	wBad := put(`{"control_plane":"headscale","netfilter_mode":"bogus"}`)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid netfilter_mode: status = %d, want 400", wBad.Code)
	}

	wOK := put(`{"control_plane":"headscale","netfilter_mode":"off"}`)
	if wOK.Code != http.StatusOK {
		t.Fatalf("valid netfilter_mode: status = %d, body = %s", wOK.Code, wOK.Body.String())
	}
	if got := h.store.GetConfig().NetfilterMode; got != NetfilterOff {
		t.Errorf("stored NetfilterMode = %q, want %q", got, NetfilterOff)
	}
}
