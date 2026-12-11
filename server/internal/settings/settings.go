// Package settings is the unified settings store (settings-center Phase 2).
//
// It replaces the old per-user terminal prefs store (internal/prefs): a single
// JSON document holds every setting, addressed by dotted keys, in two scopes:
//
//	system – control-plane wide, admin-only (registry is empty in Phase 2;
//	         Phase 3 adds system keys here)
//	user   – per login name, readable and writable by the owning user only
//
// Every key is declared in Definitions with its kind, default and validation
// rules. Writes are validated before they are persisted, so a bad value is
// rejected at the API instead of corrupting the file. Unknown keys are
// rejected as well: the registry is the whitelist.
//
// On first start the store migrates the legacy term_prefs.json automatically
// (renamed to term_prefs.json.migrated afterwards; the original data is kept).
//
// Secrets (AI API keys, Git provider tokens, …) deliberately stay in their
// dedicated stores and never enter this KV: this store holds configuration,
// not credentials.
//
// Persistence follows the same pattern as the other server stores: a single
// JSON file under the data directory, guarded by a mutex, written via
// temp-file + rename so a crash cannot leave a half-written document.
package settings

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Scope is the visibility/ownership of a setting key.
type Scope string

const (
	// ScopeSystem is control-plane wide and admin-only.
	ScopeSystem Scope = "system"
	// ScopeUser is per login name.
	ScopeUser Scope = "user"
)

// Kind is the value type of a setting key.
type Kind string

const (
	KindString Kind = "string"
	KindInt    Kind = "int"
	KindBool   Kind = "bool"
	KindEnum   Kind = "enum"
)

// Definition describes one setting key: scope, type, default and rules.
type Definition struct {
	Key   string
	Scope Scope
	Kind  Kind
	// Title is the human label; it also feeds the settings search UI later.
	Title string
	// Default is the effective value when the user never saved one.
	Default any
	// Enum lists the accepted values (KindEnum only).
	Enum []string
	// Min/Max bound accepted values (KindInt only).
	Min int
	Max int
	// MaxLen bounds the length (KindString only).
	MaxLen int
	// Reject lists characters that must not appear (KindString only).
	Reject string
	// DefaultOnEmpty maps an empty string / 0 to Default, mirroring the old
	// prefs behavior where an unset field fell back to its default instead
	// of failing validation.
	DefaultOnEmpty bool
	// Validate runs after the generic kind checks for domain-specific rules.
	// A nil Validate means no extra rule.
	Validate func(v any) error
}

// Terminal color themes the web terminal can render. The server validates
// against this list so a typo is rejected instead of silently falling back.
const (
	TermThemeGitHubDark    = "GitHub Dark"
	TermThemeDracula       = "Dracula"
	TermThemeMiku          = "Miku"
	TermThemeSolarizedDark = "Solarized Dark"
	TermThemeMonokai       = "Monokai"
)

// TermThemes lists the selectable terminal themes, for the client to render a
// picker without hardcoding the list a second time.
func TermThemes() []string {
	return []string{
		TermThemeGitHubDark,
		TermThemeDracula,
		TermThemeMiku,
		TermThemeSolarizedDark,
		TermThemeMonokai,
	}
}

// Shells a terminal session may request. An empty DefaultShell means "let the
// agent pick the platform default" (bash on Linux, powershell on Windows).
const (
	ShellBash       = "bash"
	ShellSh         = "sh"
	ShellCmd        = "cmd"
	ShellPowerShell = "powershell"
)

// Font size bounds. Below 10 the terminal is unreadable; above 24 an 80-column
// shell no longer fits a normal browser window.
const (
	MinFontSize = 10
	MaxFontSize = 24
)

// Scrollback bounds. The buffer is per-session in browser memory, so an
// unbounded value would let one preference exhaust the tab's heap.
const (
	MinScrollback = 500
	MaxScrollback = 100000
)

// Certificate timing bounds (days before expiry). Renewal too early wastes CA
// quota; a reminder too late leaves no time to act. Short-lived certificates
// are additionally scaled to 1/3 of validity by the callers, so the bounds
// only constrain the configured base value.
const (
	MinCertDays          = 1
	MaxCertDays          = 90
	DefaultCertRenewDays = 30
)

// DefaultUIFontFamily is the default terminal font stack.
const DefaultUIFontFamily = `Consolas, "Cascadia Code", "Courier New", monospace`

