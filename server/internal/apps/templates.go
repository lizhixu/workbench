package apps

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// splitLines splits a byte slice into lines, preserving empty lines.
func splitLines(raw []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, b := range raw {
		if b == '\n' {
			lines = append(lines, raw[start:i])
			start = i + 1
		}
	}
	if start < len(raw) {
		lines = append(lines, raw[start:])
	}
	return lines
}

// EnvField defines a configurable environment variable for an application template.
type EnvField struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Default     string `json:"default"`
	Required    bool   `json:"required"`
	IsSecret    bool   `json:"is_secret"`
}

// TemplateFile is a file a template materializes on the target host before
// the container starts (e.g. Headscale's config.yaml). Path is an absolute
// host path; Content may contain {{KEY}} placeholders substituted from the
// template's merged parameters (defaults + user-provided values).
type TemplateFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// AppTemplate defines a one-click installable application.
type AppTemplate struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Category      string   `json:"category"`
	Icon          string   `json:"icon"` // icon identifier
	Version       string   `json:"version"`
	Description   string   `json:"description"`
	Image         string   `json:"image"`
	Command       []string `json:"command,omitempty"` // extra args appended after the image (e.g. ["serve"])
	DefaultPort   int      `json:"default_port"`
	ContainerPort int      `json:"container_port"`
	DefaultVolume string   `json:"default_volume"`
	// DefaultVolumes is preferred over DefaultVolume when set: some templates
	// need more than one mount (Headscale: config + data).
	DefaultVolumes []string   `json:"default_volumes,omitempty"`
	EnvFields      []EnvField `json:"env_fields"`
	// ConfigParams are template parameters that do NOT become environment
	// variables: they feed ConfigFiles rendering (e.g. Headscale's
	// server_url inside config.yaml). Same shape as EnvFields so the create
	// form renders both lists with one component.
	ConfigParams []EnvField     `json:"config_params,omitempty"`
	ConfigFiles  []TemplateFile `json:"config_files,omitempty"`
	// HealthcheckPath, when set, makes ResolveTemplate build HealthcheckURL
	// from the resolved first host port (e.g. "/health" ->
	// http://127.0.0.1:18090/health). It must be an anonymous liveness
	// endpoint answering 2xx: the deploy pipeline treats anything else as
	// "not ready" and aborts the rollout after the probe window.
	HealthcheckPath string `json:"healthcheck_path,omitempty"`
}

