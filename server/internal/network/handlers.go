package network

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"watchman/proto/agentpb"
	"watchman/server/internal/audit"
	"watchman/server/internal/rpc"

	"github.com/gin-gonic/gin"
)

// Handlers implements REST endpoints for overlay networking (Tailscale/Headscale).
type Handlers struct {
	store *Store
	reg   *rpc.Registry
	audit *audit.Store
	tasks *TaskStore
}

// NewHandlers creates network Handlers.
func NewHandlers(store *Store, reg *rpc.Registry, auditStore *audit.Store) *Handlers {
	return &Handlers{
		store: store,
		reg:   reg,
		audit: auditStore,
		tasks: NewTaskStore(),
	}
}

// Register mounts routes under /network.
func (h *Handlers) Register(rg, writeRG *gin.RouterGroup) {
	rg.GET("/network/config", h.getConfig)
	rg.GET("/network/nodes", h.listNodes)
	rg.GET("/network/nodes/:id", h.getNode)
	// Task status for async install/join (read-only, no audit): the client
	// polls this after a 202; see tasks.go.
	rg.GET("/network/nodes/:id/tasks/:taskId", h.getTask)
	// Read-only live mesh-IP probe: audit-exempt on purpose (see meshIP).
	rg.GET("/network/nodes/:id/mesh-ip", h.meshIP)
	// Read-only control-plane probe: dials the configured login server
	// and reports whether it answers (and whether it is a Headscale).
	// Same exemption as meshIP: a health check is a diagnostic read.
	rg.GET("/network/control-plane/health", h.getControlPlaneHealth)

	writeRG.PUT("/network/config", h.updateConfig)
	writeRG.POST("/network/nodes/:id/check", h.checkNode)
	writeRG.POST("/network/nodes/:id/install", h.installNode)
	writeRG.POST("/network/nodes/:id/join", h.joinNode)
	writeRG.POST("/network/nodes/:id/leave", h.leaveNode)
	writeRG.POST("/network/nodes/:id/ping", h.pingNode)
}

// meshIP returns the host's current Tailscale IPv4, probing live first and
// falling back to the cached NodeStatus.IP (cf. §8.7 rule 6).
//
// It lives in the read group (every authenticated role, no audit): the
// create-app page calls it on every host selection, and a mutating probe
// like POST .../check would flood the operational audit trail. A live hit
// that differs from the cache is written back so the gateway proxy and the
// network list benefit without a manual check.
func (h *Handlers) meshIP(c *gin.Context) {
	hostID := c.Param("id")

	liveIP := ""
	if hub := h.reg.Hub(hostID); hub != nil {
		// `tailscale ip -4` takes no arguments and is shell-agnostic
		// (sh/bash/powershell/cmd), so no quoting concerns.
		if res, err := h.runExec(hub, hostID, "tailscale ip -4", 10); err == nil && res != nil && res.ExitCode == 0 {
			liveIP = parseIPv4(string(res.Stdout))
		}
	}

	cached, cacheOK := h.store.GetNodeStatus(hostID)
	ip, source := liveIP, "live"
	if ip == "" {
		ip, source = cached.IP, "cache"
	}
	if ip == "" {
		source = ""
	}
	if liveIP != "" && (!cacheOK || cached.IP != liveIP) {
		cached.HostID = hostID
		cached.IP = liveIP
		_ = h.store.SetNodeStatus(cached)
	}

	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"host_id": hostID,
		"ip":      ip,
		"source":  source, // live | cache | ""（未加入组网或探测失败）
	}})
}

// parseIPv4 extracts the first valid IPv4 address from command output.
func parseIPv4(out string) string {
	for _, f := range strings.Fields(out) {
		if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
			return f
		}
	}
	return ""
}

