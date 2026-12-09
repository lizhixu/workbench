package alert

import "strings"

// EventCategory groups message-center events by business domain.
type EventCategory string

const (
	CategoryHost     EventCategory = "host"
	CategoryApp      EventCategory = "app"
	CategoryCert     EventCategory = "cert"
	CategorySecurity EventCategory = "security"
	CategoryNetwork  EventCategory = "network"
	CategoryBackup   EventCategory = "backup"
	CategorySystem   EventCategory = "system"
)

// ScenarioDef describes a built-in message-center notification scenario.
type ScenarioDef struct {
	Key             string        `json:"key"`
	Category        EventCategory `json:"category"`
	Name            string        `json:"name"`
	Description     string        `json:"description"`
	DefaultSeverity Severity      `json:"default_severity"`
	DefaultInApp    bool          `json:"default_in_app"`
	DefaultWebhook  bool          `json:"default_webhook"`
}

// ScenarioPref stores per-scenario user overrides for in-app and webhook delivery.
type ScenarioPref struct {
	InApp   bool `json:"in_app"`
	Webhook bool `json:"webhook"`
}

// ScenarioItem is the merged view returned by GET /alerts/scenarios.
type ScenarioItem struct {
	ScenarioDef
	InApp   bool `json:"in_app"`
	Webhook bool `json:"webhook"`
}