// Catalog contains standard templates for one-click installation.
var Catalog = []AppTemplate{
	{
		ID:            "nginx",
		Name:          "Nginx Web Server",
		Category:      "web",
		Icon:          "GlobeOutline",
		Version:       "latest",
		Description:   "高性能 HTTP 与反向代理 Web 服务器，适用于静态网页、反向代理与负载均衡。",
		Image:         "nginx:alpine",
		DefaultPort:   80,
		ContainerPort: 80,
		DefaultVolume: "/opt/apps/nginx/html:/usr/share/nginx/html",
		EnvFields:     []EnvField{},
	},
	{
		ID:            "redis",
		Name:          "Redis In-Memory Database",
		Category:      "database",
		Icon:          "LayersOutline",
		Version:       "7.2-alpine",
		Description:   "超高性能内存键值数据库，支持持久化、缓存加速与消息队列。",
		Image:         "redis:7.2-alpine",
		DefaultPort:   6379,
		ContainerPort: 6379,
		DefaultVolume: "/opt/apps/redis/data:/data",
		EnvFields: []EnvField{
			{
				Key:         "PASSWORD",
				Label:       "访问密码 (可选)",
				Description: "留空则免密连接；填写则配置 requirepass 认证",
				Default:     "",
				IsSecret:    true,
			},
		},
	},
	{
		ID:            "mysql",
		Name:          "MySQL Relational Database",
		Category:      "database",
		Icon:          "ServerOutline",
		Version:       "8.0",
		Description:   "全球主流开源关系型数据库系统，支持高并发事务与企业级持久化存储。",
		Image:         "mysql:8.0",
		DefaultPort:   3306,
		ContainerPort: 3306,
		DefaultVolume: "/opt/apps/mysql/data:/var/lib/mysql",
		EnvFields: []EnvField{
			{
				Key:         "MYSQL_ROOT_PASSWORD",
				Label:       "Root 密码",
				Description: "root 超级管理员登录密码",
				Default:     "root123456",
				Required:    true,
				IsSecret:    true,
			},
			{
				Key:         "MYSQL_DATABASE",
				Label:       "默认数据库名称",
				Description: "容器首次启动时自动创建的数据库名",
				Default:     "app_db",
			},
		},
	},
	{
		ID:            "postgres",
		Name:          "PostgreSQL Database",
		Category:      "database",
		Icon:          "FileTrayStackedOutline",
		Version:       "16-alpine",
		Description:   "强大可靠的开源对象关系型数据库，支持丰富的数据类型与 JSON 扩展。",
		Image:         "postgres:16-alpine",
		DefaultPort:   5432,
		ContainerPort: 5432,
		DefaultVolume: "/opt/apps/postgres/data:/var/lib/postgresql/data",
		EnvFields: []EnvField{
			{
				Key:         "POSTGRES_PASSWORD",
				Label:       "Postgres 密码",
				Description: "默认管理员 postgres 用户的登录密码",
				Default:     "postgres123",
				Required:    true,
				IsSecret:    true,
			},
			{
				Key:         "POSTGRES_DB",
				Label:       "默认数据库名称",
				Description: "容器首次启动时创建的数据库",
				Default:     "watchman_db",
			},
		},
	},
	{
		ID:            "safeline",
		Name:          "雷池 SafeLine WAF 社区版",
		Category:      "security",
		Icon:          "ShieldCheckmarkOutline",
		Version:       "latest",
		Description:   "长亭科技开源 Web 应用防火墙 (WAF)，阻断 SQL 注入、XSS 等攻击。",
		Image:         "chaitin/safeline-tengine:latest",
		DefaultPort:   9443,
		ContainerPort: 9443,
		DefaultVolume: "/opt/apps/safeline/data:/app/data",
		EnvFields:     []EnvField{},
	},
	{
		ID:            "headscale",
		Name:          "Headscale",
		Category:      "network",
		Icon:          "GitNetworkOutline",
		Version:       "0.29.3",
		Description:   "开源 Tailscale 控制面（Headscale），自建异地组网服务端：部署后在「异地组网 → 控制面设置」把登录服务器地址改成这里填的地址，主机即可加入该组网；预授权密钥在本应用详情页「预授权密钥」卡片一键生成并可写入组网预设。config.yaml 由模板自动生成，重新部署会覆盖手改内容。",
		Image:         "headscale/headscale:0.29.3",
		Command:       []string{"serve"},
		DefaultPort:   18090,
		ContainerPort: 8080,
		DefaultVolumes: []string{
			"/opt/apps/headscale/config:/etc/headscale",
			"/opt/apps/headscale/data:/var/lib/headscale",
		},
		// headscale's /key is the Noise public-key endpoint the Tailscale
		// client calls with a `?v=` capability parameter; without it the
		// handler answers 400, so it can never pass a 2xx health probe. The
		// anonymous liveness endpoint is /health (no auth, 200 + JSON).
		HealthcheckPath: "/health",
		ConfigParams: []EnvField{
			{
				Key:         "SERVER_URL",
				Label:       "登录服务器地址 (server_url)",
				Description: "客户端连接 Headscale 的地址：绑了域名时自动用域名（HTTPS 开关决定 http/https，启用 HTTPS 需证书就绪后客户端才连得上），未绑域名则用部署主机公网 IP + 18090；自动值可手改，改成域名或内网地址后不再自动覆盖",
				Required:    true,
			},
			{
				Key:         "DERP_MAPS",
				Label:       "自建 DERP map 地址（可选，逗号分隔）",
				Description: "组网数据的中继线路来源。留空只走 Tailscale 官方公共 DERP；客户端连不上或中继慢时，先自建 derper，再把它的 derpmap 地址填在这里（官方源始终保留兜底，最多 4 个）",
			},
		},
		ConfigFiles: []TemplateFile{
			{
				Path: "/opt/apps/headscale/config/config.yaml",
				Content: `# 由 Watchman 应用中心 Headscale 模板自动生成。
# server_url 请改模板参数后重新部署；重新部署会覆盖本文件，手改内容会被还原。
server_url: "{{SERVER_URL}}"
listen_addr: 0.0.0.0:8080
metrics_listen_addr: 127.0.0.1:9090
grpc_listen_addr: 127.0.0.1:50443
grpc_allow_insecure: false
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:{{DERP_URLS}}
  auto_update_enabled: true
  update_frequency: 3h
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
    write_ahead_log: true
log:
  level: info
  format: text
policy:
  mode: file
  path: ""
dns:
  magic_dns: false
  base_domain: watchman.mesh
  nameservers:
    global:
      - 1.1.1.1
      - 8.8.8.8
`,
			},
		},
	},
}

// GetTemplate returns the AppTemplate by ID.
func GetTemplate(id string) (*AppTemplate, bool) {
	for _, t := range Catalog {
		if t.ID == id {
			return &t, true
		}
	}
	return nil, false
}