// networkConfigView is the API-facing shape of NetworkConfig.
//
// The auth key itself is NEVER sent to clients: this endpoint is reachable by
// any authenticated user (including read-only viewers), and the key is an
// enrollment credential — whoever holds it can join their own device to the
// tailnet and reach every mesh node. Callers only learn whether a key is
// configured.
type networkConfigView struct {
	ControlPlane      string    `json:"control_plane"`
	ServerURL         string    `json:"server_url"`
	AuthKey           string    `json:"auth_key"` // always "" — never exposed
	AuthKeySet        bool      `json:"auth_key_set"`
	AcceptRoutes      bool      `json:"accept_routes"`
	AdvertiseExitNode bool      `json:"advertise_exit_node"`
	NetfilterMode     string    `json:"netfilter_mode"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func toConfigView(cfg NetworkConfig) networkConfigView {
	nfMode, ok := normalizeNetfilterMode(cfg.NetfilterMode)
	if !ok {
		nfMode = NetfilterAuto
	}
	return networkConfigView{
		ControlPlane:      cfg.ControlPlane,
		ServerURL:         cfg.ServerURL,
		AuthKey:           "",
		AuthKeySet:        cfg.AuthKey != "",
		AcceptRoutes:      cfg.AcceptRoutes,
		AdvertiseExitNode: cfg.AdvertiseExitNode,
		NetfilterMode:     nfMode,
		UpdatedAt:         cfg.UpdatedAt,
	}
}

func (h *Handlers) getConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": toConfigView(h.store.GetConfig())})
}

// updateConfigRequest carries the persisted NetworkConfig plus a
// one-shot force flag: force skips the reachability probe for this
// save only and is never persisted.
type updateConfigRequest struct {
	NetworkConfig
	Force bool `json:"force"`
}

func (h *Handlers) updateConfig(c *gin.Context) {
	var in updateConfigRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cfg := in.NetworkConfig
	if cfg.ControlPlane == "" {
		cfg.ControlPlane = "headscale"
	}
	if cfg.ControlPlane == "headscale" && cfg.ServerURL != "" {
		cfg.ServerURL = strings.TrimRight(cfg.ServerURL, "/")
	}
	// An empty auth key means "keep the stored one": GET never reveals the key,
	// so the frontend resubmits "" when the operator didn't type a new one.
	// (There is deliberately no way to clear the key through this endpoint —
	// rotate it by writing a new value.)
	if cfg.AuthKey == "" {
		cfg.AuthKey = h.store.GetConfig().AuthKey
	}
	nfMode, ok := normalizeNetfilterMode(cfg.NetfilterMode)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的 netfilter_mode，可选值：auto、on、nodivert、off"})
		return
	}
	cfg.NetfilterMode = nfMode

	// Saving a dead login-server address used to silently break every
	// later join — the failure only surfaced 90s into `tailscale up`
	// fetching a control key from a server that never answers.
	// Validate the shape, then probe reachability before persisting;
	// an operator who knows better can force-save once.
	if cfg.ControlPlane == "headscale" && cfg.ServerURL != "" {
		if err := validateServerURL(cfg.ServerURL); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if !in.Force {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
			health := probeControlPlane(ctx, cfg.ServerURL)
			cancel()
			if !health.Reachable {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "控制面不可达，配置未保存：" + health.Error,
					"code":  "control_plane_unreachable",
				})
				return
			}
		}
	}

	old := h.store.GetConfig()
	if err := h.store.UpdateConfig(cfg); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// The address changed: nodes already joined keep dialing the old
	// control plane until they re-join. Flag them so the list can
	// surface "needs re-join" instead of silently drifting.
	if old.ServerURL != cfg.ServerURL {
		_ = h.store.MarkNodesNeedRejoin()
	}
	detail := fmt.Sprintf("更新组网控制面配置: %s", cfg.ControlPlane)
	if in.Force {
		detail += "（强制保存，未做可达性校验）"
	}
	h.recordAudit(c, "update", "network_config", "global", detail)
	c.JSON(http.StatusOK, gin.H{"data": toConfigView(h.store.GetConfig())})
}

// getControlPlaneHealth probes the currently configured login server
// and reports whether it answers. It is a read-only diagnostic: it
// never changes configuration and is exempt from audit, like meshIP.
func (h *Handlers) getControlPlaneHealth(c *gin.Context) {
	cfg := h.store.GetConfig()
	health := ControlPlaneHealth{ServerURL: cfg.ServerURL, CheckedAt: time.Now()}
	if cfg.ControlPlane != "headscale" || cfg.ServerURL == "" {
		health.Error = "未配置 Headscale 服务端地址"
		c.JSON(http.StatusOK, gin.H{"data": health})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	health = probeControlPlane(ctx, cfg.ServerURL)
	c.JSON(http.StatusOK, gin.H{"data": health})
}

// listNodes returns combined list of registered hosts with overlay network status.
func (h *Handlers) listNodes(c *gin.Context) {
	agents := h.reg.ListAgents()
	cachedNodes := h.store.GetAllNodes()

	type NodeView struct {
		HostID       string    `json:"host_id"`
		Hostname     string    `json:"hostname"`
		OS           string    `json:"os"`
		Arch         string    `json:"arch"`
		InternalIP   string    `json:"internal_ip"`
		PublicIP     string    `json:"public_ip"`
		AgentOnline  bool      `json:"agent_online"`
		Installed    bool      `json:"installed"`
		Online       bool      `json:"online"`
		IP           string    `json:"ip"`
		IPv6         string    `json:"ipv6"`
		NodeName     string    `json:"node_name"`
		Version      string    `json:"version"`
		Direct       bool      `json:"direct"`
		DERP         string    `json:"derp"`
		LatencyMS    float64   `json:"latency_ms"`
		Subnets      []string  `json:"subnets"`
		LastChecked  time.Time `json:"last_checked"`
		ErrorMessage string    `json:"error_message,omitempty"`
		ServerURL    string    `json:"server_url,omitempty"`
		NeedsRejoin  bool      `json:"needs_rejoin,omitempty"`
	}

	result := make([]NodeView, 0, len(agents))
	for _, a := range agents {
		st := cachedNodes[a.ID]
		nv := NodeView{
			HostID:       a.ID,
			Hostname:     a.Hostname,
			OS:           a.OS,
			Arch:         a.Arch,
			InternalIP:   a.InternalIP,
			PublicIP:     a.PublicIP,
			AgentOnline:  a.Status == "online",
			Installed:    st.Installed,
			Online:       st.Online,
			IP:           st.IP,
			IPv6:         st.IPv6,
			NodeName:     st.NodeName,
			Version:      st.Version,
			Direct:       st.Direct,
			DERP:         st.DERP,
			LatencyMS:    st.LatencyMS,
			Subnets:      st.Subnets,
			LastChecked:  st.LastChecked,
			ErrorMessage: st.ErrorMessage,
			ServerURL:    st.ServerURL,
			NeedsRejoin:  st.NeedsRejoin,
		}
		result = append(result, nv)
	}

	c.JSON(http.StatusOK, gin.H{"data": result})
}

func (h *Handlers) getNode(c *gin.Context) {
	hostID := c.Param("id")
	st, ok := h.store.GetNodeStatus(hostID)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"data": NodeStatus{HostID: hostID}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": st})
}

// carryJoinState copies the control-plane migration bookkeeping from
// the previously cached status: probing or installing a node must
// never clear which login server it joined with or whether it still
// needs a re-join after the address changed.
func carryJoinState(st NodeStatus, prev NodeStatus) NodeStatus {
	st.ServerURL = prev.ServerURL
	st.NeedsRejoin = prev.NeedsRejoin
	return st
}

// checkNode runs `tailscale status --json` or `tailscale status` on the target agent.
func (h *Handlers) checkNode(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "主机离线，无法探测组网状态"})
		return
	}

	// Keep the migration bookkeeping across every probe outcome below.
	prev, _ := h.store.GetNodeStatus(hostID)

	// 1. Check version & installation
	resVer, err := h.runExec(hub, hostID, "tailscale version", 15)
	if err != nil || resVer.ExitCode != 0 {
		st := carryJoinState(NodeStatus{
			HostID:       hostID,
			Installed:    false,
			Online:       false,
			ErrorMessage: "Tailscale 未安装或未加入 PATH",
			LastChecked:  time.Now(),
		}, prev)
		_ = h.store.SetNodeStatus(st)
		c.JSON(http.StatusOK, gin.H{"data": st})
		return
	}

	verStr := strings.TrimSpace(string(resVer.Stdout))
	verLines := strings.Split(verStr, "\n")
	cleanVer := ""
	if len(verLines) > 0 {
		cleanVer = strings.TrimSpace(verLines[0])
	}

	// 2. Check tailscale status --json
	resStatus, err := h.runExec(hub, hostID, "tailscale status --json", 20)
	if err != nil {
		// The exec itself failed (timeout / agent disconnected): resStatus is
		// nil here, so read the error, never resStatus.Stderr.
		st := carryJoinState(NodeStatus{
			HostID:       hostID,
			Installed:    true,
			Online:       false,
			Version:      cleanVer,
			ErrorMessage: "探测 Tailscale 状态失败: " + err.Error(),
			LastChecked:  time.Now(),
		}, prev)
		_ = h.store.SetNodeStatus(st)
		c.JSON(http.StatusOK, gin.H{"data": st})
		return
	}
	if resStatus.ExitCode != 0 {
		// Possibly daemon not running
		errMsg := string(resStatus.Stderr)
		if errMsg == "" {
			errMsg = string(resStatus.Stdout)
		}
		st := carryJoinState(NodeStatus{
			HostID:       hostID,
			Installed:    true,
			Online:       false,
			Version:      cleanVer,
			ErrorMessage: strings.TrimSpace(errMsg),
			LastChecked:  time.Now(),
		}, prev)
		_ = h.store.SetNodeStatus(st)
		c.JSON(http.StatusOK, gin.H{"data": st})
		return
	}

	// Parse Tailscale status JSON
	var tsJSON struct {
		BackendState string `json:"BackendState"` // "Running", "NeedsLogin", "Stopped"
		Self         struct {
			ID           string   `json:"ID"`
			HostName     string   `json:"HostName"`
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			Online       bool     `json:"Online"`
			CurAddr      string   `json:"CurAddr"`
			Relay        string   `json:"Relay"`
		} `json:"Self"`
	}

	if err := json.Unmarshal(resStatus.Stdout, &tsJSON); err != nil {
		// Fallback to text status
		st := carryJoinState(NodeStatus{
			HostID:       hostID,
			Installed:    true,
			Online:       false,
			Version:      cleanVer,
			ErrorMessage: "解析 Tailscale 状态失败: " + err.Error(),
			LastChecked:  time.Now(),
		}, prev)
		_ = h.store.SetNodeStatus(st)
		c.JSON(http.StatusOK, gin.H{"data": st})
		return
	}

	st := carryJoinState(NodeStatus{
		HostID:      hostID,
		Installed:   true,
		Version:     cleanVer,
		NodeName:    tsJSON.Self.HostName,
		Online:      tsJSON.BackendState == "Running",
		DERP:        tsJSON.Self.Relay,
		LastChecked: time.Now(),
	}, prev)
	if tsJSON.Self.DNSName != "" {
		st.NodeName = strings.TrimRight(tsJSON.Self.DNSName, ".")
	}
	for _, ip := range tsJSON.Self.TailscaleIPs {
		if strings.Contains(ip, ".") && st.IP == "" {
			st.IP = ip
		} else if strings.Contains(ip, ":") && st.IPv6 == "" {
			st.IPv6 = ip
		}
	}

	_ = h.store.SetNodeStatus(st)
	c.JSON(http.StatusOK, gin.H{"data": st})
}

// buildInstallCommand returns the one-shot Tailscale install command for the
// given agent shell. Extracted from installNode for testability.
func buildInstallCommand(shell string) string {
	switch shell {
	case "powershell":
		// pkgs.tailscale.com has no `tailscale-setup-latest.msi` (404); the
		// stable JSON metadata is the supported way to find the current MSI
		// per architecture. Stop on errors so a failed download cannot fall
		// through to msiexec/Start-Service with an empty or stale path.
		return `$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue'; [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; ` +
			`$meta = Invoke-RestMethod -UseBasicParsing -Uri 'https://pkgs.tailscale.com/stable/?mode=json'; ` +
			`$rawArch = $env:PROCESSOR_ARCHITEW6432; if ([string]::IsNullOrWhiteSpace($rawArch)) { $rawArch = $env:PROCESSOR_ARCHITECTURE }; ` +
			`if ($rawArch -match 'arm64') { $arch = 'arm64' } elseif ($rawArch -match '64') { $arch = 'amd64' } elseif ($rawArch -match 'x86|86') { $arch = 'x86' } elseif ([Environment]::Is64BitOperatingSystem) { $arch = 'amd64' } else { $arch = 'x86' }; ` +
			`$pkg = $meta.MSIs.$arch; if ([string]::IsNullOrWhiteSpace($pkg)) { throw "Tailscale has no MSI for architecture '$arch'" }; ` +
			`$msi = Join-Path $env:TEMP $pkg; try { Invoke-WebRequest -UseBasicParsing -Uri "https://pkgs.tailscale.com/stable/$pkg" -OutFile $msi; ` +
			`$p = Start-Process msiexec.exe -Wait -PassThru -ArgumentList "/i ` + "`\"$msi`\"" + ` /qn /norestart"; ` +
			`if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { throw "msiexec failed with exit code $($p.ExitCode)" } } finally { Remove-Item -LiteralPath $msi -Force -ErrorAction SilentlyContinue }; ` +
			`Start-Sleep -Seconds 3; $svc = Get-Service -Name 'Tailscale' -ErrorAction Stop; if ($svc.Status -ne 'Running') { Start-Service -Name 'Tailscale' -ErrorAction Stop }`
	case "sh":
		// Alpine/BusyBox: tailscale lives in the community repo (same precheck
		// as tailscale's own installer.sh), and the OpenRC service is started
		// with `start` first — `restart` on a never-started service has
		// unreliable exit codes on some OpenRC versions, which used to make
		// installNode report failure even though the install succeeded.
		return `rm -rf /tmp/tailscale* /tmp/lighter-installer*; if ! grep -Eq '^http.*/community$' /etc/apk/repositories 2>/dev/null; then if command -v setup-apkrepos >/dev/null 2>&1; then setup-apkrepos -c -1; else echo 'tailscale needs the Alpine community repository enabled in /etc/apk/repositories' >&2; exit 1; fi; fi; apk update && apk add tailscale && rc-update add tailscale default 2>/dev/null; rc-service tailscale start || rc-service tailscale restart`
	default:
		return `curl -fsSL https://tailscale.com/install.sh | sh && systemctl enable --now tailscaled`
	}
}

