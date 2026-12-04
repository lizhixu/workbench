package apps

import (
	"strings"
	"testing"
)

func TestValidateTemplateParams(t *testing.T) {
	base := &Application{SourceType: "template", TemplateID: "headscale"}

	if err := validateTemplateParams(base, map[string]string{"SERVER_URL": "http://203.0.113.10:18090"}); err != nil {
		t.Errorf("valid params rejected: %v", err)
	}
	if err := validateTemplateParams(base, map[string]string{"SERVER_URL": "ftp://203.0.113.10"}); err == nil {
		t.Error("non-http(s) server_url must be rejected")
	}
	if err := validateTemplateParams(base, nil); err == nil {
		t.Error("missing required server_url must be rejected")
	}
	if err := validateTemplateParams(base, map[string]string{
		"SERVER_URL": "http://203.0.113.10:18090",
		"DERP_MAPS":  "not-a-url",
	}); err == nil {
		t.Error("malformed DERP map must be rejected")
	}

	// The validation pass must not leak resolved fields into the record it
	// borrows: the stored app has to stay exactly as the caller built it.
	if base.EnvVars != nil || base.TemplateParams != nil || base.Ports != nil ||
		base.Volumes != nil || base.Command != nil || base.HealthcheckURL != "" || base.Image != "" {
		t.Errorf("validation mutated the base record: %+v", base)
	}
}

func TestGetTemplateHeadscale(t *testing.T) {
	tpl, ok := GetTemplate("headscale")
	if !ok {
		t.Fatal("headscale template missing from Catalog")
	}
	if tpl.Image != "headscale/headscale:0.29.3" {
		t.Errorf("image = %q, want headscale/headscale:0.29.3", tpl.Image)
	}
	if len(tpl.Command) != 1 || tpl.Command[0] != "serve" {
		t.Errorf("command = %v, want [serve]", tpl.Command)
	}
	if tpl.DefaultPort != 18090 || tpl.ContainerPort != 8080 {
		t.Errorf("ports = %d:%d, want 18090:8080", tpl.DefaultPort, tpl.ContainerPort)
	}
	if len(tpl.DefaultVolumes) != 2 {
		t.Fatalf("default volumes = %v, want 2 entries (config + data)", tpl.DefaultVolumes)
	}
	// /key is Headscale's Noise public-key endpoint: it needs the client's
	// `?v=` parameter and answers 400 without it, so it can never satisfy the
	// 2xx-only health probe. /health is the anonymous liveness endpoint.
	if tpl.HealthcheckPath != "/health" {
		t.Errorf("healthcheck path = %q, want /health", tpl.HealthcheckPath)
	}
	if len(tpl.ConfigParams) != 2 {
		t.Fatalf("config params = %+v, want SERVER_URL + 可选 DERP_MAPS", tpl.ConfigParams)
	}
	if tpl.ConfigParams[0].Key != "SERVER_URL" || !tpl.ConfigParams[0].Required {
		t.Errorf("config params[0] = %+v, want required SERVER_URL", tpl.ConfigParams[0])
	}
	if tpl.ConfigParams[1].Key != "DERP_MAPS" || tpl.ConfigParams[1].Required {
		t.Errorf("config params[1] = %+v, want optional DERP_MAPS", tpl.ConfigParams[1])
	}
	if len(tpl.ConfigFiles) != 1 || tpl.ConfigFiles[0].Path != "/opt/apps/headscale/config/config.yaml" {
		t.Errorf("config files = %+v, want one config.yaml", tpl.ConfigFiles)
	}
}

func headscaleApp(serverURL string) *Application {
	return &Application{
		SourceType:     "template",
		TemplateID:     "headscale",
		TemplateParams: map[string]string{"SERVER_URL": serverURL},
	}
}