// Definitions is the Phase 2 key registry: the old terminal preferences plus
// the UI theme mode migrated from browser localStorage.
var Definitions = []Definition{
	{Key: "appearance.theme_mode", Scope: ScopeUser, Kind: KindEnum, Title: "界面主题", Default: "dark", Enum: []string{"dark", "light"}},
	{Key: "terminal.theme", Scope: ScopeUser, Kind: KindEnum, Title: "终端配色主题", Default: TermThemeGitHubDark, Enum: TermThemes(), DefaultOnEmpty: true},
	{Key: "terminal.default_shell", Scope: ScopeUser, Kind: KindEnum, Title: "默认 Shell", Default: "", Enum: []string{"", ShellBash, ShellSh, ShellCmd, ShellPowerShell}},
	{Key: "terminal.font_family", Scope: ScopeUser, Kind: KindString, Title: "终端字体", Default: DefaultUIFontFamily, MaxLen: 200, Reject: "{};<>", DefaultOnEmpty: true},
	{Key: "terminal.font_size", Scope: ScopeUser, Kind: KindInt, Title: "终端字号", Default: 14, Min: MinFontSize, Max: MaxFontSize, DefaultOnEmpty: true},
	{Key: "terminal.cursor_blink", Scope: ScopeUser, Kind: KindBool, Title: "光标闪烁", Default: true},
	{Key: "terminal.scrollback", Scope: ScopeUser, Kind: KindInt, Title: "回滚行数", Default: 2000, Min: MinScrollback, Max: MaxScrollback, DefaultOnEmpty: true},
	// Phase 3: the settings AGENTS.md 3.12 requires but no UI had yet.
	{Key: "navigation.default_host_tab", Scope: ScopeUser, Kind: KindEnum, Title: "主机默认页签", Default: "files",
		Enum: []string{"files", "metrics", "sysinfo", "terminal", "docker", "vulnerabilities", "network"}},
	{Key: "appearance.show_tips", Scope: ScopeUser, Kind: KindBool, Title: "显示功能提示语", Default: true},
	{Key: "files.default_path", Scope: ScopeUser, Kind: KindString, Title: "文件管理默认路径", Default: "",
		MaxLen: 500, Validate: validateAbsPath},
	// 安全入口（宝塔式）：开启后只能通过秘密入口路径签发 cookie 后登录面板，
	// 直接访问常规页面/API 一律 404。system 域，管理员专属。
	{Key: "security.secure_entry_enabled", Scope: ScopeSystem, Kind: KindBool, Title: "安全入口", Default: false},
	{Key: "security.secure_entry_path", Scope: ScopeSystem, Kind: KindString, Title: "安全入口路径", Default: "",
		MaxLen: 64, Validate: validateSecureEntryPath},
	// 测试计划：开启后，控制端升级（重跑 deploy/install.sh）会跟踪预发布版本
	// （含 pre-release 的 GitHub Release）；关闭则只跟踪正式版。system 域，
	// 管理员专属。install.sh 在升级时从 <data>/settings.json 的 system 域读取。
	{Key: "system.join_beta_program", Scope: ScopeSystem, Kind: KindBool, Title: "加入测试计划", Default: false},

	// 面板时区（IANA 名称，如 Asia/Shanghai）：控制端进程本地时间与面板
	// 全部时间展示的基准；空 = 跟随服务器操作系统时区。Agent 的月流量
	// 计费周期仍按 Agent 所在主机的本地时间，不受此项影响。
	{Key: "server.timezone", Scope: ScopeSystem, Kind: KindString, Title: "面板时区", Default: "",
		MaxLen: 64, Validate: validateTimezone},

	// 面板域名与 SSL（system 域，管理员专属）：
	// 绑定域名后面板只能通过该域名访问（自动启用严格域名限制，
	// 直接 IP 访问将被拦截），解绑后恢复 IP 访问。该域名同时是面板
	// 对外地址的**唯一**配置来源（见 baseurl.go）；旧 server.public_url
	// 加载时一次性迁移进该键。
	{Key: "security.panel_domain", Scope: ScopeSystem, Kind: KindString, Title: "面板绑定域名", Default: "",
		MaxLen: 253, Validate: validateDomainName},

	// 面板附加域名（system 域，管理员专属）：主域名之外允许访问面板的别名域名
	// （如 Cloudflare 优选 / SaaS 自定义主机名），逗号分隔、最多 20 个。
	// 对外地址（Agent 安装命令、回调等）始终以主域名为准；附加域名只放行访问
	// 与 TLS 证书匹配。必须先绑定主域名；解绑主域名时一并清空。
	{Key: "security.panel_extra_domains", Scope: ScopeSystem, Kind: KindString, Title: "面板附加域名（CF 优选/别名）", Default: "",
		MaxLen: 2048, Validate: validateExtraDomains},

	// 面板 SSL / HTTPS（system 域，管理员专属）：
	{Key: "security.panel_ssl_enabled", Scope: ScopeSystem, Kind: KindBool, Title: "面板 SSL / HTTPS", Default: false},
	{Key: "security.panel_ssl_mode", Scope: ScopeSystem, Kind: KindEnum, Title: "证书来源", Default: "cert_center",
		Enum: []string{"cert_center", "custom"}},
	{Key: "security.panel_ssl_cert_id", Scope: ScopeSystem, Kind: KindString, Title: "证书中心证书 ID", Default: "", MaxLen: 64},
	{Key: "security.panel_ssl_cert_pem", Scope: ScopeSystem, Kind: KindString, Title: "自定义证书 (PEM)", Default: "", MaxLen: 65536},
	{Key: "security.panel_ssl_key_pem", Scope: ScopeSystem, Kind: KindString, Title: "自定义私钥 (PEM)", Default: "", MaxLen: 65536},
	{Key: "security.panel_force_https", Scope: ScopeSystem, Kind: KindBool, Title: "强制 HTTPS 访问", Default: false},

	// 面板监听端口（system 域，管理员专属）：在面板里直接改主监听端口，
	// 保存即热切换，不用改 systemd unit、不用重启。0 = 跟随 -http 启动
	// 参数（安装脚本默认 18789），也是启动端口不可用时的兜底。80/443 拒绝，
	// 宝塔模式下两个端口归应用反代容器独占。
	{Key: "security.panel_http_port", Scope: ScopeSystem, Kind: KindInt, Title: "面板监听端口", Default: panelPortKeyFollowFlag,
		Min: panelPortMin, Max: panelPortMax, Validate: validatePanelHTTPPort},

	// 证书中心（system 域，管理员专属）：
	// 自动续期在「到期前 N 天」触发；手动签发/手动上传的证书不会自动续期，
	// 到期前 N 天经告警中心提醒一次。短期证书两侧都按有效期 1/3 自适应收紧（取较小者）。
	{Key: "certs.auto_renew_days", Scope: ScopeSystem, Kind: KindInt, Title: "证书自动续期提前天数", Default: DefaultCertRenewDays, Min: MinCertDays, Max: MaxCertDays, DefaultOnEmpty: true},
	{Key: "certs.expiry_reminder_days", Scope: ScopeSystem, Kind: KindInt, Title: "手动证书到期提醒提前天数", Default: DefaultCertRenewDays, Min: MinCertDays, Max: MaxCertDays, DefaultOnEmpty: true},

	// Agent 接入（system 域，管理员专属）：
	// Agent 回连控制面的 gRPC 地址，新装机与已纳管共用同一入口：安装脚本
	// 用它生成 -server 参数；保存后立即向所有在线 Agent 下发，离线 Agent
	// 在下次连回旧主控时经 RegisterResponse 收到同一目标。Agent 先 TCP
	// 预检目标地址，通了才切换拨号地址并持久化，不通则留在原主控。默认空
	// 表示跟随面板对外地址（面板域名或访问 IP）+ :9090；面板域名走
	// Cloudflare 等不转发 9090 的代理时，填服务端直连地址（如
	// direct.example.com 或直连 IP）。保存即时生效，无需重启；重新保存同一
	// 地址可再次下发。旧 agent.redirect_to 在加载时一次性并入本键。
	{Key: "agent.grpc_host", Scope: ScopeSystem, Kind: KindString, Title: "Agent 直连接入地址", Default: "",
		MaxLen: 253, Validate: validateAgentGRPCHost},
}

// validateAbsPath accepts an empty value (OS default applies) or an absolute
// path: Unix-style or a Windows drive path.
func validateAbsPath(v any) error {
	s, _ := v.(string)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "/") {
		return nil
	}
	if len(s) >= 3 && isASCIILetter(s[0]) && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return nil
	}
	return errors.New("文件管理默认路径必须是绝对路径（/ 开头或盘符路径）")
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

var secureEntryPathRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{5,63}$`)

// validateSecureEntryPath 校验安全入口路径：空表示未配置；非空必须 6~64 位
// 的 URL 安全字符（字母数字/_/-，首字符不能是 -/_，避免与路由语义混淆）。
func validateSecureEntryPath(v any) error {
	s, _ := v.(string)
	if s == "" {
		return nil
	}
	if !secureEntryPathRe.MatchString(s) {
		return errors.New("安全入口路径必须为 6~64 位字母、数字、_、-，且首字符为字母或数字")
	}
	return nil
}

// validateDomainName 校验面板绑定域名（RFC-1035，小写规范）。
func validateDomainName(v any) error {
	s, _ := v.(string)
	if s == "" {
		return nil
	}
	s = strings.TrimSpace(strings.ToLower(s))
	if strings.Contains(s, "://") || strings.Contains(s, ":") {
		return errors.New("面板域名必须是纯域名（如 panel.example.com），无需包含 http(s):// 或端口")
	}
	if len(s) > 253 {
		return errors.New("域名长度不能超过 253 个字符")
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("域名段长度必须在 1~63 个字符之间")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("域名段不能以连字符 '-' 开头或结尾")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return errors.New("域名只允许包含字母、数字与连字符 '-'")
			}
		}
	}
	return nil
}

// maxExtraPanelDomains bounds security.panel_extra_domains.
const maxExtraPanelDomains = 20

// ParseDomainList splits a comma / semicolon / whitespace separated host list,
// lowercases and trims every entry and drops duplicates (order preserved).
func ParseDomainList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		d := strings.ToLower(strings.TrimSpace(f))
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

// validateExtraDomains accepts an empty value or up to maxExtraPanelDomains
// valid multi-label hostnames (no IP literals, scheme or port).
func validateExtraDomains(v any) error {
	s, _ := v.(string)
	list := ParseDomainList(s)
	if len(list) > maxExtraPanelDomains {
		return fmt.Errorf("附加域名最多 %d 个", maxExtraPanelDomains)
	}
	for _, d := range list {
		if net.ParseIP(d) != nil {
			return fmt.Errorf("附加域名不能是 IP 地址: %s", d)
		}
		if !strings.Contains(d, ".") {
			return fmt.Errorf("附加域名必须是完整域名（如 cf.example.com）: %s", d)
		}
		if err := validateDomainName(d); err != nil {
			return fmt.Errorf("附加域名 %s 无效: %w", d, err)
		}
	}
	return nil
}

// validateAgentGRPCHost accepts an empty value (follow the panel address)
// or a host / host:port agents dial directly: no scheme, no path, valid
// hostname or IP, optional port 1-65535. IPv6 must be bracketed with a port
// ([::1]:9090); a bare IPv6 literal is rejected as ambiguous.
func validateAgentGRPCHost(v any) error {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if strings.Contains(s, "://") || strings.Contains(s, "/") {
		return errors.New("Agent 直连接入地址不能包含协议头或路径（如 direct.example.com:9090）")
	}
	if len(s) > 253 {
		return errors.New("Agent 直连接入地址长度不能超过 253 个字符")
	}
	host := s
	if strings.Contains(s, ":") {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return errors.New("Agent 直连接入地址格式不正确（如 direct.example.com:9090，IPv6 请用 [::1]:9090 形式）")
		}
		if p == "" {
			return errors.New("Agent 直连接入地址端口不能为空")
		}
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return errors.New("Agent 直连接入地址端口必须在 1~65535 之间")
		}
		host = h
	}
	if host == "" {
		return errors.New("Agent 直连接入地址主机名不能为空")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	return validateDomainName(host)
}

// validateTimezone accepts an empty value (follow the server OS timezone) or
// an IANA timezone name loadable by time.LoadLocation (e.g. Asia/Shanghai,
// UTC). Anything else would silently fall back to UTC in Go, so reject it.
func validateTimezone(v any) error {
	s, _ := v.(string)
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if _, err := time.LoadLocation(s); err != nil {
		return errors.New("时区必须是有效的 IANA 名称，例如 Asia/Shanghai（留空表示跟随服务器系统时区）")
	}
	return nil
}

// defByKey indexes Definitions for validation lookups.
var defByKey = func() map[string]Definition {
	m := make(map[string]Definition, len(Definitions))
	for _, d := range Definitions {
		m[d.Key] = d
	}
	return m
}()

// normalize validates one raw JSON value against the key's definition and
// returns its canonical form. Unknown keys and invalid values are rejected.
func (d Definition) normalize(raw json.RawMessage) (json.RawMessage, error) {
	var v any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&v); err != nil {
		return nil, fmt.Errorf("%s: 无效的 JSON 值: %w", d.Key, err)
	}
	switch d.Kind {
	case KindEnum, KindString:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s 必须是字符串", d.Key)
		}
		s = strings.TrimSpace(s)
		if s == "" && d.DefaultOnEmpty {
			if def, ok := d.Default.(string); ok {
				s = def
			}
		}
		if d.Kind == KindEnum {
			allowed := false
			for _, e := range d.Enum {
				if s == e {
					allowed = true
					break
				}
			}
			if !allowed {
				return nil, fmt.Errorf("%s 不支持的值: %q", d.Key, s)
			}
		} else {
			if d.MaxLen > 0 && len(s) > d.MaxLen {
				return nil, fmt.Errorf("%s 过长（最多 %d 字符）", d.Key, d.MaxLen)
			}
			// A font-family string ends up in a CSS declaration in the
			// browser, so reject the characters that could break out of it.
			if d.Reject != "" && strings.ContainsAny(s, d.Reject) {
				return nil, fmt.Errorf("%s 包含非法字符", d.Key)
			}
		}
		v = s
	case KindInt:
		f, ok := v.(float64)
		if !ok || f != math.Trunc(f) {
			return nil, fmt.Errorf("%s 必须是整数", d.Key)
		}
		n := int(f)
		if n == 0 && d.DefaultOnEmpty {
			if def, ok := d.Default.(int); ok {
				n = def
			}
		}
		if n < d.Min || n > d.Max {
			return nil, fmt.Errorf("%s 需在 %d-%d 之间", d.Key, d.Min, d.Max)
		}
		v = n
	case KindBool:
		if _, ok := v.(bool); !ok {
			return nil, fmt.Errorf("%s 必须是布尔值", d.Key)
		}
	default:
		return nil, fmt.Errorf("%s: 未知的值类型", d.Key)
	}
	if d.Validate != nil {
		if err := d.Validate(v); err != nil {
			return nil, err
		}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%s: 编码失败: %w", d.Key, err)
	}
	return out, nil
}

// TerminalPrefs is the typed view of the terminal.* keys for one user.
type TerminalPrefs struct {
	Theme        string `json:"theme"`
	DefaultShell string `json:"default_shell"`
	FontFamily   string `json:"font_family"`
	FontSize     int    `json:"font_size"`
	CursorBlink  bool   `json:"cursor_blink"`
	Scrollback   int    `json:"scrollback"`
}

// AppearancePrefs is the typed view of the appearance.* keys for one user.
type AppearancePrefs struct {
	ThemeMode string `json:"theme_mode"`
}

// PanelSecurityConfig is the typed view of panel domain and SSL security settings.
// Strict domain checking is derived: a non-empty PanelDomain means the panel
// is only reachable through that domain. PanelDomain is also the only
// configured source for the panel's outbound base URL; without it the address
// comes from the inbound request (see BaseURL in baseurl.go).
type PanelSecurityConfig struct {
	PanelDomain  string   `json:"panel_domain"`
	ExtraDomains []string `json:"panel_extra_domains"`
	SSLEnabled   bool     `json:"ssl_enabled"`
	SSLMode      string   `json:"ssl_mode"`
	SSLCertID    string   `json:"ssl_cert_id"`
	SSLCertPEM   string   `json:"ssl_cert_pem"`
	SSLKeyPEM    string   `json:"ssl_key_pem"`
	ForceHTTPS   bool     `json:"force_https"`
}

// AllDomains lists every host the panel answers for: the primary domain first,
// then the extra domains (lowercased, deduplicated). Empty when no primary
// domain is bound (the panel is then reachable by IP).
func (p PanelSecurityConfig) AllDomains() []string {
	primary := strings.ToLower(strings.TrimSpace(p.PanelDomain))
	if primary == "" {
		return []string{}
	}
	out := []string{primary}
	seen := map[string]struct{}{primary: {}}
	for _, d := range p.ExtraDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

// MatchesDomain reports whether host (no port, case-insensitive) is the
// primary or one of the extra panel domains.
func (p PanelSecurityConfig) MatchesDomain(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, d := range p.AllDomains() {
		if d == host {
			return true
		}
	}
	return false
}

// document is the on-disk shape of settings.json.
type document struct {
	System map[string]json.RawMessage            `json:"system"`
	Users  map[string]map[string]json.RawMessage `json:"users"`
}

// Store persists settings keyed by scope (and username for user scope).
type Store struct {
	mu       sync.Mutex
	dataDir  string
	log      *slog.Logger
	system   map[string]json.RawMessage
	users    map[string]map[string]json.RawMessage
	onChange func()
	// onPanelDomainChange, when set, is fired after a committed system-scope
	// write actually changes security.panel_domain (bind, change or unbind),
	// outside the store lock, with the previous and next values. The cert
	// wiring uses it to pause auto-renew on orphaned panel IP certificates
	// the moment the domain binds, instead of waiting for the renewal scan.
	onPanelDomainChange func(oldDomain, newDomain string)
	// onAgentGRPCHostChange, when set, is fired after a committed
	// system-scope write touches agent.grpc_host (set, change or
	// clear), outside the store lock. The RPC registry uses it to push
	// the new dial address to every connected agent the same instant
	// it commits; settings itself stays decoupled from the rpc package.
	onAgentGRPCHostChange func()
	// onPanelPortChange, when set, binds a new panel listen port before a
	// write that changes security.panel_http_port is committed (see
	// PanelPortHook in panel_port.go).
	onPanelPortChange PanelPortHook
	// servingProvider reports what the panel actually serves right now
	// (standard-port listeners + primary port), supplied by the panel
	// security layer. Nil when not wired (tests, reset tools); BaseURL
	// then falls back to the setting-only rule.
	servingProvider func() ServingState
	// panelCertResolver, when set, looks up an already-usable certificate ID in
	// the Certificate Center covering a newly bound panel domain so binding
	// enables HTTPS atomically instead of locking out HTTPS-only ports.
	panelCertResolver PanelCertResolver
	// panelCertVerifier, when set, validates an explicit cert_id carried by a
	// domain-changing write before it is committed with SSL enabled.
	panelCertVerifier PanelCertVerifier
}

// PanelCertResolver resolves an existing usable certificate ID for a domain.
type PanelCertResolver func(domain string) (certID string)

// PanelCertVerifier validates that a Certificate Center record exists, covers
// domain (SAN match) and has complete private-key material. It returns a
// user-facing error when the certificate cannot serve the domain.
type PanelCertVerifier func(certID, domain string) error

// NewStore loads settings from disk, migrating the legacy term_prefs.json on
// first run.
func NewStore(dataDir string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Store{
		dataDir: dataDir,
		log:     log,
		system:  map[string]json.RawMessage{},
		users:   map[string]map[string]json.RawMessage{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) path() string {
	return filepath.Join(s.dataDir, "settings.json")
}

func (s *Store) legacyPath() string {
	return filepath.Join(s.dataDir, "term_prefs.json")
}

func (s *Store) load() error {
	if s.dataDir == "" {
		return nil
	}
	data, err := os.ReadFile(s.path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s.migrateLegacy()
		}
		return fmt.Errorf("read settings.json: %w", err)
	}
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse settings.json: %w", err)
	}
	if doc.System != nil {
		s.system = doc.System
	}
	if doc.Users != nil {
		s.users = doc.Users
	}
	s.migrateRetiredPublicURL()
	s.migrateRetiredRedirectTo()
	return nil
}

// migrateRetiredRedirectTo folds the retired agent.redirect_to setting
// into agent.grpc_host once, then drops it. The two were merged into one
// dial address: new installs and already-enrolled agents read the same
// key, so a leftover redirect target must not silently stop applying.
// grpc_host wins when both are set; the redirect value is dropped with a
// warning instead of overwriting an address the operator chose for the
// surviving key.
func (s *Store) migrateRetiredRedirectTo() {
	raw, ok := s.system["agent.redirect_to"]
	if !ok {
		return
	}
	delete(s.system, "agent.redirect_to")

	var legacy string
	_ = json.Unmarshal(raw, &legacy)
	legacy = strings.TrimSpace(legacy)
	if legacy != "" {
		var current string
		_ = json.Unmarshal(s.system["agent.grpc_host"], &current)
		if strings.TrimSpace(current) == "" {
			if encoded, err := json.Marshal(legacy); err == nil {
				s.system["agent.grpc_host"] = encoded
				s.log.Info("migrated retired agent.redirect_to setting to agent.grpc_host", "target", legacy)
			}
		} else {
			s.log.Warn("retired agent.redirect_to ignored: agent.grpc_host is already set", "redirect_to", legacy, "grpc_host", strings.TrimSpace(current))
		}
	}

	if err := s.save(); err != nil {
		s.log.Warn("drop retired agent.redirect_to setting", "err", err)
	}
}

// migrateRetiredPublicURL folds the retired server.public_url setting into
// security.panel_domain once, then drops it. The binding is the panel's only
// configured address source, so without this an upgraded deployment that
// never bound a domain would start advertising whatever IP a browser happens
// to use (agent install commands, Git webhooks, version info). The write goes
// straight to the in-memory map: SetMany's certificate reset is for
// admin-initiated domain changes, not for preserving an address that is
// already in use.
func (s *Store) migrateRetiredPublicURL() {
	raw, ok := s.system["server.public_url"]
	if !ok {
		return
	}
	delete(s.system, "server.public_url")

	var legacy string
	_ = json.Unmarshal(raw, &legacy)
	domain, droppedPort := legacyPanelDomain(legacy)
	if domain == "" {
		if strings.TrimSpace(legacy) != "" {
			s.log.Warn("retired server.public_url has no usable hostname; bind a panel domain in 系统设置 → 面板域名与证书", "value", legacy)
		}
	} else {
		var current string
		_ = json.Unmarshal(s.system["security.panel_domain"], &current)
		if strings.TrimSpace(current) == "" {
			if encoded, err := json.Marshal(domain); err == nil {
				s.system["security.panel_domain"] = encoded
				s.log.Info("migrated retired server.public_url setting to the bound panel domain", "domain", domain, "dropped_port", droppedPort)
			}
		} else {
			s.log.Warn("retired server.public_url ignored: a panel domain is already bound", "domain", strings.TrimSpace(current))
		}
	}

	if err := s.save(); err != nil {
		s.log.Warn("drop retired server.public_url setting", "err", err)
	}
}

// legacyPanelDomain extracts a bindable panel domain from a retired explicit
// base URL, plus the port that cannot survive the migration. Only a hostname
// works: an IP cannot be a panel domain, and the domain is served on the
// standard ports, so a non-standard port has no equivalent in the
// single-source model.
func legacyPanelDomain(raw string) (domain, droppedPort string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || net.ParseIP(host) != nil || validateDomainName(host) != nil {
		return "", ""
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	return host, port
}

// save persists the live document via temp-file + rename so a crash cannot
// leave a half-written settings.json behind.
func (s *Store) save() error {
	return writeDocument(s.dataDir, document{System: s.system, Users: s.users})
}

// writeDocument persists an arbitrary document the same way save does, so
// SetMany can write its candidate maps to disk before swapping them into the
// live in-memory state.
func writeDocument(dataDir string, doc document) error {
	if dataDir == "" {
		return nil
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, "settings-*.json")
	if err != nil {
		return fmt.Errorf("create temp settings file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write temp settings file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp settings file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("chmod temp settings file: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dataDir, "settings.json")); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("replace settings.json: %w", err)
	}
	return nil
}

// legacyPrefs mirrors the old prefs.Prefs JSON shape for migration.
type legacyPrefs struct {
	Theme        string `json:"theme"`
	DefaultShell string `json:"default_shell"`
	FontFamily   string `json:"font_family"`
	FontSize     int    `json:"font_size"`
	CursorBlink  bool   `json:"cursor_blink"`
	Scrollback   int    `json:"scrollback"`
}

// migrateLegacy imports term_prefs.json into the new document. It runs only
// when settings.json does not exist yet. The legacy file is renamed (not
// deleted) so the original data is always recoverable.
func (s *Store) migrateLegacy() error {
	data, err := os.ReadFile(s.legacyPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read term_prefs.json: %w", err)
	}
	var entries map[string]legacyPrefs
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parse term_prefs.json: %w", err)
	}
	migrated := 0
	for username, p := range entries {
		kv := map[string]json.RawMessage{}
		set := func(key string, v any) {
			raw, err := json.Marshal(v)
			if err != nil {
				return
			}
			if norm, err := defByKey[key].normalize(raw); err == nil {
				kv[key] = norm
			} else {
				s.log.Warn("legacy pref failed validation, using default",
					"user", username, "key", key, "err", err)
			}
		}
		set("terminal.theme", p.Theme)
		set("terminal.default_shell", p.DefaultShell)
		set("terminal.font_family", p.FontFamily)
		set("terminal.font_size", p.FontSize)
		set("terminal.cursor_blink", p.CursorBlink)
		set("terminal.scrollback", p.Scrollback)
		s.users[username] = kv
		migrated++
	}
	if err := s.save(); err != nil {
		return err
	}
	bak := s.legacyPath() + ".migrated"
	if err := os.Rename(s.legacyPath(), bak); err != nil {
		s.log.Warn("migrated prefs but could not rename legacy file", "err", err)
		return nil
	}
	s.log.Info("migrated legacy term_prefs.json to settings.json", "users", migrated)
	return nil
}

// effective returns the stored value for key, or the definition default when
// nothing was saved. Callers must hold at least a read lock; all public
// methods lock.
func (s *Store) effective(scope Scope, username, key string) json.RawMessage {
	def, ok := defByKey[key]
	if !ok || def.Scope != scope {
		return nil
	}
	if scope == ScopeSystem {
		if raw, ok := s.system[key]; ok {
			return raw
		}
	} else {
		if kv, ok := s.users[username]; ok {
			if raw, ok := kv[key]; ok {
				return raw
			}
		}
	}
	raw, _ := json.Marshal(def.Default)
	return raw
}

// Get returns the effective value of one key (stored value or default).
func (s *Store) Get(scope Scope, username, key string) json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effective(scope, username, key)
}

// effectiveAll is the lock-free core of Effective.
func (s *Store) effectiveAll(scope Scope, username string) map[string]any {
	out := make(map[string]any, len(Definitions))
	for _, d := range Definitions {
		if d.Scope != scope {
			continue
		}
		var v any
		if err := json.Unmarshal(s.effective(scope, username, d.Key), &v); err == nil {
			out[d.Key] = v
		}
	}
	return out
}

// Effective returns every registered key of a scope with its effective value.
func (s *Store) Effective(scope Scope, username string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveAll(scope, username)
}

// storedKeysAll is the lock-free core of StoredKeys.
func (s *Store) storedKeysAll(scope Scope, username string) []string {
	keys := []string{}
	collect := func(kv map[string]json.RawMessage) {
		for k := range kv {
			if def, ok := defByKey[k]; ok && def.Scope == scope {
				keys = append(keys, k)
			}
		}
	}
	if scope == ScopeSystem {
		collect(s.system)
	} else {
		collect(s.users[username])
	}
	sort.Strings(keys)
	return keys
}

// Snapshot returns the effective data and the explicitly stored keys of one
// scope in a single locked read, so the two can never describe different
// SetMany generations. A torn read here would confuse the client's
// stored-vs-default distinction: e.g. the theme migration could mistake a
// default for an explicit choice, or the other way around.
func (s *Store) Snapshot(scope Scope, username string) (map[string]any, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.effectiveAll(scope, username), s.storedKeysAll(scope, username)
}

// StoredKeys returns the keys explicitly saved for a scope (and username),
// sorted. Unlike Effective it does not include defaults: the client uses it
// to tell "the user chose this value" apart from "the server filled in a
// default" — e.g. to decide whether a browser-local theme should be migrated
// up on first login. Keys no longer in the registry are skipped.
func (s *Store) StoredKeys(scope Scope, username string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storedKeysAll(scope, username)
}

// SetOnChange registers a callback fired after every successful system-scope
// write, outside the store lock. The panel security layer uses it to reconcile
// the standard-port listeners (:80/:443) with the new domain/SSL state.
func (s *Store) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// SetOnPanelDomainChange registers a callback fired after a committed
// system-scope write changes security.panel_domain (bind, change or unbind),
// outside the store lock, with the previous and next values. It exists so
// the certificate hub can react to the binding the same instant it commits
// (the renewal loop's reconciliation scan is the slow backstop); settings
// itself stays decoupled from the cert package.
func (s *Store) SetOnPanelDomainChange(fn func(oldDomain, newDomain string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onPanelDomainChange = fn
}

// SetOnAgentGRPCHostChange registers a callback fired after a committed
// system-scope write touches agent.grpc_host, outside the store lock.
// It exists so the RPC registry can push the new dial address to all
// connected agents the same instant it commits; settings itself stays
// decoupled from the rpc package.
func (s *Store) SetOnAgentGRPCHostChange(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAgentGRPCHostChange = fn
}

// SetServingStateProvider registers the callback BaseURL uses to learn what
// the panel actually serves (its primary port). It is
// a callback, not a direct call, because settings cannot import the panel
// security layer that owns the listener (import cycle).
func (s *Store) SetServingStateProvider(fn func() ServingState) {
	s.mu.Lock()
	s.servingProvider = fn
	s.mu.Unlock()
}

// SetPanelCertResolver registers a lookup hook used when binding or changing
// security.panel_domain to automatically attach a usable covering certificate
// from the Certificate Center.
func (s *Store) SetPanelCertResolver(fn PanelCertResolver) {
	s.mu.Lock()
	s.panelCertResolver = fn
	s.mu.Unlock()
}

func (s *Store) getPanelCertResolver() PanelCertResolver {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panelCertResolver
}

// SetPanelCertVerifier registers the hook that validates an explicit
// security.panel_ssl_cert_id carried together with a panel domain change.
func (s *Store) SetPanelCertVerifier(fn PanelCertVerifier) {
	s.mu.Lock()
	s.panelCertVerifier = fn
	s.mu.Unlock()
}

func (s *Store) getPanelCertVerifier() PanelCertVerifier {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panelCertVerifier
}

func (s *Store) currentPanelDomain() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var d string
	if raw, ok := s.system["security.panel_domain"]; ok {
		_ = json.Unmarshal(raw, &d)
	}
	return strings.TrimSpace(d)
}

// verifyCustomPanelPEM checks that a custom PEM pair parses, the key matches
// the leaf, and the leaf covers domain.
func verifyCustomPanelPEM(certPEM, keyPEM, domain string) error {
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return fmt.Errorf("自定义证书或私钥无效: %v", err)
	}
	if len(pair.Certificate) == 0 {
		return fmt.Errorf("自定义证书为空")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("自定义证书解析失败: %v", err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		return fmt.Errorf("自定义证书尚未生效（生效时间 %s）", leaf.NotBefore.Format(time.RFC3339))
	}
	if !now.Before(leaf.NotAfter) {
		return fmt.Errorf("自定义证书已过期（过期时间 %s）", leaf.NotAfter.Format(time.RFC3339))
	}
	if err := leaf.VerifyHostname(domain); err != nil {
		return fmt.Errorf("自定义证书不覆盖域名 %s", domain)
	}
	return nil
}

// verifyExplicitPanelCert validates the explicit certificate carried by a
// domain-changing write. Called outside s.mu.
func (s *Store) verifyExplicitPanelCert(items map[string]json.RawMessage, domain string) error {
	mode := explicitPanelSSLMode(items)
	switch mode {
	case "custom":
		certPEM := decodeNonEmptyJSONString(items["security.panel_ssl_cert_pem"])
		keyPEM := decodeNonEmptyJSONString(items["security.panel_ssl_key_pem"])
		if certPEM == "" || keyPEM == "" {
			return fmt.Errorf("证书来源为自定义时需同时提供证书与私钥")
		}
		return verifyCustomPanelPEM(certPEM, keyPEM, domain)
	case "cert_center":
		id := decodeNonEmptyJSONString(items["security.panel_ssl_cert_id"])
		if id == "" {
			return fmt.Errorf("证书来源为证书中心时需提供证书 ID")
		}
		if v := s.getPanelCertVerifier(); v != nil {
			return v(id, domain)
		}
		return nil
	default:
		return fmt.Errorf("未知的证书来源: %s", mode)
	}
}

func (s *Store) servingStateProvider() func() ServingState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.servingProvider
}

// SetMany validates every item first and then applies them atomically: if any
// key is unknown or any value is invalid, nothing is written. The update is
// also atomic against the in-memory state: candidate maps are built as copies
// and persisted first, and only swapped into the live state after the write
// succeeds, so a disk failure leaves the previous in-memory document — and
// therefore every subsequent read — untouched.
func (s *Store) SetMany(scope Scope, username string, items map[string]json.RawMessage) error {
	// Resolve any matching Certificate Center record BEFORE acquiring s.mu so
	// Store.mu is never held while calling into cert.Hub.
	//
	// The explicit-certificate check below runs on the same side of the lock
	// for the same reason. TOCTOU consequence: the certificate is validated
	// against the store/hub state at check time; if it is deleted or the
	// domain is changed concurrently between this check and the locked
	// commit, the write may still land with SSL enabled on a certificate
	// that no longer serves the domain. That window is bounded and
	// self-reporting (HasActiveCert re-verifies coverage and keeps strict
	// domain mode, so the panel stays reachable via loopback / the
	// -reset-panel-domain rescue path) and is preferable to holding s.mu
	// across a call into cert.Hub.
	var autoCertID string
	if scope == ScopeSystem {
		if rawDom, hasDom := items["security.panel_domain"]; hasDom && itemsHaveExplicitCert(items) {
			var candDomain string
			if json.Unmarshal(rawDom, &candDomain) == nil {
				candDomain = strings.TrimSpace(candDomain)
				if candDomain != "" && !strings.EqualFold(candDomain, s.currentPanelDomain()) {
					if err := s.verifyExplicitPanelCert(items, candDomain); err != nil {
						return err
					}
				}
			}
		}
		if rawDom, hasDom := items["security.panel_domain"]; hasDom && !itemsHaveExplicitCert(items) {
			var candDomain string
			if json.Unmarshal(rawDom, &candDomain) == nil {
				candDomain = strings.TrimSpace(candDomain)
				if candDomain != "" {
					if resolver := s.getPanelCertResolver(); resolver != nil {
						autoCertID = strings.TrimSpace(resolver(candDomain))
					}
				}
			}
		}
	}

	s.mu.Lock()
	hook, err := s.setManyLocked(scope, username, items, autoCertID)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if hook != nil && scope == ScopeSystem {
		hook()
	}
	return nil
}

func (s *Store) setManyLocked(scope Scope, username string, items map[string]json.RawMessage, autoCertID string) (func(), error) {
	normed := make(map[string]json.RawMessage, len(items))
	for key, raw := range items {
		def, ok := defByKey[key]
		if !ok {
			return nil, fmt.Errorf("未知的配置项: %s", key)
		}
		if def.Scope != scope {
			return nil, fmt.Errorf("配置项 %s 不属于 %s 作用域", key, scope)
		}
		n, err := def.normalize(raw)
		if err != nil {
			return nil, err
		}
		normed[key] = n
	}
	if scope == ScopeSystem {
		if err := s.reconcileExtraDomains(normed); err != nil {
			return nil, err
		}
	}
	// Changing the panel domain invalidates any certificate bound to the old
	// domain: serving it on the new hostname breaks TLS, and force-HTTPS then
	// locks the admin out of the panel. Clear the binding and HTTPS in the same
	// atomic write as the domain itself, so a stale certificate can never
	// outlive the domain it was issued for.
	domainChanged := false
	var prevDomain, nextDomain string
	if scope == ScopeSystem {
		if changed, oldDomain, newDomain := s.resetPanelCertOnDomainChange(normed, autoCertID); changed {
			domainChanged = true
			prevDomain, nextDomain = oldDomain, newDomain
			s.log.Info("panel domain changed; panel certificate state reconciled",
				"domain", string(normed["security.panel_domain"]),
				"auto_cert_id", autoCertID)
		}
	}
	// A panel port change must be proven bindable before it is persisted:
	// bind the new socket here (the write is still uncommitted), swap it in
	// only after the write succeeds, and release it when the write fails. A
	// bind error aborts the whole write, so a dead port is never stored.
	var portCommit, portAbort func()
	if scope == ScopeSystem {
		if raw, ok := normed["security.panel_http_port"]; ok {
			var port int
			_ = json.Unmarshal(raw, &port)
			// 0 means "follow the -http flag": only the listener owner knows that
			// port, so always hand it to the hook, which no-ops when the target
			// already is the live port.
			if (port == panelPortKeyFollowFlag || port != s.effectivePanelPortLocked()) && s.onPanelPortChange != nil {
				commit, abort, err := s.onPanelPortChange(port)
				if err != nil {
					return nil, err
				}
				portCommit, portAbort = commit, abort
			}
		}
	}
	// Build the candidate document as copies: the live maps must not be
	// mutated until the write has succeeded.
	newSystem := make(map[string]json.RawMessage, len(s.system)+len(normed))
	for k, v := range s.system {
		newSystem[k] = v
	}
	newUsers := make(map[string]map[string]json.RawMessage, len(s.users)+1)
	for u, kv := range s.users {
		newUsers[u] = kv
	}
	switch scope {
	case ScopeSystem:
		for k, v := range normed {
			newSystem[k] = v
		}
	case ScopeUser:
		kv := make(map[string]json.RawMessage, len(s.users[username])+len(normed))
		for k, v := range s.users[username] {
			kv[k] = v
		}
		for k, v := range normed {
			kv[k] = v
		}
		newUsers[username] = kv
	default:
		return nil, fmt.Errorf("未知的作用域: %s", scope)
	}
	if err := writeDocument(s.dataDir, document{System: newSystem, Users: newUsers}); err != nil {
		if portAbort != nil {
			portAbort()
		}
		return nil, err
	}
	s.system = newSystem
	s.users = newUsers
	// A write that touches agent.grpc_host (set, change or clear)
	// must push the new dial address to connected agents right away —
	// even a re-save of the same value is a deliberate "push again".
	grpcHostTouched := false
	if scope == ScopeSystem {
		if _, ok := normed["agent.grpc_host"]; ok {
			grpcHostTouched = true
		}
	}
	if !domainChanged && !grpcHostTouched && portCommit == nil {
		return s.onChange, nil
	}
	// Compose the post-commit callback: the standard-port reconciliation
	// keeps its head start, then the domain-change, dial-address and panel
	// port hooks observe the already committed state (all run outside the
	// store lock via SetMany). The port swap runs last: the settings write
	// has already landed, so moving the listener can no longer be undone.
	onChange := s.onChange
	onDomainChange := s.onPanelDomainChange
	onGRPCHostChange := s.onAgentGRPCHostChange
	return func() {
		if onChange != nil {
			onChange()
		}
		if domainChanged && onDomainChange != nil {
			onDomainChange(prevDomain, nextDomain)
		}
		if grpcHostTouched && onGRPCHostChange != nil {
			onGRPCHostChange()
		}
		if portCommit != nil {
			portCommit()
		}
	}, nil
}

// reconcileExtraDomains keeps security.panel_extra_domains consistent with the
// primary domain of the same write (or the stored one): extras require a bound
// primary domain, never repeat it, and are cleared when it is unbound. It only
// touches the extra-domain key, never the SSL binding. Caller holds s.mu.
func (s *Store) reconcileExtraDomains(normed map[string]json.RawMessage) error {
	const keyDomain, keyExtra = "security.panel_domain", "security.panel_extra_domains"
	rawExtraNew, hasExtra := normed[keyExtra]
	rawDomNew, hasDomain := normed[keyDomain]
	if !hasExtra && !hasDomain {
		return nil
	}
	var domain string
	if hasDomain {
		_ = json.Unmarshal(rawDomNew, &domain)
	} else if raw, ok := s.system[keyDomain]; ok {
		_ = json.Unmarshal(raw, &domain)
	}
	domain = strings.ToLower(strings.TrimSpace(domain))

	var src string
	if hasExtra {
		_ = json.Unmarshal(rawExtraNew, &src)
	} else if raw, ok := s.system[keyExtra]; ok {
		_ = json.Unmarshal(raw, &src)
	}
	list := ParseDomainList(src)

	if domain == "" {
		if hasExtra && len(list) > 0 {
			return errors.New("请先绑定主面板域名，再添加附加域名")
		}
		if hasExtra || len(list) > 0 {
			normed[keyExtra] = json.RawMessage(`""`)
		}
		return nil
	}
	out := make([]string, 0, len(list))
	for _, d := range list {
		if d != domain {
			out = append(out, d)
		}
	}
	if hasExtra || len(out) != len(list) {
		encoded, _ := json.Marshal(strings.Join(out, ","))
		normed[keyExtra] = encoded
	}
	return nil
}

func decodeNonEmptyJSONString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

func itemsHaveExplicitCert(items map[string]json.RawMessage) bool {
	if decodeNonEmptyJSONString(items["security.panel_ssl_cert_id"]) != "" {
		return true
	}
	return decodeNonEmptyJSONString(items["security.panel_ssl_cert_pem"]) != "" &&
		decodeNonEmptyJSONString(items["security.panel_ssl_key_pem"]) != ""
}

// explicitPanelSSLMode resolves the certificate source a domain-changing write
// intends to use. An explicit "custom" / "cert_center" value wins; otherwise
// it is inferred from the certificate material actually present, so the stored
// mode can never disagree with the stored cert_id / PEMs.
func explicitPanelSSLMode(items map[string]json.RawMessage) string {
	mode := ""
	if raw, ok := items["security.panel_ssl_mode"]; ok {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			mode = strings.TrimSpace(v)
		}
	}
	if mode == "custom" || mode == "cert_center" {
		return mode
	}
	if decodeNonEmptyJSONString(items["security.panel_ssl_cert_id"]) != "" {
		return "cert_center"
	}
	if decodeNonEmptyJSONString(items["security.panel_ssl_cert_pem"]) != "" ||
		decodeNonEmptyJSONString(items["security.panel_ssl_key_pem"]) != "" {
		return "custom"
	}
	return "cert_center"
}

// resetPanelCertOnDomainChange inspects a system-scope write: if it changes
// security.panel_domain (including unbinding), it reconciles SSL keys in place:
//   - If the same write supplies an explicit certificate (cert_id or custom PEM),
//     preserve it and only normalize unused mode fields.
//   - Else if autoCertID is non-empty for the new domain, bind it and enable SSL.
//   - Otherwise (unbinding or no cert available), clear the certificate binding,
//     disable panel SSL and force-HTTPS, and drop custom PEMs.
func (s *Store) resetPanelCertOnDomainChange(normed map[string]json.RawMessage, autoCertID string) (bool, string, string) {
	rawNew, ok := normed["security.panel_domain"]
	if !ok {
		return false, "", ""
	}
	var next string
	if json.Unmarshal(rawNew, &next) != nil {
		return false, "", ""
	}
	next = strings.TrimSpace(next)
	var prev string
	if oldRaw, ok := s.system["security.panel_domain"]; ok {
		_ = json.Unmarshal(oldRaw, &prev)
	}
	if strings.EqualFold(next, strings.TrimSpace(prev)) {
		return false, "", ""
	}

	if next != "" && itemsHaveExplicitCert(normed) {
		// Honor the explicit mode when supplied; otherwise infer it from the
		// provided material. The verified mode is written unconditionally so
		// the stored mode and the stored cert material can never contradict.
		if explicitPanelSSLMode(normed) == "custom" {
			normed["security.panel_ssl_mode"] = json.RawMessage(`"custom"`)
			normed["security.panel_ssl_cert_id"] = json.RawMessage(`""`)
		} else {
			normed["security.panel_ssl_mode"] = json.RawMessage(`"cert_center"`)
			normed["security.panel_ssl_cert_pem"] = json.RawMessage(`""`)
			normed["security.panel_ssl_key_pem"] = json.RawMessage(`""`)
		}
		if _, hasForce := normed["security.panel_force_https"]; !hasForce {
			normed["security.panel_force_https"] = json.RawMessage("false")
		}
		// The explicit certificate was verified (outside the lock, in SetMany)
		// to cover the new domain: enable HTTPS in the same atomic write so the
		// binding never lands in the grace state with a valid cert attached.
		normed["security.panel_ssl_enabled"] = json.RawMessage("true")
		return true, prev, next
	}

	if next != "" && autoCertID != "" {
		encodedID, _ := json.Marshal(autoCertID)
		normed["security.panel_ssl_enabled"] = json.RawMessage("true")
		normed["security.panel_force_https"] = json.RawMessage("false")
		normed["security.panel_ssl_mode"] = json.RawMessage(`"cert_center"`)
		normed["security.panel_ssl_cert_id"] = encodedID
		normed["security.panel_ssl_cert_pem"] = json.RawMessage(`""`)
		normed["security.panel_ssl_key_pem"] = json.RawMessage(`""`)
		return true, prev, next
	}

	normed["security.panel_ssl_enabled"] = json.RawMessage("false")
	normed["security.panel_force_https"] = json.RawMessage("false")
	normed["security.panel_ssl_mode"] = json.RawMessage(`"cert_center"`)
	normed["security.panel_ssl_cert_id"] = json.RawMessage(`""`)
	normed["security.panel_ssl_cert_pem"] = json.RawMessage(`""`)
	normed["security.panel_ssl_key_pem"] = json.RawMessage(`""`)
	return true, prev, next
}

// DeleteUser drops every user-scope setting of a username, so a recreated
// account starts fresh.
func (s *Store) DeleteUser(username string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.users, username)
	_ = s.save()
}

// decode fetches one effective key into v; used by the typed accessors.
func (s *Store) decode(scope Scope, username, key string, v any) {
	raw := s.Get(scope, username, key)
	_ = json.Unmarshal(raw, v)
}

// Terminal returns the user's typed terminal preferences.
func (s *Store) Terminal(username string) TerminalPrefs {
	var p TerminalPrefs
	s.decode(ScopeUser, username, "terminal.theme", &p.Theme)
	s.decode(ScopeUser, username, "terminal.default_shell", &p.DefaultShell)
	s.decode(ScopeUser, username, "terminal.font_family", &p.FontFamily)
	s.decode(ScopeUser, username, "terminal.font_size", &p.FontSize)
	s.decode(ScopeUser, username, "terminal.cursor_blink", &p.CursorBlink)
	s.decode(ScopeUser, username, "terminal.scrollback", &p.Scrollback)
	return p
}

// Appearance returns the user's typed appearance preferences.
func (s *Store) Appearance(username string) AppearancePrefs {
	var p AppearancePrefs
	s.decode(ScopeUser, username, "appearance.theme_mode", &p.ThemeMode)
	return p
}

// PanelSecurity returns the typed panel domain and SSL security settings.
func (s *Store) PanelSecurity() PanelSecurityConfig {
	var p PanelSecurityConfig
	s.decode(ScopeSystem, "", "security.panel_domain", &p.PanelDomain)
	var extra string
	s.decode(ScopeSystem, "", "security.panel_extra_domains", &extra)
	primary := strings.ToLower(strings.TrimSpace(p.PanelDomain))
	p.ExtraDomains = []string{}
	if primary != "" {
		for _, d := range ParseDomainList(extra) {
			if d != primary {
				p.ExtraDomains = append(p.ExtraDomains, d)
			}
		}
	}
	s.decode(ScopeSystem, "", "security.panel_ssl_enabled", &p.SSLEnabled)
	s.decode(ScopeSystem, "", "security.panel_ssl_mode", &p.SSLMode)
	s.decode(ScopeSystem, "", "security.panel_ssl_cert_id", &p.SSLCertID)
	s.decode(ScopeSystem, "", "security.panel_ssl_cert_pem", &p.SSLCertPEM)
	s.decode(ScopeSystem, "", "security.panel_ssl_key_pem", &p.SSLKeyPEM)
	s.decode(ScopeSystem, "", "security.panel_force_https", &p.ForceHTTPS)
	return p
}

// AgentGRPCHost returns the admin-configured direct address agents dial
// ("" = follow the panel address, see agent.grpc_host). Saving it pushes
// the new address to every connected agent at once (see
// SetOnAgentGRPCHostChange); offline agents get it from RegisterResponse
// on their next reconnect.
func (s *Store) AgentGRPCHost() string {
	var v string
	s.decode(ScopeSystem, "", "agent.grpc_host", &v)
	return strings.TrimSpace(v)
}

// JoinBetaProgram returns whether the user has opted into the pre-release beta program.
func (s *Store) JoinBetaProgram() bool {
	var v bool
	s.decode(ScopeSystem, "", "system.join_beta_program", &v)
	return v
}

// osLocal is the process-local timezone captured at package init, before any
// panel timezone override is applied. Clearing the setting restores it.
var osLocal = time.Local

// Timezone returns the configured panel timezone (IANA name); "" means the
// panel follows the server OS timezone.
func (s *Store) Timezone() string {
	var v string
	s.decode(ScopeSystem, "", "server.timezone", &v)
	return strings.TrimSpace(v)
}

// ApplyTimezone points the process-wide local time (time.Local) at the
// configured panel timezone, or back to the OS zone when unset, so
// server-side wall-clock rendering (log lines, API timestamps, day-boundary
// math) matches the panel setting. Called once at startup and after every
// system-settings update; the assignment is a plain global write — safe here
// because changes are rare, admin-initiated events.
func (s *Store) ApplyTimezone() {
	name := s.Timezone()
	if name == "" {
		time.Local = osLocal
		return
	}
	// Validation ran on write; a hand-edited settings.json could still hold
	// an unusable name — keep the current zone instead of crashing.
	if loc, err := time.LoadLocation(name); err == nil {
		time.Local = loc
	}
}

// CertAutoRenewDays returns how many days before expiry automatic renewal
// triggers. Callers scale it down to 1/3 of validity for short-lived
// certificates. Falls back to the registry default when the stored value is
// out of range (e.g. hand-edited settings.json bypassing validation).
func (s *Store) CertAutoRenewDays() int {
	var v int
	s.decode(ScopeSystem, "", "certs.auto_renew_days", &v)
	if v < MinCertDays || v > MaxCertDays {
		return DefaultCertRenewDays
	}
	return v
}

// CertExpiryReminderDays returns how many days before expiry the one-shot
// reminder fires for certificates that never auto-renew (manual DNS-01
// issuance, manual upload). Callers scale it down to 1/3 of validity for
// short-lived certificates. Falls back to the registry default when the
// stored value is out of range.
func (s *Store) CertExpiryReminderDays() int {
	var v int
	s.decode(ScopeSystem, "", "certs.expiry_reminder_days", &v)
	if v < MinCertDays || v > MaxCertDays {
		return DefaultCertRenewDays
	}
	return v
}