// mergedTemplateParams merges a template's declared parameters (env fields
// plus config params) with defaults and user-provided values from
// app.TemplateParams. A provided empty string falls back to the field
// default; required fields must end up non-empty.
func mergedTemplateParams(tpl *AppTemplate, app *Application) (map[string]string, error) {
	fields := append(append([]EnvField{}, tpl.EnvFields...), tpl.ConfigParams...)
	merged := make(map[string]string, len(fields))
	for _, field := range fields {
		val := field.Default
		if provided, exists := app.TemplateParams[field.Key]; exists && provided != "" {
			val = provided
		}
		if field.Required && val == "" {
			return nil, fmt.Errorf("模板 %s 缺少必填参数: %s", tpl.Name, field.Label)
		}
		if val != "" {
			merged[field.Key] = val
		}
	}
	return merged, nil
}

// validateHeadscaleServerURL checks the login-server URL clients will dial:
// an http(s) URL with a host and, when present, a port in range. It runs at
// ResolveTemplate so a bad value fails the deploy fast instead of producing
// a config the container chokes on.
func validateHeadscaleServerURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("Headscale 登录服务器地址非法，应为 http(s)://host[:port]，形如 http://<公网IP>:18090")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("Headscale 登录服务器地址端口非法: %s", port)
		}
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("Headscale 登录服务器地址不应包含路径、查询参数或用户信息")
	}
	return nil
}

// headscaleDefaultDerpURL is Tailscale's public DERP map: the bootstrap path
// when the control plane has no self-hosted relay of its own.
const headscaleDefaultDerpURL = "https://controlplane.tailscale.com/derpmap/default"

// maxHeadscaleDerpMaps caps custom DERP maps: every additional map is one more
// relay set the control plane pulls and clients probe, and the official map is
// always kept below.
const maxHeadscaleDerpMaps = 4

// parseDerpMaps splits the comma/newline separated DERP map URLs, drops blanks
// and validates the shape. TemplateFiles and ResolveTemplate share it so a
// value that renders is also a value that was checked.
func parseDerpMaps(raw string) ([]string, error) {
	frags := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	out := make([]string, 0, len(frags))
	for _, f := range frags {
		u, err := url.Parse(f)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return nil, fmt.Errorf("DERP map 地址非法，应为 http(s)://host[:port][/path]: %s", f)
		}
		if port := u.Port(); port != "" {
			n, perr := strconv.Atoi(port)
			if perr != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("DERP map 地址端口非法: %s", f)
			}
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("DERP map 地址不应包含用户信息、查询参数或锚点: %s", f)
		}
		out = append(out, f)
	}
	if len(out) > maxHeadscaleDerpMaps {
		return nil, fmt.Errorf("自定义 DERP map 最多 %d 个（已填 %d 个）", maxHeadscaleDerpMaps, len(out))
	}
	return out, nil
}

// headscaleDerpBlock renders the indented children of `derp:` in config.yaml.
// The official public map is always listed first (a self-hosted derper can be
// unreachable or not yet ready, and dropping it would leave clients with no
// fallback), custom maps are appended below it.
func headscaleDerpBlock(raw string) (string, error) {
	custom, err := parseDerpMaps(raw)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("\n  urls:\n    - " + headscaleDefaultDerpURL)
	for _, u := range custom {
		if u == headscaleDefaultDerpURL {
			continue
		}
		b.WriteString("\n    - " + u)
	}
	return b.String(), nil
}

// TemplateFiles renders a template's ConfigFiles for an application,
// substituting {{KEY}} placeholders from the merged parameters in a single
// pass (values are never re-scanned, so a value containing {{...}} cannot
// trigger a second substitution).
func TemplateFiles(app *Application) ([]TemplateFile, error) {
	tpl, ok := GetTemplate(app.TemplateID)
	if !ok {
		return nil, fmt.Errorf("未知的应用模板: %s", app.TemplateID)
	}
	if len(tpl.ConfigFiles) == 0 {
		return nil, nil
	}
	params, err := mergedTemplateParams(tpl, app)
	if err != nil {
		return nil, err
	}
	pairs := make([]string, 0, len(params)*2)
	// DERP 的中继列表不是用户直接输入的 YAML，而是按「官方源垫底 + 自定义
	// derpmap」渲染成缩进好的 urls 块，缩进只能在这里拼。
	if tpl.ID == "headscale" {
		block, err := headscaleDerpBlock(params["DERP_MAPS"])
		if err != nil {
			return nil, err
		}
		params["DERP_URLS"] = block
	}
	for k, v := range params {
		pairs = append(pairs, "{{"+k+"}}", v)
	}
	replacer := strings.NewReplacer(pairs...)
	out := make([]TemplateFile, 0, len(tpl.ConfigFiles))
	for _, f := range tpl.ConfigFiles {
		out = append(out, TemplateFile{Path: f.Path, Content: replacer.Replace(f.Content)})
	}
	return out, nil
}

