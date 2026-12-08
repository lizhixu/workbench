package network

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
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

func TestResolveNetfilterMode(t *testing.T) {
	t.Run("windows never passes netfilter-mode", func(t *testing.T) {
		for _, mode := range []string{"auto", "on", "nodivert", "off"} {
			res := resolveNetfilterMode("powershell", mode, false, true, []string{"DNS 100.100.2.136"})
			if res.EffectiveMode != "" {
				t.Errorf("powershell mode %q: got EffectiveMode=%q, want empty", mode, res.EffectiveMode)
			}
		}
	})

	t.Run("linux auto + conflict + regular node -> off with notice", func(t *testing.T) {
		res := resolveNetfilterMode("bash", NetfilterAuto, false, true, []string{"DNS 100.100.2.136"})
		if res.EffectiveMode != NetfilterOff || !res.AutoMitigated || res.Notice == "" || res.Warning != "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux auto + conflict + router role -> on with warning", func(t *testing.T) {
		res := resolveNetfilterMode("bash", NetfilterAuto, true, true, []string{"DNS 100.100.2.136"})
		if res.EffectiveMode != NetfilterOn || res.AutoMitigated || res.Warning == "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux auto + no conflict -> on", func(t *testing.T) {
		res := resolveNetfilterMode("bash", NetfilterAuto, false, false, nil)
		if res.EffectiveMode != NetfilterOn || res.AutoMitigated || res.Notice != "" || res.Warning != "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux explicit off + router role -> off with warning", func(t *testing.T) {
		res := resolveNetfilterMode("bash", NetfilterOff, true, false, nil)
		if res.EffectiveMode != NetfilterOff || res.Warning == "" {
			t.Fatalf("unexpected resolution: %+v", res)
		}
	})

	t.Run("linux explicit nodivert/on honored", func(t *testing.T) {
		for _, m := range []string{NetfilterNodivert, NetfilterOn} {
			res := resolveNetfilterMode("sh", m, true, true, []string{"DNS 100.100.2.136"})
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