func TestResolveTemplateHeadscale(t *testing.T) {
	app := headscaleApp("http://203.0.113.10:18090")
	if err := ResolveTemplate(app); err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if app.Image != "headscale/headscale:0.29.3" {
		t.Errorf("image = %q", app.Image)
	}
	if len(app.Command) != 1 || app.Command[0] != "serve" {
		t.Errorf("command = %v, want [serve]", app.Command)
	}
	if len(app.Ports) != 1 || app.Ports[0].Host != 18090 || app.Ports[0].Container != 8080 {
		t.Errorf("ports = %+v, want [{18090 8080}]", app.Ports)
	}
	if len(app.Volumes) != 2 {
		t.Errorf("volumes = %v, want config + data mounts", app.Volumes)
	}
	if app.HealthcheckURL != "http://127.0.0.1:18090/health" {
		t.Errorf("healthcheck URL = %q, want the anonymous liveness endpoint /health", app.HealthcheckURL)
	}
	if len(app.EnvVars) != 0 {
		t.Errorf("env vars = %v, want none (SERVER_URL lives in config.yaml, not env)", app.EnvVars)
	}
}

func TestResolveTemplateHeadscaleMissingServerURL(t *testing.T) {
	if err := ResolveTemplate(headscaleApp("")); err == nil {
		t.Error("expected error for missing required SERVER_URL")
	}
}

func TestResolveTemplateHeadscaleBadServerURL(t *testing.T) {
	for _, bad := range []string{
		"not a url",
		"ftp://example.com:18090",
		"http://example.com:99999",
		"http://example.com:18090/some/path",
		"http://user@example.com:18090",
		"http://example.com:18090?x=1",
	} {
		if err := ResolveTemplate(headscaleApp(bad)); err == nil {
			t.Errorf("SERVER_URL %q: expected error", bad)
		}
	}
}