// ResolveTemplate populates the Application's runtime fields based on its TemplateID and TemplateParams.
func ResolveTemplate(app *Application) error {
	tpl, ok := GetTemplate(app.TemplateID)
	if !ok {
		return fmt.Errorf("未知的应用模板: %s", app.TemplateID)
	}

	app.Image = tpl.Image
	if app.Image == "" {
		return fmt.Errorf("模板 %s 缺少镜像配置", tpl.ID)
	}

	params, err := mergedTemplateParams(tpl, app)
	if err != nil {
		return err
	}

	// Merge environment variables: only EnvFields become env vars;
	// ConfigParams feed ConfigFiles rendering instead (see TemplateFiles).
	if app.EnvVars == nil {
		app.EnvVars = make(map[string]string)
	}
	for _, field := range tpl.EnvFields {
		if val, ok := params[field.Key]; ok {
			app.EnvVars[field.Key] = val
		}
	}

	// Headscale's server_url lands in config.yaml, not in env: validate it
	// here so a bad value fails the deploy fast.
	if tpl.ID == "headscale" {
		if err := validateHeadscaleServerURL(params["SERVER_URL"]); err != nil {
			return err
		}
		if _, err := parseDerpMaps(params["DERP_MAPS"]); err != nil {
			return err
		}
	}

	// Container command: the engine appends it after the image.
	// headscale/headscale ships Entrypoint /ko-app/headscale with no default
	// Cmd, so a bare `docker run` would exit printing usage; the template
	// must pass ["serve"].
	if len(tpl.Command) > 0 {
		app.Command = append([]string{}, tpl.Command...)
	}

	// Redis password: the redis image does not honor a PASSWORD env var, so
	// a filled password must reach the server as a command argument
	// (docker-entrypoint.sh execs its args, replacing the default
	// `redis-server`). Empty password keeps the image default (no auth).
	// The env var is inert for this image; don't pass it along.
	if tpl.ID == "redis" {
		if pwd, ok := params["PASSWORD"]; ok {
			app.Command = []string{"redis-server", "--requirepass", pwd}
			delete(app.EnvVars, "PASSWORD")
		}
	}

	// Default port mapping
	if len(app.Ports) == 0 && tpl.DefaultPort > 0 && tpl.ContainerPort > 0 {
		app.Ports = []PortMapping{{Host: tpl.DefaultPort, Container: tpl.ContainerPort}}
	}

	// Default volumes (multi-volume preferred; single-volume kept for old templates).
	if len(app.Volumes) == 0 {
		if len(tpl.DefaultVolumes) > 0 {
			app.Volumes = append([]string{}, tpl.DefaultVolumes...)
		} else if tpl.DefaultVolume != "" {
			app.Volumes = []string{tpl.DefaultVolume}
		}
	}

	// Healthcheck URL from the resolved first host port.
	if app.HealthcheckURL == "" && tpl.HealthcheckPath != "" && len(app.Ports) > 0 {
		app.HealthcheckURL = fmt.Sprintf("http://127.0.0.1:%d%s", app.Ports[0].Host, tpl.HealthcheckPath)
	}

	return nil
}

// healLegacyHealthcheckURL repairs the auto-derived Headscale liveness URL on
// records written before the template pointed at /health.
//
// The old template used /key, the Noise public-key endpoint: it expects the
// client's `?v=` capability parameter and answers 400 without it, so the
// deploy pipeline's 2xx-only probe could never pass and every first rollout
// died in "健康检查未通过". Only the auto-generated loopback form is rewritten
// — a URL the operator typed by hand is left exactly as-is.
func healLegacyHealthcheckURL(a *Application) {
	if a == nil || a.SourceType != "template" || a.TemplateID != "headscale" {
		return
	}
	const prefix = "http://127.0.0.1:"
	const legacyPath = "/key"
	if !strings.HasPrefix(a.HealthcheckURL, prefix) || !strings.HasSuffix(a.HealthcheckURL, legacyPath) {
		return
	}
	port := strings.TrimSuffix(strings.TrimPrefix(a.HealthcheckURL, prefix), legacyPath)
	if port == "" {
		return
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return
		}
	}
	a.HealthcheckURL = prefix + port + "/health"
}
