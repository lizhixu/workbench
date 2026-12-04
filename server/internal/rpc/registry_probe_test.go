package rpc

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// zstaticProvinceCode resolves the province segment of host location
// strings (ip-api.com "RegionName-City" form); unrecognized values fall
// back to Beijing.
func TestZstaticProvinceCode(t *testing.T) {
	cases := map[string]string{
		"浙江省-杭州市":       "zj",
		"浙江省":           "zj",
		"浙江 杭州":         "zj",
		"浙江杭州":          "zj",
		"北京市-朝阳区":       "bj",
		"上海市":           "sh",
		"重庆市-渝北区":       "cq",
		"黑龙江省-哈尔滨市":     "hl",
		"内蒙古自治区-呼和浩特市":  "nm",
		"广西壮族自治区-南宁市":   "gx",
		"新疆维吾尔自治区-乌鲁木齐": "xj",
		"宁夏回族自治区-银川市":   "nx",
		"西藏自治区-拉萨":      "xz",
		"四川省-成都市":       "sc",
		"广东省深圳市":        "gd",
		"中国":            "bj",
		"":              "bj",
		"   ":           "bj",
		"Atlantis":      "bj",
		"香港":            "bj",
	}
	for location, want := range cases {
		if got := zstaticProvinceCode(location); got != want {
			t.Errorf("zstaticProvinceCode(%q) = %q, want %q", location, got, want)
		}
	}
}

// IsMainlandLocation decides the Docker install path (domestic mirror set vs
// the official script), so it must not mistake an overseas region or a
// special administrative region for a mainland host — and a failed geo lookup
// ("") must stay unknown rather than be silently classified as domestic.
func TestIsMainlandLocation(t *testing.T) {
	cases := map[string]bool{
		"浙江省-杭州市":       true,
		"浙江 杭州":         true,
		"广东省深圳市":        true,
		"新疆维吾尔自治区-乌鲁木齐": true,
		"中国":            true,
		"中国 北京":         true,
		"中国大陆":          true,
		// ip-api localizes the country but not the region name, so mainland
		// hosts commonly report pinyin ("Zhejiang-杭州") instead.
		"Zhejiang-杭州":       true,
		"Zhejiang":           true,
		"Inner Mongolia":     true,
		"Guangxi Zhuang":     true,
		"Xinjiang Uygur":     true,
		"中国香港":          false,
		"香港":            false,
		"Hong Kong":      false,
		"台湾":            false,
		"":              false,
		"   ":           false,
		"Tokyo":         false,
		"东京":            false,
		"Singapore":     false,
		"California":    false,
		"Atlantis":      false,
	}
	for location, want := range cases {
		if got := IsMainlandLocation(location); got != want {
			t.Errorf("IsMainlandLocation(%q) = %v, want %v", location, got, want)
		}
	}
}

// DefaultProbeTargets builds one Zstatic node per carrier for the host's
// province, falling back to Beijing for unknown locations.
func TestDefaultProbeTargets(t *testing.T) {
	want := map[string]string{
		carrierTelecom: "zj-ct-v4.ip.zstaticcdn.com:80",
		carrierUnicom:  "zj-cu-v4.ip.zstaticcdn.com:80",
		carrierMobile:  "zj-cm-v4.ip.zstaticcdn.com:80",
	}
	if got := DefaultProbeTargets("浙江省-杭州市"); !reflect.DeepEqual(got, want) {
		t.Fatalf("zhejiang: got %v, want %v", got, want)
	}
	want = map[string]string{
		carrierTelecom: "bj-ct-v4.ip.zstaticcdn.com:80",
		carrierUnicom:  "bj-cu-v4.ip.zstaticcdn.com:80",
		carrierMobile:  "bj-cm-v4.ip.zstaticcdn.com:80",
	}
	if got := DefaultProbeTargets(""); !reflect.DeepEqual(got, want) {
		t.Fatalf("empty location: got %v, want %v", got, want)
	}
}

