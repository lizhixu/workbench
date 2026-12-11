package api

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"watchman/internal/version"
	"watchman/server/internal/panelsec"

	"github.com/gin-gonic/gin"
)

// RuntimeInfo is the control-plane runtime metadata exposed by the health
// endpoint. It is populated by the server entrypoint once listeners are bound.
type RuntimeInfo struct {
	HTTPAddr  string
	GRPCAddr  string
	GRPCTLS   bool
	StartedAt time.Time
}

var (
	runtimeInfoMu sync.RWMutex
	runtimeInfo   RuntimeInfo
	// runtimeInitAt is the package init time, used as the started_at fallback
	// before the entrypoint calls SetRuntimeInfo.
	runtimeInitAt = time.Now()
)

// SetRuntimeInfo records the control-plane runtime metadata. Safe for
// concurrent readers.
func SetRuntimeInfo(info RuntimeInfo) {
	runtimeInfoMu.Lock()
	runtimeInfo = info
	runtimeInfoMu.Unlock()
}

func getRuntimeInfo() RuntimeInfo {
	runtimeInfoMu.RLock()
	info := runtimeInfo
	runtimeInfoMu.RUnlock()
	if info.StartedAt.IsZero() {
		info.StartedAt = runtimeInitAt
	}
	return info
}

// SystemServiceStatus is one control-plane service row rendered by the health
// page. Only in-memory state is reported here; no probes or network I/O.
type SystemServiceStatus struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	Category string `json:"category"` // "core" | "background" | "integration"
	Status   string `json:"status"`   // "running" | "disabled" | "degraded"
	Endpoint string `json:"endpoint,omitempty"`
	Detail   string `json:"detail"`
}