// wrapWindowsTailscalePath makes a freshly installed Tailscale CLI visible to
// the already-running watchman-agent process. The MSI updates the machine PATH
// but Windows processes keep the environment block they started with, so every
// `tailscale` command after install failed with "not found" until the agent was
// restarted. Prepending the install dir is a no-op when it does not exist.
func wrapWindowsTailscalePath(shell, cmd string) string {
	if shell != "powershell" || !strings.HasPrefix(cmd, "tailscale ") {
		return cmd
	}
	return `$tsDir = Join-Path $env:ProgramFiles 'Tailscale'; if (Test-Path $tsDir) { $env:Path = "$tsDir;$env:Path" }; ` + cmd
}

// installNode starts an async Tailscale installation on the host.
//
// The install exec can take minutes, so this only validates and returns
// 202 + task_id; the work runs in runInstallTask and the client polls
// GET /network/nodes/:id/tasks/:taskId. A synchronous reply here would
// be cut by any proxy on the path (Cloudflare: 100s) while the install
// kept running — a false timeout for a task that later succeeds.
func (h *Handlers) installNode(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "主机离线，无法安装 Tailscale"})
		return
	}

	agent := h.reg.GetAgent(hostID)
	if agent == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到主机信息"})
		return
	}

	task, ok := h.tasks.Start(hostID, TaskKindInstall)
	if !ok {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "该主机已有进行中的组网任务，请稍后重试",
			"task_id": task.ID,
			"status":  string(task.Status),
		})
		return
	}

	shell := agentShellFor(agent)
	cmd := buildInstallCommand(shell)

	h.recordAudit(c, "install", "network_node", hostID, "一键安装 Tailscale 客户端")

	go h.runInstallTask(task, hub, shell, cmd)

	c.JSON(http.StatusAccepted, gin.H{
		"ok":      true,
		"task_id": task.ID,
		"status":  string(TaskRunning),
		"message": "安装任务已开始，后台执行中",
	})
}

