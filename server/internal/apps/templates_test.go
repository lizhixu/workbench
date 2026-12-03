package apps

import (
	"strings"
	"testing"
)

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
	if tpl.HealthcheckPath != "/key" {
		t.Errorf("healthcheck path = %q, want /key", tpl.HealthcheckPath)
	}
	if len(tpl.ConfigParams) != 1 || tpl.ConfigParams[0].Key != "SERVER_URL" || !tpl.ConfigParams[0].Required {
		t.Errorf("config params = %+v, want one required SERVER_URL", tpl.ConfigParams)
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
	app := headscaleApp("http://35.212.206.45:18090")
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
	if app.HealthcheckURL != "http://127.0.0.1:18090/key" {
		t.Errorf("healthcheck URL = %q", app.HealthcheckURL)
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
	app := headscaleApp("http://35.212.206.45:18090")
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
		`server_url: "http://35.212.206.45:18090"`,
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