// BuiltinScenarios lists all built-in notification scenarios and their low-noise defaults.
var BuiltinScenarios = []ScenarioDef{
	// 主机
	{Key: "host.offline", Category: CategoryHost, Name: "主机离线告警", Description: "Agent 心跳超时或主动断开连接", DefaultSeverity: SeverityCritical, DefaultInApp: true, DefaultWebhook: true},
	{Key: "host.online", Category: CategoryHost, Name: "主机上线通知", Description: "主机首次注册或从离线恢复在线", DefaultSeverity: SeverityInfo, DefaultInApp: true, DefaultWebhook: false},
	{Key: "host.resource_alert", Category: CategoryHost, Name: "资源与异常告警", Description: "CPU、内存、磁盘超阈值及 AI 统计异常", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "host.traffic_quota", Category: CategoryHost, Name: "月流量超额预警", Description: "主机月流量达到配额 80% / 100%", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "host.expiry_remind", Category: CategoryHost, Name: "服务器续费阶梯提醒", Description: "到期前 30 天、7 天、1 天及逾期提醒（自动续费跳过常规提醒仅 1 天兜底）", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "host.redirect_failed", Category: CategoryHost, Name: "Agent 重定向失败", Description: "主控地址迁移后 Agent 无法连通新地址并回退", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	// 网络
	{Key: "network.probe_alert", Category: CategoryNetwork, Name: "三网质量告警", Description: "电信 / 联通 / 移动 TCP 延迟或丢包率超阈值", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	// 应用
	{Key: "app.deploy_failed", Category: CategoryApp, Name: "应用部署失败 / 回滚", Description: "应用部署失败、自动回滚或回滚未完整", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "app.auto_deploy_ok", Category: CategoryApp, Name: "自动部署成功", Description: "Webhook / GitHub App / CI 触发的自动部署成功", DefaultSeverity: SeverityInfo, DefaultInApp: false, DefaultWebhook: false},
	{Key: "app.auto_heal", Category: CategoryApp, Name: "容器自愈重启", Description: "应用连续 3 次健康探测失败触发自动重启或重启失败", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	// 证书
	{Key: "cert.expiry_remind", Category: CategoryCert, Name: "手动证书到期提醒", Description: "非自动续期证书临近到期提醒", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "cert.renew_failed", Category: CategoryCert, Name: "ACME 自动续期失败", Description: "证书自动续期任务执行失败", DefaultSeverity: SeverityCritical, DefaultInApp: true, DefaultWebhook: true},
	{Key: "cert.renew_ok", Category: CategoryCert, Name: "ACME 自动续期成功", Description: "证书自动续期完成并更新", DefaultSeverity: SeverityInfo, DefaultInApp: false, DefaultWebhook: false},
	{Key: "cert.issue_failed", Category: CategoryCert, Name: "证书后台签发失败", Description: "异步证书签发或重签任务失败", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "cert.issue_ok", Category: CategoryCert, Name: "证书后台签发成功", Description: "异步证书签发或重签任务成功", DefaultSeverity: SeverityInfo, DefaultInApp: false, DefaultWebhook: false},
	// 安全
	{Key: "security.login_failed", Category: CategorySecurity, Name: "多次登录失败告警", Description: "同一账号与来源 IP 10 分钟内连续登录失败 ≥5 次", DefaultSeverity: SeverityCritical, DefaultInApp: true, DefaultWebhook: true},
	{Key: "security.command_blocked", Category: CategorySecurity, Name: "高危命令拦截", Description: "单机或批量命令执行命中高危黑名单被拒绝", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	{Key: "security.scan_high_risk", Category: CategorySecurity, Name: "安全扫描高危发现", Description: "基线或漏洞扫描检出高危 / 严重风险项", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
	// 备份
	{Key: "backup.scheduled_failed", Category: CategoryBackup, Name: "定时控制端备份失败", Description: "控制端每日定时备份任务执行失败", DefaultSeverity: SeverityCritical, DefaultInApp: true, DefaultWebhook: true},
	{Key: "backup.scheduled_ok", Category: CategoryBackup, Name: "定时控制端备份成功", Description: "控制端每日定时备份任务完成", DefaultSeverity: SeverityInfo, DefaultInApp: false, DefaultWebhook: false},
	{Key: "backup.restore_result", Category: CategoryBackup, Name: "控制端数据恢复结果", Description: "控制端数据恢复完成或失败回滚", DefaultSeverity: SeverityInfo, DefaultInApp: true, DefaultWebhook: false},
	{Key: "backup.snapshot_failed", Category: CategoryBackup, Name: "定时快照任务失败", Description: "主机或应用定时快照执行失败", DefaultSeverity: SeverityCritical, DefaultInApp: true, DefaultWebhook: true},
	{Key: "backup.snapshot_ok", Category: CategoryBackup, Name: "定时快照任务成功", Description: "主机或应用定时快照执行完成", DefaultSeverity: SeverityInfo, DefaultInApp: false, DefaultWebhook: false},
	// 系统
	{Key: "system.update_available", Category: CategorySystem, Name: "控制端新版本提醒", Description: "检测到控制端有新版本可升级（每版本仅提醒一次）", DefaultSeverity: SeverityInfo, DefaultInApp: true, DefaultWebhook: false},
	{Key: "system.agent_upgrade_failed", Category: CategorySystem, Name: "Agent 升级失败", Description: "单台或批量远程升级 Agent 失败", DefaultSeverity: SeverityWarning, DefaultInApp: true, DefaultWebhook: true},
}

var scenarioCatalog = func() map[string]ScenarioDef {
	m := make(map[string]ScenarioDef, len(BuiltinScenarios))
	for _, s := range BuiltinScenarios {
		m[s.Key] = s
	}
	return m
}()

// IsKnownScenario reports whether key exists in BuiltinScenarios.
func IsKnownScenario(key string) bool {
	_, ok := scenarioCatalog[key]
	return ok
}

// InferCategory returns e.Category if already populated, otherwise infers the
// domain category from legacy event fields for backward compatibility.
func InferCategory(e *Event) EventCategory {
	if e == nil {
		return CategoryHost
	}
	if e.Category != "" {
		return e.Category
	}
	switch {
	case strings.HasPrefix(e.EventType, "network."):
		return CategoryNetwork
	case strings.HasPrefix(e.EventType, "app."):
		return CategoryApp
	case strings.HasPrefix(e.EventType, "cert."), e.CertID != "", strings.HasPrefix(e.RuleID, "builtin-cert"):
		return CategoryCert
	case strings.HasPrefix(e.EventType, "security."):
		return CategorySecurity
	case strings.HasPrefix(e.EventType, "backup."):
		return CategoryBackup
	case strings.HasPrefix(e.EventType, "system."):
		return CategorySystem
	default:
		return CategoryHost
	}
}

// InferTargetRoute returns e.TargetRoute if set (normalizing legacy /settings/*
// subpaths to /settings?s=*), or derives a fallback SPA route from legacy
// HostID/CertID fields.
func InferTargetRoute(e *Event) string {
	if e == nil {
		return ""
	}
	switch e.TargetRoute {
	case "/settings/backup":
		return "/settings?s=backup"
	case "/settings/upgrade":
		return "/settings?s=upgrade"
	}
	if e.TargetRoute != "" {
		return e.TargetRoute
	}
	if e.CertID != "" {
		return "/certs"
	}
	if e.HostID != "" && e.HostID != "control-server" {
		return "/hosts/" + e.HostID
	}
	return ""
}

// CategoryLabel returns the Chinese label for an EventCategory.
func CategoryLabel(c EventCategory) string {
	switch c {
	case CategoryHost:
		return "主机"
	case CategoryApp:
		return "应用"
	case CategoryCert:
		return "证书"
	case CategorySecurity:
		return "安全"
	case CategoryNetwork:
		return "网络"
	case CategoryBackup:
		return "备份"
	case CategorySystem:
		return "系统"
	default:
		return "主机"
	}
}

func severityRank(s Severity) int {
	switch s {
	case SeverityInfo:
		return 1
	case SeverityWarning:
		return 2
	case SeverityCritical:
		return 3
	default:
		return 0
	}
}

// SeverityAtLeast reports whether actual >= min (empty min matches everything).
func SeverityAtLeast(actual, min Severity) bool {
	if min == "" {
		return true
	}
	return severityRank(actual) >= severityRank(min)
}