// runInstallTask runs the installer exec in the background and records
// the outcome on the task. The durable result (installed=true) is written
// to NodeStatus, so a lost task record is recoverable by probing the node.
func (h *Handlers) runInstallTask(task *NetworkTask, hub *rpc.Hub, shell, cmd string) {
	res, err := h.runExecWithTimeout(hub, cmd, shell, 300)
	if err != nil {
		h.tasks.Finish(task, TaskFailed, "执行安装超时或出错", err.Error())
		return
	}

	if res.ExitCode != 0 {
		out := string(res.Stderr)
		if out == "" {
			out = string(res.Stdout)
		}
		h.tasks.Finish(task, TaskFailed,
			"安装脚本执行失败 (exit code: "+strconv.Itoa(int(res.ExitCode))+")",
			strings.TrimSpace(out))
		return
	}

	// Recheck status
	time.Sleep(2 * time.Second)
	prev, _ := h.store.GetNodeStatus(task.HostID)
	st := carryJoinState(NodeStatus{
		HostID:      task.HostID,
		Installed:   true,
		Online:      false,
		LastChecked: time.Now(),
	}, prev)
	_ = h.store.SetNodeStatus(st)

	h.tasks.Finish(task, TaskSuccess, "Tailscale 安装成功并已启动守护进程", strings.TrimSpace(string(res.Stdout)))
}

type JoinRequest struct {
	AuthKey           string `json:"auth_key"`
	ServerURL         string `json:"server_url"`
	AcceptRoutes      *bool  `json:"accept_routes"`
	AdvertiseRoutes   string `json:"advertise_routes"`    // e.g. "192.168.1.0/24"
	AdvertiseExitNode bool   `json:"advertise_exit_node"` // e.g. "--advertise-exit-node"
	Hostname          string `json:"hostname"`
	Reset             bool   `json:"reset"`
	NetfilterMode     string `json:"netfilter_mode"`
}