func TestTemplateFilesHeadscale(t *testing.T) {
	app := headscaleApp("http://203.0.113.10:18090")
	files, err := TemplateFiles(app)
	if err != nil {
		t.Fatalf("TemplateFiles: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("files = %d, want 1", len(files))
	}
	if files[0].Path != "/opt/apps/headscale/config/config.yaml" {
		t.Errorf("path = %q", files[0].Path)
	}
	if strings.Contains(files[0].Content, "{{") {
		t.Errorf("unrendered placeholder left in config:\n%s", files[0].Content)
	}
	for _, want := range []string{
		`server_url: "http://203.0.113.10:18090"`,
		"listen_addr: 0.0.0.0:8080",
		"private_key_path: /var/lib/headscale/noise_private.key",
		"v4: 100.64.0.0/10",
		"v6: fd7a:115c:a1e0::/48",
		"path: /var/lib/headscale/db.sqlite",
		"base_domain: watchman.mesh",
	} {
		if !strings.Contains(files[0].Content, want) {
			t.Errorf("rendered config missing %q", want)
		}
	}
}

func TestTemplateFilesHeadscaleDerpMaps(t *testing.T) {
	const official = "https://controlplane.tailscale.com/derpmap/default"

	// 未填自定义地址：只下发官方公共 DERP map，且 derp 块缩进正确
	app := headscaleApp("http://203.0.113.10:18090")
	files, err := TemplateFiles(app)
	if err != nil {
		t.Fatalf("TemplateFiles: %v", err)
	}
	wantDefault := "derp:\n  urls:\n    - " + official + "\n  auto_update_enabled: true"
	if !strings.Contains(files[0].Content, wantDefault) {
		t.Errorf("默认 DERP 块不符合预期:\n%s", files[0].Content)
	}

	// 填了自建 derpmap：官方源垫底，自定义地址依次追加
	app = headscaleApp("http://203.0.113.10:18090")
	app.TemplateParams["DERP_MAPS"] = "https://derp.example.com/derpmap/default，https://relay.example.net/map\n" + official
	files, err = TemplateFiles(app)
	if err != nil {
		t.Fatalf("TemplateFiles with custom DERP: %v", err)
	}
	wantCustom := "    - " + official +
		"\n    - https://derp.example.com/derpmap/default" +
		"\n    - https://relay.example.net/map\n  auto_update_enabled: true"
	if !strings.Contains(files[0].Content, wantCustom) {
		t.Errorf("自定义 DERP 块不符合预期（官方源应垫底且不重复）:\n%s", files[0].Content)
	}
	if strings.Count(files[0].Content, official) != 1 {
		t.Errorf("官方 DERP map 被重复渲染:\n%s", files[0].Content)
	}

	// 非法地址在部署前置校验就失败
	for _, bad := range []string{
		"derp.example.com",
		"ftp://derp.example.com/map",
		"https://derp.example.com:70000/map",
		"https://derp.example.com/map?x=1",
	} {
		badApp := headscaleApp("http://203.0.113.10:18090")
		badApp.TemplateParams["DERP_MAPS"] = bad
		if err := ResolveTemplate(badApp); err == nil {
			t.Errorf("DERP_MAPS %q: expected error", bad)
		}
		if _, err := TemplateFiles(badApp); err == nil {
			t.Errorf("DERP_MAPS %q: TemplateFiles should refuse", bad)
		}
	}

	// 数量上限
	tooMany := headscaleApp("http://203.0.113.10:18090")
	tooMany.TemplateParams["DERP_MAPS"] = "https://a.example.com/map,https://b.example.com/map,https://c.example.com/map,https://d.example.com/map,https://e.example.com/map"
	if err := ResolveTemplate(tooMany); err == nil {
		t.Error("超过 4 个自定义 DERP map 应报错")
	}
}

func TestResolveTemplateRedisWithPassword(t *testing.T) {
	app := &Application{
		SourceType:     "template",
		TemplateID:     "redis",
		TemplateParams: map[string]string{"PASSWORD": "s3cret pass"},
	}
	if err := ResolveTemplate(app); err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	want := []string{"redis-server", "--requirepass", "s3cret pass"}
	if len(app.Command) != len(want) {
		t.Fatalf("command = %v, want %v", app.Command, want)
	}
	for i := range want {
		if app.Command[i] != want[i] {
			t.Fatalf("command = %v, want %v", app.Command, want)
		}
	}
	if _, ok := app.EnvVars["PASSWORD"]; ok {
		t.Errorf("PASSWORD must not be passed as env (the image ignores it): %v", app.EnvVars)
	}
	// The password reaches the container only as a shell-quoted argv, never
	// as a bare word in the run line.
	got := buildRunCommand("n", nil, nil, app.Image, app.Command)
	if !strings.Contains(got, "'--requirepass' 's3cret pass'") {
		t.Errorf("run command does not carry the quoted password arg: %q", got)
	}
}

func TestResolveTemplateRedisNoPassword(t *testing.T) {
	for _, params := range []map[string]string{
		nil,
		{"PASSWORD": ""},
	} {
		app := &Application{SourceType: "template", TemplateID: "redis", TemplateParams: params}
		if err := ResolveTemplate(app); err != nil {
			t.Fatalf("ResolveTemplate: %v", err)
		}
		if len(app.Command) != 0 {
			t.Errorf("params %v: command = %v, want none (image default, no auth)", params, app.Command)
		}
		if len(app.EnvVars) != 0 {
			t.Errorf("params %v: env vars = %v, want none", params, app.EnvVars)
		}
	}
}

func TestResolveTemplateNginxUnchanged(t *testing.T) {
	app := &Application{SourceType: "template", TemplateID: "nginx"}
	if err := ResolveTemplate(app); err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if len(app.Command) != 0 {
		t.Errorf("nginx must not gain a command, got %v", app.Command)
	}
	if app.HealthcheckURL != "" {
		t.Errorf("nginx healthcheck URL = %q, want empty", app.HealthcheckURL)
	}
	if len(app.Volumes) != 1 || app.Volumes[0] != "/opt/apps/nginx/html:/usr/share/nginx/html" {
		t.Errorf("volumes = %v", app.Volumes)
	}
}

// The health probe only accepts 2xx, so a template's HealthcheckPath must be
// an anonymous liveness endpoint. Headscale's /key is the Noise public-key
// endpoint and answers 400 without the client's `?v=` parameter — pointing the
// probe there made every rollout die after the full probe window while the
// container itself was perfectly healthy.
func TestTemplateHealthcheckPathsAreLivenessEndpoints(t *testing.T) {
	for _, tpl := range Catalog {
		if tpl.HealthcheckPath == "" {
			continue
		}
		if tpl.ID == "headscale" && tpl.HealthcheckPath == "/key" {
			t.Errorf("template %s healthcheck points at /key, which answers 400 without ?v=", tpl.ID)
		}
	}
	found := false
	for _, tpl := range Catalog {
		if tpl.ID == "headscale" {
			found = true
			if tpl.HealthcheckPath != "/health" {
				t.Errorf("headscale healthcheck path = %q, want /health", tpl.HealthcheckPath)
			}
		}
	}
	if !found {
		t.Error("headscale template missing from Catalog")
	}
}

func TestHealLegacyHealthcheckURL(t *testing.T) {
	cases := []struct {
		name string
		app  *Application
		want string
	}{
		{
			name: "legacy headscale loopback URL is repaired",
			app: &Application{
				SourceType: "template", TemplateID: "headscale",
				HealthcheckURL: "http://127.0.0.1:18090/key",
			},
			want: "http://127.0.0.1:18090/health",
		},
		{
			name: "already repaired URL is untouched",
			app: &Application{
				SourceType: "template", TemplateID: "headscale",
				HealthcheckURL: "http://127.0.0.1:18090/health",
			},
			want: "http://127.0.0.1:18090/health",
		},
		{
			name: "operator-typed URL keeps its own path",
			app: &Application{
				SourceType: "template", TemplateID: "headscale",
				HealthcheckURL: "http://127.0.0.1:18090/api/v1/health",
			},
			want: "http://127.0.0.1:18090/api/v1/health",
		},
		{
			name: "non-loopback host is never rewritten",
			app: &Application{
				SourceType: "template", TemplateID: "headscale",
				HealthcheckURL: "http://10.0.0.5:18090/key",
			},
			want: "http://10.0.0.5:18090/key",
		},
		{
			name: "non-headscale template untouched",
			app: &Application{
				SourceType: "template", TemplateID: "nginx",
				HealthcheckURL: "http://127.0.0.1:18090/key",
			},
			want: "http://127.0.0.1:18090/key",
		},
		{
			name: "non-template app untouched",
			app: &Application{
				SourceType:     "image",
				HealthcheckURL: "http://127.0.0.1:18090/key",
			},
			want: "http://127.0.0.1:18090/key",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			healLegacyHealthcheckURL(tc.app)
			if tc.app.HealthcheckURL != tc.want {
				t.Errorf("healthcheck URL = %q, want %q", tc.app.HealthcheckURL, tc.want)
			}
		})
	}
}

func TestBuildRunCommand(t *testing.T) {
	got := buildRunCommand("watchman-app-x-next", []string{"-e 'FOO=bar'"}, []string{"-p 18090:8080"}, "headscale/headscale:0.29.3", []string{"serve"})
	want := "docker rm -f 'watchman-app-x-next' 2>/dev/null; docker run -d --name 'watchman-app-x-next' --restart unless-stopped -e 'FOO=bar' -p 18090:8080 'headscale/headscale:0.29.3' 'serve'"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// No command: nothing appended after the image, no trailing space.
	got = buildRunCommand("n", nil, nil, "nginx:alpine", nil)
	if strings.HasSuffix(got, " ") {
		t.Errorf("trailing space with no command: %q", got)
	}
	if !strings.HasSuffix(got, "'nginx:alpine'") {
		t.Errorf("expected command to end with the image: %q", got)
	}
}