// buildSystemServices snapshots the control plane's service wiring. Every
// field is read from in-memory stores; this method must never perform network
// I/O and must never expose AI API keys, custom headers, network auth keys or
// secret-entry paths.
func (h *handlers) buildSystemServices() []SystemServiceStatus {
	rt := getRuntimeInfo()
	services := make([]SystemServiceStatus, 0, 10)

	httpEndpoint := rt.HTTPAddr
	httpStatus := "running"
	httpDetail := "HTTP"
	if h != nil && h.settings != nil {
		if port := strings.TrimSpace(h.settings.PrimaryPort()); port != "" {
			httpEndpoint = ":" + port
		}
		sec := h.settings.PanelSecurity()
		if sec.SSLEnabled {
			httpDetail = "HTTPS"
		}
		if domain := strings.TrimSpace(sec.PanelDomain); domain != "" {
			httpDetail += " · 域名 " + domain
			if len(sec.ExtraDomains) > 0 {
				httpDetail += fmt.Sprintf(" (+%d 个附加域名)", len(sec.ExtraDomains))
			}
		}
		if sec.SSLEnabled && h.panelCertProvider != nil && h.panelCertProvider.CertState() == panelsec.CertStateInvalid {
			httpStatus = "degraded"
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "http", Name: "Web 控制台与 API", Category: "core",
		Status: httpStatus, Endpoint: httpEndpoint, Detail: httpDetail,
	})

	tlsDetail := "明文"
	if rt.GRPCTLS {
		tlsDetail = "TLS"
	}
	agentDetail := tlsDetail
	if h != nil && h.reg != nil {
		agentDetail += fmt.Sprintf(" · %d/%d 台主机在线", h.reg.CountOnline(), len(h.reg.ListAgents()))
	}
	if h != nil && h.settings != nil {
		if host := h.settings.AgentGRPCHost(); host != "" {
			agentDetail += " · 直连入口 " + host
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "agent_grpc", Name: "Agent 接入服务", Category: "core",
		Status: "running", Endpoint: rt.GRPCAddr, Detail: agentDetail,
	})

	opStatus := "disabled"
	opDetail := "未启用（启动参数 -opgrpc 未配置或缺少 TLS 证书）"
	if h != nil && h.opGRPCAddr != "" {
		opStatus = "running"
		opDetail = "TLS 已启用（watchmanctl 数据面）"
	}
	opEndpoint := ""
	if h != nil {
		opEndpoint = h.opGRPCAddr
	}
	services = append(services, SystemServiceStatus{
		Key: "operator_grpc", Name: "运维隧道服务", Category: "core",
		Status: opStatus, Endpoint: opEndpoint, Detail: opDetail,
	})

	metricsStatus := "disabled"
	metricsDetail := "未初始化"
	if h != nil && h.metrics != nil {
		metricsStatus = "running"
		metricsDetail = "15s 自动采集 · 历史数据保留 7 天"
	}
	services = append(services, SystemServiceStatus{
		Key: "metrics", Name: "资源监控采集", Category: "background",
		Status: metricsStatus, Detail: metricsDetail,
	})

	alertStatus := "disabled"
	alertDetail := "未初始化"
	if h != nil && h.alertMon != nil {
		alertStatus = "running"
		enabled, total := 0, 0
		if h.alertStore != nil {
			for _, rule := range h.alertStore.ListRules() {
				if rule == nil {
					continue
				}
				total++
				if rule.Enabled {
					enabled++
				}
			}
		}
		alertDetail = fmt.Sprintf("30s 周期巡检 · %d/%d 条规则启用", enabled, total)
	}
	services = append(services, SystemServiceStatus{
		Key: "alert", Name: "告警监控引擎", Category: "background",
		Status: alertStatus, Detail: alertDetail,
	})

	healerStatus := "disabled"
	healerDetail := "未初始化"
	if h != nil && h.appStore != nil {
		healerStatus = "running"
		apps := h.appStore.ListApps()
		withHealthcheck := 0
		for _, app := range apps {
			if app != nil && strings.TrimSpace(app.HealthcheckURL) != "" {
				withHealthcheck++
			}
		}
		if withHealthcheck == 0 {
			healerDetail = fmt.Sprintf("共 %d 个应用（暂未配置健康检查）", len(apps))
		} else {
			healerDetail = fmt.Sprintf("30s 探测 · %d/%d 个应用已配置健康检查", withHealthcheck, len(apps))
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "auto_healer", Name: "应用健康检查与自愈", Category: "background",
		Status: healerStatus, Detail: healerDetail,
	})

	certStatus := "disabled"
	certDetail := "未初始化"
	if h != nil && h.certHub != nil {
		certs := h.certHub.List()
		autoRenew, failed := 0, 0
		for _, crt := range certs {
			if crt == nil {
				continue
			}
			if crt.AutoRenew {
				autoRenew++
			}
			if crt.Status == "failed" {
				failed++
			}
		}
		certStatus = "running"
		certDetail = fmt.Sprintf("共 %d 张证书（%d 张自动续期）", len(certs), autoRenew)
		if failed > 0 {
			certStatus = "degraded"
			certDetail += fmt.Sprintf(" · %d 张签发/续期失败", failed)
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "cert_hub", Name: "SSL 证书中心", Category: "background",
		Status: certStatus, Detail: certDetail,
	})

	schedulerStatus := "disabled"
	schedulerDetail := "未初始化"
	if h != nil && (h.backupStore != nil || h.snapshotStore != nil) {
		schedulerStatus = "running"
		parts := make([]string, 0, 2)
		if h.backupStore != nil {
			policy := h.backupStore.Policy()
			if policy.Enabled {
				if policy.Time != "" {
					parts = append(parts, "每日备份 "+policy.Time+" 已启用")
				} else {
					parts = append(parts, "每日备份已启用")
				}
				if policy.LastError != "" {
					schedulerStatus = "degraded"
					parts = append(parts, "上次调度失败")
				}
			} else {
				parts = append(parts, "每日备份未启用")
			}
		}
		if h.snapshotStore != nil {
			jobs := h.snapshotStore.ListJobs()
			enabled := 0
			for _, job := range jobs {
				if job != nil && job.Enabled {
					enabled++
				}
			}
			parts = append(parts, fmt.Sprintf("快照任务 %d/%d 已启用", enabled, len(jobs)))
		}
		schedulerDetail = strings.Join(parts, " · ")
	}
	services = append(services, SystemServiceStatus{
		Key: "scheduler", Name: "定时备份与快照调度", Category: "background",
		Status: schedulerStatus, Detail: schedulerDetail,
	})

	aiStatus := "disabled"
	aiDetail := "未启用（可在「AI 大模型」中配置）"
	if h != nil && h.ai != nil {
		cfg := h.ai.Config()
		if cfg.Enabled && strings.TrimSpace(cfg.BaseURL) != "" {
			aiStatus = "running"
			model := cfg.Model
			if provider := strings.TrimSpace(cfg.Provider); provider != "" {
				model = provider + "/" + cfg.Model
			}
			aiDetail = "已启用 · 模型 " + model
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "ai", Name: "AI 诊断引擎", Category: "integration",
		Status: aiStatus, Detail: aiDetail,
	})

	networkStatus := "disabled"
	networkDetail := "未配置控制面地址"
	if h != nil && h.networkStore != nil {
		cfg := h.networkStore.GetConfig()
		configured := cfg.ControlPlane == "tailscale" ||
			(cfg.ControlPlane == "headscale" && strings.TrimSpace(cfg.ServerURL) != "")
		if configured {
			networkStatus = "running"
			label := "Headscale"
			if cfg.ControlPlane == "tailscale" {
				label = "Tailscale"
			}
			nodes := h.networkStore.GetAllNodes()
			online := 0
			for _, node := range nodes {
				if node.Online {
					online++
				}
			}
			networkDetail = fmt.Sprintf("%s · %d/%d 个节点在线", label, online, len(nodes))
		}
	}
	services = append(services, SystemServiceStatus{
		Key: "network", Name: "异地组网控制面", Category: "integration",
		Status: networkStatus, Detail: networkDetail,
	})

	return services
}

// ---- Health ----------------------------------------------------------

func (h *handlers) health(c *gin.Context) {
	rt := getRuntimeInfo()
	startedAt := rt.StartedAt
	uptime := int64(time.Since(startedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	agents, online := 0, 0
	if h != nil && h.reg != nil {
		agents = len(h.reg.ListAgents())
		online = h.reg.CountOnline()
	}
	services := make([]SystemServiceStatus, 0, 10)
	if h != nil {
		services = h.buildSystemServices()
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":                   true,
		"agents":               agents,
		"version":              version.Get(),
		"agent_latest_version": agentTargetVersion(),
		"os":                   runtime.GOOS,
		"arch":                 runtime.GOARCH,
		"online_agents":        online,
		"started_at":           startedAt.UTC().Format(time.RFC3339),
		"uptime_seconds":       uptime,
		"services":             services,
	})
}