// buildJoinArgs assembles the `tailscale up` argument list.
//
// Every user- or config-supplied value is quoted for the target shell: the
// final command is a single string executed by the agent's shell, so an
// unquoted value such as --hostname='x; rm -rf / #' would run arbitrary
// commands on the remote host (the audit record only says "join network",
// hiding the real command).
func buildJoinArgs(shell, authKey, serverURL string, acceptRoutes bool, advertiseRoutes string, advertiseExitNode bool, hostname string, reset bool, netfilterMode string) []string {
	args := []string{"tailscale", "up", "--authkey=" + shellQuoteArg(shell, authKey)}

	if serverURL != "" {
		args = append(args, "--login-server="+shellQuoteArg(shell, serverURL))
	}
	if acceptRoutes {
		args = append(args, "--accept-routes=true")
	}
	// Always disable MagicDNS override on managed servers to prevent host DNS hijacking
	// and avoid deadlock loops with Docker containers relying on public DNS.
	args = append(args, "--accept-dns=false")

	if shell != "powershell" && netfilterMode != "" {
		args = append(args, "--netfilter-mode="+netfilterMode)
	}

	if advertiseRoutes != "" {
		args = append(args, "--advertise-routes="+shellQuoteArg(shell, advertiseRoutes))
	}
	if advertiseExitNode {
		args = append(args, "--advertise-exit-node")
	}
	if hostname != "" {
		args = append(args, "--hostname="+shellQuoteArg(shell, hostname))
	}
	// `--reset` discards the local node state and re-enrolls the node with a NEW
	// node key, so the control plane treats it as a brand new node and hands out
	// a different 100.x.y.z address. That is why re-joining after a failure used
	// to silently change the mesh IP. Only reset when explicitly requested
	// (e.g. the node key is genuinely corrupted or the host was re-imaged).
	if reset {
		args = append(args, "--reset")
	}
	return args
}

// joinNode starts an async `tailscale up` to enroll the node into the mesh.
//
// Same async shape as installNode: validates, returns 202 + task_id, and
// the exec runs in runJoinTask while the client polls the task endpoint.
// The previous address is captured before the exec so the task can report
// whether the mesh IP changed (see §8.7 rule 1: no --reset unless asked).
func (h *Handlers) joinNode(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "主机离线，无法加入组网"})
		return
	}

	agent := h.reg.GetAgent(hostID)
	if agent == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到主机信息"})
		return
	}

	var req JoinRequest
	_ = c.ShouldBindJSON(&req)

	globalCfg := h.store.GetConfig()

	// Pick parameters (request override or global default)
	authKey := req.AuthKey
	if authKey == "" {
		authKey = globalCfg.AuthKey
	}
	if authKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "未提供 Auth Key，请在全局组网设置中预设或在此处填入"})
		return
	}

	serverURL := req.ServerURL
	if serverURL == "" && globalCfg.ControlPlane == "headscale" {
		serverURL = globalCfg.ServerURL
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"auth_key", authKey},
		{"server_url", serverURL},
		{"advertise_routes", req.AdvertiseRoutes},
		{"hostname", req.Hostname},
	} {
		if containsExecControlChars(field.value) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "参数 " + field.name + " 包含非法控制字符"})
			return
		}
	}

	// Fail fast when the control plane is dead: without this the join
	// burns the full 90s exec budget on `tailscale up` fetching a
	// control key from a server that never answers, and the node sits
	// in "Logged out" retrying every couple of minutes.
	if serverURL != "" {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		health := probeControlPlane(ctx, serverURL)
		cancel()
		if !health.Reachable {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "控制面不可达，无法加入组网：" + health.Error,
				"code":  "control_plane_unreachable",
			})
			return
		}
	}

	acceptRoutes := true
	if req.AcceptRoutes != nil {
		acceptRoutes = *req.AcceptRoutes
	} else {
		acceptRoutes = globalCfg.AcceptRoutes
	}

	nfMode := NetfilterAuto
	if strings.TrimSpace(req.NetfilterMode) != "" {
		var ok bool
		nfMode, ok = normalizeNetfilterMode(req.NetfilterMode)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的 netfilter_mode，可选值：auto、on、nodivert、off"})
			return
		}
	} else if normalized, ok := normalizeNetfilterMode(globalCfg.NetfilterMode); ok {
		nfMode = normalized
	}

	task, ok := h.tasks.Start(hostID, TaskKindJoin)
	if !ok {
		c.JSON(http.StatusConflict, gin.H{
			"error":   "该主机已有进行中的组网任务，请稍后重试",
			"task_id": task.ID,
			"status":  string(task.Status),
		})
		return
	}

	agentShell := agentShellFor(agent)

	// Remember the previous address so we can report whether it changed.
	prevStatus, _ := h.store.GetNodeStatus(hostID)
	prevIP := prevStatus.IP

	h.recordAudit(c, "join", "network_node", hostID, "执行 tailscale up 加入异地组网")

	go h.runJoinTask(task, hub, joinTaskParams{
		shell:             agentShell,
		isWindows:         isWindowsAgent(agent),
		authKey:           authKey,
		serverURL:         serverURL,
		acceptRoutes:      acceptRoutes,
		advertiseRoutes:   req.AdvertiseRoutes,
		advertiseExitNode: req.AdvertiseExitNode,
		hostname:          req.Hostname,
		reset:             req.Reset,
		netfilterMode:     nfMode,
		prevStatus:        prevStatus,
		prevIP:            prevIP,
	})

	c.JSON(http.StatusAccepted, gin.H{
		"ok":      true,
		"task_id": task.ID,
		"status":  string(TaskRunning),
		"message": "加入组网任务已开始，后台执行中",
	})
}

type joinTaskParams struct {
	shell             string
	isWindows         bool // from host OS, not the shell
	authKey           string
	serverURL         string
	acceptRoutes      bool
	advertiseRoutes   string
	advertiseExitNode bool
	hostname          string
	reset             bool
	netfilterMode     string
	prevStatus        NodeStatus
	prevIP            string
}