// normalizeProbeTargets accepts host[:port] endpoints (port defaulting to
// 80), treats empty values as "carrier disabled", and rejects everything
// else.
func TestNormalizeProbeTargets(t *testing.T) {
	ok := map[string]string{
		"telecom": "zj-ct-v4.ip.zstaticcdn.com:80",
		"unicom":  "gd-cu-v4.ip.zstaticcdn.com", // port defaults to 80
		"mobile":  "  192.0.2.1:8080  ",         // trimmed, explicit port
	}
	got, err := normalizeProbeTargets(ok)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := map[string]string{
		carrierTelecom: "zj-ct-v4.ip.zstaticcdn.com:80",
		carrierUnicom:  "gd-cu-v4.ip.zstaticcdn.com:80",
		carrierMobile:  "192.0.2.1:8080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized = %v, want %v", got, want)
	}

	// An explicit but empty port takes the default; IPv6 literals are stored
	// in bracketed host:port form so the agent can dial them as-is.
	v6, err := normalizeProbeTargets(map[string]string{
		"telecom": "example.com:", // empty port -> 80
		"unicom":  "2001:db8::1",  // bare literal -> [..]:80
		"mobile":  "[2001:db8::2]:8080",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wantV6 := map[string]string{
		carrierTelecom: "example.com:80",
		carrierUnicom:  "[2001:db8::1]:80",
		carrierMobile:  "[2001:db8::2]:8080",
	}
	if !reflect.DeepEqual(v6, wantV6) {
		t.Fatalf("normalized = %v, want %v", v6, wantV6)
	}

	// Empty map / all-empty values mean "no carrier probed".
	if got, err := normalizeProbeTargets(nil); err != nil || got != nil {
		t.Fatalf("nil: got (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := normalizeProbeTargets(map[string]string{"telecom": "  "}); err != nil || got != nil {
		t.Fatalf("blank value: got (%v, %v), want (nil, nil)", got, err)
	}

	bad := map[string]map[string]string{
		"URL scheme":      {"telecom": "https://www.zstaticcdn.com/"},
		"scheme-less URL": {"telecom": "//zj-ct-v4.ip.zstaticcdn.com"},
		"space inside":    {"telecom": "zj-ct-v4.ip.zstaticcdn.com :80"},
		"port 0":          {"telecom": "zj-ct-v4.ip.zstaticcdn.com:0"},
		"port 65536":      {"telecom": "zj-ct-v4.ip.zstaticcdn.com:65536"},
		"port not number": {"telecom": "zj-ct-v4.ip.zstaticcdn.com:http"},
		"empty host":      {"telecom": ":80"},
		"bad host chars":  {"telecom": "zj ct;rm -rf:v4.ip.zstaticcdn.com:80"},
		"over-long host":  {"telecom": strings.Repeat("a", 254) + ".com"},
		"unknown carrier": {"carrier": "zj-ct-v4.ip.zstaticcdn.com:80"},
		"path in target":  {"telecom": "zj-ct-v4.ip.zstaticcdn.com:80/ping"},
	}
	for name, raw := range bad {
		if _, err := normalizeProbeTargets(raw); err == nil {
			t.Errorf("%s: normalizeProbeTargets(%q) should fail", name, raw)
		}
	}
}

// EffectiveProbeTargets gates on the per-host switch, prefers stored
// targets, and falls back to the Zstatic defaults of the host location.
func TestEffectiveProbeTargets(t *testing.T) {
	if got := EffectiveProbeTargets(nil); got != nil {
		t.Fatalf("nil agent: got %v, want nil", got)
	}
	off := &Agent{ProbeEnabled: false, Location: "浙江省-杭州市", ProbeTargets: map[string]string{"telecom": "a:80"}}
	if got := EffectiveProbeTargets(off); got != nil {
		t.Fatalf("disabled: got %v, want nil", got)
	}

	on := &Agent{ProbeEnabled: true, Location: "浙江省-杭州市", ProbeTargets: map[string]string{"telecom": "zj-ct-v4.ip.zstaticcdn.com:80"}}
	want := map[string]string{carrierTelecom: "zj-ct-v4.ip.zstaticcdn.com:80"}
	if got := EffectiveProbeTargets(on); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored targets: got %v, want %v", got, want)
	}

	// Blank carrier values are skipped, not probed.
	partial := &Agent{ProbeEnabled: true, Location: "浙江省-杭州市", ProbeTargets: map[string]string{"telecom": "zj-ct-v4.ip.zstaticcdn.com:80", "mobile": "  "}}
	want = map[string]string{carrierTelecom: "zj-ct-v4.ip.zstaticcdn.com:80"}
	if got := EffectiveProbeTargets(partial); !reflect.DeepEqual(got, want) {
		t.Fatalf("partial targets: got %v, want %v", got, want)
	}

	// No stored targets at all → Zstatic defaults for the host location.
	fallback := &Agent{ProbeEnabled: true, Location: "四川省-成都市"}
	want = map[string]string{
		carrierTelecom: "sc-ct-v4.ip.zstaticcdn.com:80",
		carrierUnicom:  "sc-cu-v4.ip.zstaticcdn.com:80",
		carrierMobile:  "sc-cm-v4.ip.zstaticcdn.com:80",
	}
	if got := EffectiveProbeTargets(fallback); !reflect.DeepEqual(got, want) {
		t.Fatalf("default targets: got %v, want %v", got, want)
	}
}

// SetAgentBilling persists valid per-carrier targets and rejects invalid
// ones without leaving the agent half-mutated.
func TestSetAgentBillingProbeTargets(t *testing.T) {
	r := NewRegistry("", slog.Default())
	r.agents["h1"] = &Agent{ID: "h1", Hostname: "a"}

	cfg := HostBillingConfig{
		ProbeEnabled: true,
		ProbeTargets: map[string]string{"telecom": "zj-ct-v4.ip.zstaticcdn.com", "unicom": "", "mobile": "192.0.2.1:8080"},
	}
	if err := r.SetAgentBilling("h1", cfg); err != nil {
		t.Fatalf("set valid targets: %v", err)
	}
	want := map[string]string{carrierTelecom: "zj-ct-v4.ip.zstaticcdn.com:80", carrierMobile: "192.0.2.1:8080"}
	if got := r.agents["h1"].ProbeTargets; !reflect.DeepEqual(got, want) {
		t.Fatalf("stored targets = %v, want %v", got, want)
	}
	if !r.agents["h1"].ProbeEnabled {
		t.Fatal("probe_enabled should be stored")
	}

	// Invalid carrier key: nothing on the agent may change.
	bad := HostBillingConfig{ProbeEnabled: false, ProbeTargets: map[string]string{"carrier": "zj-ct-v4.ip.zstaticcdn.com:80"}}
	if err := r.SetAgentBilling("h1", bad); err == nil {
		t.Fatal("unknown carrier should be rejected")
	}
	if got := r.agents["h1"].ProbeTargets; !reflect.DeepEqual(got, want) {
		t.Fatalf("rejected save clobbered targets: %v", got)
	}
	if !r.agents["h1"].ProbeEnabled {
		t.Fatal("rejected save must not clear probe_enabled")
	}

	// Disabling probing is a valid update (targets cleared).
	if err := r.SetAgentBilling("h1", HostBillingConfig{ProbeEnabled: false}); err != nil {
		t.Fatalf("disable probing: %v", err)
	}
	if r.agents["h1"].ProbeEnabled || r.agents["h1"].ProbeTargets != nil {
		t.Fatalf("expected probing disabled with no targets, got enabled=%v targets=%v",
			r.agents["h1"].ProbeEnabled, r.agents["h1"].ProbeTargets)
	}
}

// PushRuntimeConfig delivers a billing-modal edit to a connected agent
// without waiting for a reconnect; offline agents are skipped silently and
// receive the same config from RegisterResponse on their next (re)connect.
func TestPushRuntimeConfig(t *testing.T) {
	r := NewRegistry("", slog.Default())
	r.agents["h1"] = &Agent{ID: "h1", Hostname: "a", Location: "浙江省-杭州市", TrafficResetDay: 15}
	r.hubs["h1"] = newHub("h1", 30, r)
	r.hubs["h1"].MockConnectForTest()

	// Probing off: the agent must receive an empty target map.
	if !r.PushRuntimeConfig("h1") {
		t.Fatal("push to connected hub should report success")
	}
	msg, ok := r.hubs["h1"].RecvForTest(time.Second)
	if !ok {
		t.Fatal("expected a ConfigUpdate on the hub channel")
	}
	cfg := msg.GetConfigUpdate()
	if cfg == nil {
		t.Fatalf("expected ConfigUpdate payload, got %T", msg.GetPayload())
	}
	if len(cfg.GetProbeTargets()) != 0 {
		t.Fatalf("probe disabled: want empty targets, got %v", cfg.GetProbeTargets())
	}
	if cfg.GetTrafficResetDay() != 15 {
		t.Fatalf("traffic_reset_day = %d, want 15", cfg.GetTrafficResetDay())
	}

	// Enable probing with no stored targets: the resolved Zstatic defaults
	// must be pushed.
	if err := r.SetAgentBilling("h1", HostBillingConfig{ProbeEnabled: true, TrafficResetDay: 21}); err != nil {
		t.Fatalf("enable probing: %v", err)
	}
	if !r.PushRuntimeConfig("h1") {
		t.Fatal("push to connected hub should report success")
	}
	msg, ok = r.hubs["h1"].RecvForTest(time.Second)
	if !ok {
		t.Fatal("expected a second ConfigUpdate on the hub channel")
	}
	cfg = msg.GetConfigUpdate()
	want := DefaultProbeTargets("浙江省-杭州市")
	if !reflect.DeepEqual(cfg.GetProbeTargets(), want) {
		t.Fatalf("pushed targets = %v, want %v", cfg.GetProbeTargets(), want)
	}
	if cfg.GetTrafficResetDay() != 21 {
		t.Fatalf("traffic_reset_day = %d, want 21", cfg.GetTrafficResetDay())
	}

	// Custom targets override the defaults.
	if err := r.SetAgentBilling("h1", HostBillingConfig{
		ProbeEnabled:    true,
		ProbeTargets:    map[string]string{"telecom": "192.0.2.1:8080"},
		TrafficResetDay: 21,
	}); err != nil {
		t.Fatalf("store custom target: %v", err)
	}
	if !r.PushRuntimeConfig("h1") {
		t.Fatal("push to connected hub should report success")
	}
	msg, _ = r.hubs["h1"].RecvForTest(time.Second)
	if got := msg.GetConfigUpdate().GetProbeTargets(); !reflect.DeepEqual(got, map[string]string{carrierTelecom: "192.0.2.1:8080"}) {
		t.Fatalf("pushed custom targets = %v", got)
	}

	// Offline/unknown agents are skipped without error (config arrives on
	// reconnect via RegisterResponse).
	if r.PushRuntimeConfig("ghost") {
		t.Fatal("unknown agent should report push failure")
	}
}