// runJoinTask runs `tailscale up` in the background and records the outcome
// on the task, including the new mesh IP and whether it changed.
func (h *Handlers) runJoinTask(task *NetworkTask, hub *rpc.Hub, p joinTaskParams) {
	hasRouterRole := strings.TrimSpace(p.advertiseRoutes) != "" || p.advertiseExitNode
	var probe cgnatProbe
	if !p.isWindows && p.netfilterMode == NetfilterAuto {
		probe = evalCGNATProbe(h.runExecWithTimeout(hub, cgnatProbeCmd, p.shell, 10))
	}
	nf := resolveNetfilterMode(p.isWindows, p.netfilterMode, hasRouterRole, probe)
	h.tasks.SetJoinNetfilter(task, nf.EffectiveMode, nf.Warning)
	cmd := strings.Join(buildJoinArgs(p.shell, p.authKey, p.serverURL, p.acceptRoutes, p.advertiseRoutes, p.advertiseExitNode, p.hostname, p.reset, nf.EffectiveMode), " ")

	res, err := h.runExecWithTimeout(hub, cmd, p.shell, 90)
	if err != nil {
		h.tasks.Finish(task, TaskFailed, "加入组网失败: 执行命令超时 (90s)",
			"超时通常由于目标客户端版本过旧被 Headscale 拒绝握手、网络不通、控制面不可达或未启动 tailscaled")
		return
	}

	if res.ExitCode != 0 {
		out := string(res.Stderr)
		if out == "" {
			out = string(res.Stdout)
		}
		detailMsg := strings.TrimSpace(out)
		if res.Error != "" {
			detailMsg = res.Error + ": " + detailMsg
		}
		if hint := joinFailureHint(detailMsg); hint != "" {
			detailMsg = hint + "\n" + detailMsg
		}
		h.tasks.Finish(task, TaskFailed,
			"加入组网失败 (exit code: "+strconv.Itoa(int(res.ExitCode))+")", detailMsg)
		return
	}

	// Give it a brief moment to assign IP, then read it back.
	time.Sleep(2 * time.Second)
	ipStr, ip6Str := h.querySelfIPs(hub, p.shell, task.HostID)

	st := p.prevStatus
	st.HostID = task.HostID
	st.Installed = true
	st.Online = true
	// Record which control plane this join landed on and clear the
	// migration flag: this node is now on the current address.
	st.ServerURL = p.serverURL
	st.NeedsRejoin = false
	if ipStr != "" {
		st.IP = ipStr
	}
	if ip6Str != "" {
		st.IPv6 = ip6Str
	}
	st.LastChecked = time.Now()
	_ = h.store.SetNodeStatus(st)

	h.tasks.SetJoinResult(task, ipStr, p.prevIP, p.prevIP != "" && ipStr != "" && p.prevIP != ipStr)
	successMsg := "成功加入异地虚拟网络！"
	successDetail := ""
	if nf.AutoMitigated {
		successMsg = "成功加入异地虚拟网络（已自动启用 --netfilter-mode=off 避开 CGNAT 冲突）"
		successDetail = nf.Notice
	}
	h.tasks.Finish(task, TaskSuccess, successMsg, successDetail)
}

// getTask returns one async install/join task for polling. The task must
// belong to the host in the path; anything else (unknown id, expired
// result, other host) reads as 404 so the client falls back to probing
// the node with POST .../check.
func (h *Handlers) getTask(c *gin.Context) {
	task, ok := h.tasks.Get(c.Param("taskId"))
	if !ok || task.HostID != c.Param("id") {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在或已过期，请点探测确认当前状态"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": task})
}

// querySelfIPs reads the node's own Tailscale addresses.
//
// `tailscale status --json` is preferred because it returns IPv4 and IPv6 in one
// round-trip and also works when `tailscale ip` is missing from older builds.
func (h *Handlers) querySelfIPs(hub *rpc.Hub, shell, hostID string) (string, string) {
	if res, err := h.runExecWithTimeout(hub, "tailscale status --json", shell, 20); err == nil && res != nil && res.ExitCode == 0 {
		var st struct {
			Self struct {
				TailscaleIPs []string `json:"TailscaleIPs"`
			} `json:"Self"`
		}
		if err := json.Unmarshal(res.Stdout, &st); err == nil {
			var v4, v6 string
			for _, ip := range st.Self.TailscaleIPs {
				ip = strings.TrimSpace(ip)
				if strings.Contains(ip, ":") {
					if v6 == "" {
						v6 = ip
					}
				} else if v4 == "" {
					v4 = ip
				}
			}
			if v4 != "" || v6 != "" {
				return v4, v6
			}
		}
	}
	if res, err := h.runExecWithTimeout(hub, "tailscale ip -4", shell, 10); err == nil && res != nil && res.ExitCode == 0 {
		return strings.TrimSpace(string(res.Stdout)), ""
	}
	return "", ""
}

// leaveNode executes `tailscale down` or `tailscale logout`.
func (h *Handlers) leaveNode(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "主机离线"})
		return
	}

	action := c.DefaultQuery("action", "down") // "down" or "logout"
	var cmd string
	if action == "logout" {
		cmd = "tailscale logout"
	} else {
		cmd = "tailscale down"
	}

	h.recordAudit(c, "leave", "network_node", hostID, fmt.Sprintf("执行 %s 退出/断开异地组网", cmd))

	res, err := h.runExec(hub, hostID, cmd, 30)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	st, _ := h.store.GetNodeStatus(hostID)
	// GetNodeStatus returns a zero value when the host has never been cached
	// (e.g. a freshly registered agent that was never probed). Set HostID so
	// the store keeps the record under the real host key instead of writing
	// it to nodes[""].
	st.HostID = hostID
	st.Online = false
	if action == "logout" {
		st.IP = ""
		st.IPv6 = ""
		st.NodeName = ""
		// Logged out: no control-plane affiliation remains.
		st.ServerURL = ""
		st.NeedsRejoin = false
	}
	st.LastChecked = time.Now()
	_ = h.store.SetNodeStatus(st)

	c.JSON(http.StatusOK, gin.H{
		"ok":      res.ExitCode == 0,
		"message": fmt.Sprintf("已成功执行 %s", cmd),
		"detail":  strings.TrimSpace(string(res.Stdout)),
		"data":    st,
	})
}

type PingRequest struct {
	Target string `json:"target"` // 100.x.y.z IP or FQDN node name
	Count  int    `json:"count"`  // default 3
}

// pingNode executes `tailscale ping` from this host to another node in the mesh.
func (h *Handlers) pingNode(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "发起端主机离线"})
		return
	}

	var req PingRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Target == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "必须指定目标虚拟 IP 或节点名"})
		return
	}
	if containsExecControlChars(req.Target) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标地址包含非法控制字符"})
		return
	}
	if req.Count <= 0 || req.Count > 10 {
		req.Count = 3
	}

	shell := agentShellFor(h.reg.GetAgent(hostID))
	target := shellQuoteArg(shell, req.Target)
	// `--until-direct=false`: since v1.24 `tailscale ping` defaults to
	// until-direct=true, i.e. it keeps probing until a direct path is
	// established. The first probes almost always traverse DERP, so the command
	// hangs well past its budget and returns nothing useful.
	// `--timeout`: bound each probe so a black-holed target cannot stall the call.
	cmd := fmt.Sprintf("tailscale ping --until-direct=false -c %d --timeout=5s %s", req.Count, target)

	res, err := h.runExecWithTimeout(hub, cmd, shell, 40)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "Ping 测速失败: " + err.Error(),
			"hint":  "Agent 未在超时时间内返回结果，通常是 tailscaled 未运行或主机负载过高",
		})
		return
	}

	output := strings.TrimSpace(string(res.Stdout))
	stderr := strings.TrimSpace(string(res.Stderr))
	if output == "" {
		output = stderr
	}

	// Older Tailscale builds (<1.24) do not know --until-direct/--timeout.
	// Retry with the minimal flag set instead of failing outright.
	if res.ExitCode != 0 && looksLikeUnknownFlag(output) {
		legacy := fmt.Sprintf("tailscale ping -c %d %s", req.Count, target)
		if res2, err2 := h.runExecWithTimeout(hub, legacy, shell, 40); err2 == nil && res2 != nil {
			res = res2
			output = strings.TrimSpace(string(res2.Stdout))
			if output == "" {
				output = strings.TrimSpace(string(res2.Stderr))
			}
		}
	}

	direct, derp, latency := parsePingOutput(output)

	resp := pingResult{
		OK:        res.ExitCode == 0 && strings.Contains(output, "pong from"),
		Output:    output,
		Direct:    direct,
		DERP:      derp,
		LatencyMS: latency,
	}
	if res.Error != "" {
		resp.Error = res.Error
	}
	if !resp.OK {
		resp.Hint = pingFailureHint(output, res.Error)
	} else if !direct {
		resp.Hint = "当前经 DERP 中继转发，尚未建立 P2P 直连（检查 UDP 41641 是否被防火墙/NAT 拦截）"
	}
	c.JSON(http.StatusOK, resp)
}

// pingResult is the payload returned by the connectivity probe.
type pingResult struct {
	OK        bool    `json:"ok"`
	Output    string  `json:"output"`
	Direct    bool    `json:"direct"`
	DERP      string  `json:"derp"`
	LatencyMS float64 `json:"latency_ms"`
	Error     string  `json:"error,omitempty"`
	Hint      string  `json:"hint,omitempty"`
}

var (
	rePingPong   = regexp.MustCompile(`pong\s+from\s+.*`)
	rePingDERP   = regexp.MustCompile(`DERP\(([^)]+)\)`)
	rePingLatMS  = regexp.MustCompile(`in\s+([0-9]+(?:\.[0-9]+)?)\s*ms`)
	rePingLatSec = regexp.MustCompile(`in\s+([0-9]+(?:\.[0-9]+)?)\s*s\b`)
)

// looksLikeUnknownFlag reports whether a CLI failure was caused by an
// unsupported flag, so we can retry with a compatible command.
func looksLikeUnknownFlag(output string) bool {
	low := strings.ToLower(output)
	return strings.Contains(low, "unknown flag") ||
		strings.Contains(low, "flag provided but not defined") ||
		strings.Contains(low, "unknown long flag") ||
		strings.Contains(low, "unknown shorthand flag")
}

// parsePingOutput extracts link type and latency from `tailscale ping` output.
//
// Real-world shapes it must handle:
//
//	pong from 100.64.1.2 via DERP(syd) in 120ms                 (legacy)
//	pong from 100.64.1.2 via 1.2.3.4:41641 in 15ms              (direct)
//	pong from node-a (100.64.1.2) via DERP(nyc) in 30ms         (modern)
//	pong from node-a (100.64.1.2) via direct in 12ms
func parsePingOutput(output string) (direct bool, derp string, latency float64) {
	line := ""
	for _, l := range strings.Split(output, "\n") {
		if rePingPong.MatchString(l) {
			line = strings.TrimSpace(l) // keep the LAST successful probe
		}
	}
	if line == "" {
		return false, "", 0
	}

	if m := rePingDERP.FindStringSubmatch(line); len(m) > 1 {
		derp = "DERP(" + m[1] + ") 中继"
		direct = false
	} else if strings.Contains(line, "via") {
		direct = true
		derp = "Direct (P2P 直连)"
	}

	if m := rePingLatMS.FindStringSubmatch(line); len(m) > 1 {
		latency, _ = strconv.ParseFloat(m[1], 64)
	} else if m := rePingLatSec.FindStringSubmatch(line); len(m) > 1 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			latency = v * 1000
		}
	}
	return direct, derp, latency
}

// pingFailureHint turns an empty/cryptic failure into an actionable message.
func pingFailureHint(output, execErr string) string {
	low := strings.ToLower(output + " " + execErr)
	switch {
	case strings.Contains(low, "timeout") || strings.Contains(low, "timed out"):
		return "命令超时：tailscaled 可能未运行，或目标节点长时间无响应"
	case strings.Contains(low, "no reply"), strings.Contains(low, "no response"):
		return "目标无响应：对方可能离线、ACL 未放行，或 UDP 被防火墙拦截"
	case strings.Contains(low, "unknown node"), strings.Contains(low, "not found"), strings.Contains(low, "no such host"):
		return "目标 IP/节点名不在当前 Tailnet 内，请确认地址是否正确且对方已加入组网"
	case strings.Contains(low, "not logged in"), strings.Contains(low, "needslogin"):
		return "本机 Tailscale 尚未登录，请先执行「加入组网」"
	case strings.Contains(low, "not found"), strings.Contains(low, "command not found"):
		return "本机未找到 tailscale 命令，请先安装客户端"
	case strings.TrimSpace(output) == "":
		return "命令无任何输出：请确认本机已安装 tailscale 且已加入组网（可用「探测」按钮复核状态）"
	default:
		return "请展开原始输出查看 tailscale 的报错详情"
	}
}

func containsExecControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

// shellQuoteArg quotes a value so it survives being embedded in a shell
// command string executed by the agent. Quoting follows the target shell:
// PowerShell single-quoted strings escape an embedded quote by doubling it
// (”), POSIX shells use '\”. Values without special characters are returned
// unchanged.
func shellQuoteArg(shell, s string) string {
	if shell == "powershell" {
		s = strings.NewReplacer(
			"\r", "",
			"\n", "",
			"\x00", "",
			"\u2018", "'",
			"\u2019", "'",
			"\u201a", "'",
			"\u201b", "'",
		).Replace(s)
	}
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\r\n'\"$&|;<>()\\`*?[]#!{}~\u2018\u2019\u201a\u201b") {
		return s
	}
	if shell == "powershell" {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// agentShellFor returns the shell used to run commands on a given agent.
//
// Hardcoding "bash" breaks Windows (no bash) and Alpine/BusyBox hosts (bash not
// installed by default): the command fails instantly with "executable file not
// found", which made status/ping probes look like a network problem.
func agentShellFor(agent *rpc.Agent) string {
	if agent == nil {
		return "bash"
	}
	if isWindowsAgent(agent) {
		return "powershell"
	}
	distro := strings.ToLower(agent.Distro)
	if strings.Contains(distro, "alpine") || strings.Contains(distro, "busybox") {
		return "sh"
	}
	return "bash"
}

// isWindowsAgent reports whether the agent host OS is Windows. OS-level
// decisions (e.g. --netfilter-mode support) use this rather than the shell.
func isWindowsAgent(agent *rpc.Agent) bool {
	return agent != nil && strings.Contains(strings.ToLower(agent.OS), "windows")
}

// runExec runs cmd on hostID using a shell that matches the host OS.
func (h *Handlers) runExec(hub *rpc.Hub, hostID, cmd string, timeoutSec int) (*agentpb.ExecResult, error) {
	return h.runExecWithTimeout(hub, cmd, agentShellFor(h.reg.GetAgent(hostID)), timeoutSec)
}

func (h *Handlers) runExecWithTimeout(hub *rpc.Hub, cmd, shell string, timeoutSec int) (*agentpb.ExecResult, error) {
	cmd = wrapWindowsTailscalePath(shell, cmd)
	execID := randomToken(8)
	resultCh := make(chan *agentpb.ExecResult, 1)

	hub.SetRespHandler(execID, func(msg *agentpb.AgentMessage) {
		if msg == nil {
			hub.SetRespHandler(execID, nil)
			resultCh <- nil
			return
		}
		if msg.GetExecResult() == nil {
			// Streaming chunk (ExecOutput): not the result; keep waiting.
			return
		}
		hub.SetRespHandler(execID, nil)
		resultCh <- msg.GetExecResult()
	})

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_Exec{
			Exec: &agentpb.ExecRequest{
				ExecId:     execID,
				Shell:      shell,
				Command:    cmd,
				IsScript:   false,
				TimeoutSec: int32(timeoutSec),
				// Network probes (tailscale status/ping) may stay
				// silent; stall detection is off by design.
				StallTimeoutSec: 0,
			},
		},
	})

	select {
	case res := <-resultCh:
		if res == nil {
			return nil, fmt.Errorf("agent closed connection during execution")
		}
		return res, nil
	case <-time.After(time.Duration(timeoutSec+15) * time.Second):
		hub.SetRespHandler(execID, nil)
		return nil, fmt.Errorf("execution timed out on agent")
	}
}

func (h *Handlers) recordAudit(c *gin.Context, action, targetType, targetID, detail string) {
	if h.audit == nil {
		return
	}
	user := ""
	if u, exists := c.Get("username"); exists {
		if s, ok := u.(string); ok {
			user = s
		}
	}
	h.audit.Record(audit.Entry{
		Timestamp:  time.Now(),
		Username:   user,
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Detail:     detail,
		IP:         c.ClientIP(),
		UserAgent:  c.Request.UserAgent(),
		RiskLevel:  audit.RiskMedium,
		Result:     audit.ResultSuccess,
	})
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
