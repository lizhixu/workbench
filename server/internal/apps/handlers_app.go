package apps

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"context"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/repoinspect"
	"watchman/server/internal/rpc"
	"watchman/server/internal/settings"
)

// AIDiagnoseFunc is a pluggable analyzer for failed deployment logs.
type AIDiagnoseFunc func(ctx context.Context, command, stdout, stderr string, exitCode int32) (any, error)

// AppHandlers manages Git-linked application CRUD, deployments and rollback.
type AppHandlers struct {
	reg      *rpc.Registry
	store    *Store
	engine   *Engine
	settings *settings.Store
	ai       AIDiagnoseFunc

	imageInspector     ImageInspectFunc
	imageAuthInspector ImageAuthInspectFunc
	imageVault         ImageVaultFunc
	repoInspector      RepoInspectFunc
	containerInspector ContainerInspectFunc
	actionsSetup       ActionsSetupProvider
	// Network preset wiring (injected by the router): read the global control
	// plane URL / whether a preset key exists, and write the preset key.
	// Nil = 组网配置不可用.
	readNetworkPreset  func() (serverURL string, authKeySet bool)
	saveNetworkAuthKey func(key string) error
}

// NewAppHandlers creates the application management handlers.
func NewAppHandlers(reg *rpc.Registry, store *Store, engine *Engine) *AppHandlers {
	return &AppHandlers{reg: reg, store: store, engine: engine}
}

// SetActionsSetup injects the GitHub App Actions workflow/secrets setup service.
func (h *AppHandlers) SetActionsSetup(p ActionsSetupProvider) {
	h.actionsSetup = p
}

// SetSettings supplies the trusted public URL used for upload restore callbacks.
func (h *AppHandlers) SetSettings(s *settings.Store) {
	h.settings = s
}

// SetNetworkPreset injects the global 组网预设 reader/writer (wired to
// network.Store by the router): read yields the control-plane URL and whether
// a preset key exists, save persists a new preset key.
func (h *AppHandlers) SetNetworkPreset(
	read func() (serverURL string, authKeySet bool),
	save func(key string) error,
) {
	h.readNetworkPreset = read
	h.saveNetworkAuthKey = save
}

// SetAI injects the AI assistant for deployment failure diagnosis.
func (h *AppHandlers) SetAI(fn AIDiagnoseFunc) {
	h.ai = fn
}

// RegisterAppRoutes mounts the application lifecycle routes. Reads are open
// to every authenticated role; mutations (create/deploy/rollback/delete)
// require admin or operator and the caller wraps them with the audit
// middleware. The webhook endpoint is public but authenticated by its own
// random token, mirroring CI providers' webhook semantics.
func (h *AppHandlers) RegisterAppRoutes(readRG, writeRG, public *gin.RouterGroup) {
	readRG.GET("/apps", h.listApps)
	readRG.GET("/apps-status", h.appStatuses)
	readRG.GET("/apps/:id", h.getApp)
	readRG.GET("/apps/:id/deployments", h.listDeployments)
	readRG.GET("/apps/:id/deployments/:depID", h.getDeployment)
	readRG.GET("/apps/:id/triggers", h.listTriggerEvents)
	readRG.POST("/apps/:id/deployments/:depID/diagnose", h.diagnoseDeployment)
	readRG.GET("/apps/:id/status", h.appStatus)
	// App volume backup/restore: archive listing and download are reads (the
	// download 302s to a pre-signed S3 GET).
	readRG.GET("/apps/:id/volume-backups", h.listVolumeBackups)
	readRG.GET("/apps/:id/volume-backups/:archiveID/download", h.downloadVolumeBackup)
	readRG.GET("/apps/:id/volumes", h.getAppVolumes)

	// Image / repository metadata probing: read-only ground-truth fetchers used
	// by the create-form auto-fill hints and the AI app assistant. No state is
	// mutated, so these stay on the read group without operation audit.
	readRG.POST("/apps/inspect-image", h.inspectImage)
	readRG.POST("/apps/inspect-repo", h.inspectRepo)
	readRG.POST("/apps/inspect-container", h.inspectContainer)

	writeRG.POST("/apps", h.createApp)
	writeRG.PUT("/apps/:id", h.updateApp)
	writeRG.DELETE("/apps/:id", h.deleteApp)
	writeRG.POST("/apps/:id/deploy", h.deployApp)
	writeRG.POST("/apps/:id/upgrade", h.upgradeApp)
	writeRG.POST("/apps/:id/deployments/cancel", h.cancelDeployment)
	writeRG.POST("/apps/:id/rollback", h.rollbackApp)
	writeRG.POST("/apps/:id/stop", h.stopApp)
	writeRG.POST("/apps/:id/start", h.startApp)
	writeRG.POST("/apps/:id/restart", h.restartApp)
	writeRG.POST("/apps/:id/actions/setup", h.setupActions)
	// Headscale pre-auth keys are credentials: the command runs inside the app
	// container (users create + preauthkeys create), so it rides the audited
	// write group. The key is returned to the caller only and never persisted.
	writeRG.POST("/apps/:id/headscale/preauthkey", h.generateHeadscalePreAuthKey)
	writeRG.POST("/apps/:id/headscale/preauthkey/apply", h.applyHeadscalePreAuthKeyToNetwork)
	// Service migration: moving an app across hosts (optionally with its
	// volumes) is a high-risk mutation, so it rides the audited write group.
	// The precheck only probes readiness and stays on the read group.
	writeRG.POST("/apps/:id/migrate", h.migrateApp)
	readRG.POST("/apps/:id/migrate/precheck", h.precheckMigrate)
	// Volume backup/restore mutates host data (tar over live volume dirs) and
	// a restore stops/restarts the app container, so these ride the audited
	// write group.
	writeRG.POST("/apps/:id/volume-backups", h.createVolumeBackup)
	writeRG.POST("/apps/:id/volume-backups/:archiveID/restore", h.restoreVolumeBackup)
	writeRG.DELETE("/apps/:id/volume-backups/:archiveID", h.deleteVolumeBackup)
	// Upload-restore runs in two phases: the scan stages the files on the
	// panel and auto-recognizes their target volumes; the commit consumes the
	// reviewed pairings and lets the agent pull the bytes back for the shared
	// restore core. Both mutate panel/app state, so both ride the audited
	// write group.
	writeRG.POST("/apps/:id/volume-backups/upload-scan", h.scanVolumeUploads)
	writeRG.POST("/apps/:id/volume-backups/upload-commit", h.commitVolumeUploadRestore)

	// Git provider webhooks: no JWT, token-in-path authentication.
	public.POST("/apps/webhook/:token", h.webhook)
	public.GET("/apps/webhook/:token", h.webhookGet)
	// Agent download of an uploaded restore file: no JWT (the agent holds
	// no panel session); the one-time token in the path is the credential.
	public.GET("/volume-uploads/:token", h.downloadVolumeUpload)
}

func (h *AppHandlers) listApps(c *gin.Context) {
	apps := h.store.ListApps()
	c.JSON(http.StatusOK, gin.H{"data": apps})
}

func (h *AppHandlers) getApp(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": app})
}

type createAppReq struct {
	Name                string            `json:"name"`
	HostID              string            `json:"host_id"`
	SourceType          string            `json:"source_type"` // "git" | "raw_compose" | "image" | "template"
	RepoURL             string            `json:"repo_url"`
	Branch              string            `json:"branch"`
	AuthVaultID         string            `json:"auth_vault_id"`
	RegistryVaultID     string            `json:"registry_vault_id"`
	CIRepo              string            `json:"ci_repo"`
	AutoDeploy          bool              `json:"auto_deploy"`
	WatchPaths          []string          `json:"watch_paths"`
	BuildType           string            `json:"build_type"`
	Dockerfile          string            `json:"dockerfile"`
	BuildContext        string            `json:"build_context"`
	BuildTimeout        int32             `json:"build_timeout_sec"`
	ComposeContent      string            `json:"compose_content"` // raw compose.yaml
	Image               string            `json:"image"`           // pre-built image for source_type=image/template
	TemplateID          string            `json:"template_id"`
	TemplateParams      map[string]string `json:"template_params"`
	EnvVars             map[string]string `json:"env_vars"`
	Ports               []PortMapping     `json:"ports"`
	Volumes             []string          `json:"volumes"`
	HealthcheckURL      string            `json:"healthcheck_url"`
	ContainerName       string            `json:"container_name"`
	AdoptContainer      string            `json:"adopt_container"`
	AdoptComposeProject string            `json:"adopt_compose_project"`
	// Mesh Forwarding (TCP Relay via an entry host)
	MeshForwardEnabled    bool   `json:"mesh_forward_enabled"`
	MeshForwardHostID     string `json:"mesh_forward_host_id"`
	MeshForwardEntryPort  int    `json:"mesh_forward_entry_port"`
	MeshForwardTargetPort int    `json:"mesh_forward_target_port"`
}

func (r *createAppReq) validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("应用名称不能为空")
	}
	if r.HostID == "" {
		return fmt.Errorf("必须选择目标主机")
	}

	srcType := r.SourceType
	if srcType == "" {
		srcType = "git"
	}

	switch srcType {
	case "raw_compose":
		if strings.TrimSpace(r.ComposeContent) == "" {
			return fmt.Errorf("Docker Compose 内容不能为空")
		}
	case "image":
		if strings.TrimSpace(r.Image) == "" {
			return fmt.Errorf("镜像地址不能为空")
		}
	case "template":
		if strings.TrimSpace(r.TemplateID) == "" {
			return fmt.Errorf("必须选择应用模板")
		}
	case "git":
		if strings.TrimSpace(r.RepoURL) == "" {
			return fmt.Errorf("Git 仓库地址不能为空")
		}
		if !strings.HasPrefix(r.RepoURL, "https://") && !strings.HasPrefix(r.RepoURL, "http://") {
			return fmt.Errorf("仅支持 http(s) Git 仓库地址")
		}
	default:
		return fmt.Errorf("不支持的部署来源类型: %s", srcType)
	}

	for k, v := range r.EnvVars {
		if k == "" || v == "" {
			return fmt.Errorf("环境变量名与值都不能为空")
		}
	}
	for _, pm := range r.Ports {
		if pm.Host <= 0 || pm.Host > 65535 || pm.Container <= 0 || pm.Container > 65535 {
			return fmt.Errorf("端口映射非法: %d:%d", pm.Host, pm.Container)
		}
	}
	if r.MeshForwardEnabled {
		if err := validateMeshForward(r.HostID, r.MeshForwardEnabled, r.MeshForwardHostID, r.MeshForwardEntryPort, r.MeshForwardTargetPort); err != nil {
			return err
		}
	}
	if len(r.WatchPaths) > 0 && srcType != "git" {
		return fmt.Errorf("监听目录仅适用于 Git 来源应用")
	}
	normalized, err := NormalizeWatchPaths(r.WatchPaths)
	if err != nil {
		return err
	}
	r.WatchPaths = normalized
	if srcType == "git" {
		if ctxDir, err := repoinspect.NormalizeSubdir(r.BuildContext); err != nil {
			return err
		} else if ctxDir == "" {
			r.BuildContext = "."
		} else {
			r.BuildContext = ctxDir
		}
	}
	if ac := strings.TrimSpace(r.AdoptContainer); ac != "" {
		if strings.HasPrefix(ac, "-") || strings.ContainsAny(ac, " \t\r\n") {
			return fmt.Errorf("待接管容器名称非法")
		}
	}
	if ap := strings.TrimSpace(r.AdoptComposeProject); ap != "" {
		if strings.HasPrefix(ap, "-") || strings.ContainsAny(ap, " \t\r\n") {
			return fmt.Errorf("待接管 Compose 项目名非法")
		}
		if strings.HasPrefix(ap, "watchman-app_") {
			return fmt.Errorf("不能接管 Watchman 自身管理的 Compose 项目")
		}
	}
	return nil
}

// validateMeshForward enforces the entry-host relay rules shared by create
// and update: hostID is the app's own deploy host (immutable on update).
func validateMeshForward(appHostID string, enabled bool, entryHostID string, entryPort, targetPort int) error {
	if !enabled {
		return nil
	}
	if strings.TrimSpace(entryHostID) == "" {
		return fmt.Errorf("启用组网转发时必须选择入口主机")
	}
	if entryHostID == appHostID {
		return fmt.Errorf("组网转发入口主机不能与应用部署主机相同")
	}
	if entryPort <= 0 || entryPort > 65535 {
		return fmt.Errorf("组网转发入口端口非法: %d", entryPort)
	}
	if targetPort <= 0 || targetPort > 65535 {
		return fmt.Errorf("组网转发目标端口非法: %d", targetPort)
	}
	return nil
}

// meshForwardConflict enforces one relay per (entry host, entry port): two
// apps racing the same bind would only fail inside a discarded agent log
// line, so the collision is rejected up front with a 409.
func (h *AppHandlers) meshForwardConflict(appID, entryHostID string, entryPort int) error {
	for _, a := range h.store.ListApps() {
		if a.ID == appID || !a.MeshForwardEnabled {
			continue
		}
		if a.MeshForwardHostID == entryHostID && a.MeshForwardEntryPort == entryPort {
			return fmt.Errorf("入口主机端口 %d 已被应用「%s」的组网转发占用", entryPort, a.Name)
		}
	}
	return nil
}

// validateTemplateParams runs the deploy-time template resolver against a
// throwaway copy of the app, so a bad parameter is rejected where it is typed
// instead of being persisted into a state the next deploy cannot render.
//
// Create and update both go through here: the update path already rejected bad
// values, while create stored them and only failed once the deploy ran
// ResolveTemplate, leaving an app record behind for a form that never worked.
func validateTemplateParams(base *Application, params map[string]string) error {
	probe := *base
	probe.TemplateParams = make(map[string]string, len(params))
	for k, v := range params {
		probe.TemplateParams[k] = v
	}
	if len(probe.EnvVars) > 0 {
		// ResolveTemplate writes resolved env fields into the map; copy it so
		// the stored record is never mutated by a validation pass.
		env := make(map[string]string, len(probe.EnvVars))
		for k, v := range probe.EnvVars {
			env[k] = v
		}
		probe.EnvVars = env
	}
	return ResolveTemplate(&probe)
}

func (h *AppHandlers) createApp(c *gin.Context) {
	var req createAppReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := req.validate(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if ap := strings.TrimSpace(req.AdoptComposeProject); ap != "" {
		appLookup := func(id string) bool {
			if h.store == nil {
				return false
			}
			_, ok := h.store.GetApp(id)
			return ok
		}
		if isWatchmanComposeProject(ap, appLookup) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "不能接管 Watchman 自身管理的 Compose 项目"})
			return
		}
	}
	if h.reg.Hub(req.HostID) == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "目标主机 Agent 不在线"})
		return
	}

	if req.MeshForwardEnabled {
		if h.reg.Hub(req.MeshForwardHostID) == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "组网转发入口主机 Agent 不在线"})
			return
		}
		if err := h.meshForwardConflict("", req.MeshForwardHostID, req.MeshForwardEntryPort); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
	}

	srcType := req.SourceType
	if srcType == "" {
		srcType = "git"
	}
	buildType := req.BuildType
	if buildType == "" {
		if srcType == "raw_compose" {
			buildType = "compose"
		} else {
			buildType = "dockerfile"
		}
	}
	containerName := firstNonEmpty(req.ContainerName, "watchman-app-"+strings.ReplaceAll(strings.TrimSpace(req.Name), " ", "-"))
	image := strings.TrimSpace(req.Image)

	app := &Application{
		ID:                    "app_" + randomToken(8),
		Name:                  strings.TrimSpace(req.Name),
		HostID:                req.HostID,
		SourceType:            srcType,
		RepoURL:               strings.TrimSpace(req.RepoURL),
		Branch:                firstNonEmpty(req.Branch, "main"),
		AuthVaultID:           req.AuthVaultID,
		RegistryVaultID:       strings.TrimSpace(req.RegistryVaultID),
		CIRepo:                strings.TrimSpace(req.CIRepo),
		AutoDeploy:            req.AutoDeploy,
		WatchPaths:            req.WatchPaths,
		WebhookToken:          randomToken(16),
		BuildType:             buildType,
		Dockerfile:            firstNonEmpty(req.Dockerfile, "Dockerfile"),
		BuildContext:          firstNonEmpty(req.BuildContext, "."),
		BuildTimeout:          req.BuildTimeout,
		ComposeContent:        req.ComposeContent,
		Image:                 image,
		TemplateID:            req.TemplateID,
		TemplateParams:        req.TemplateParams,
		EnvVars:               req.EnvVars,
		MeshForwardEnabled:    req.MeshForwardEnabled,
		MeshForwardHostID:     req.MeshForwardHostID,
		MeshForwardEntryPort:  req.MeshForwardEntryPort,
		MeshForwardTargetPort: req.MeshForwardTargetPort,
		Ports:                 req.Ports,
		Volumes:               req.Volumes,
		HealthcheckURL:        req.HealthcheckURL,
		ContainerName:         containerName,
		AdoptContainer:        strings.TrimSpace(req.AdoptContainer),
		AdoptComposeProject:   strings.TrimSpace(req.AdoptComposeProject),
		CreatedAt:             time.Now(),
	}

	if srcType == "template" {
		// Same resolver the deploy runs, so an invalid server_url / DERP map /
		// missing required field is a 400 here instead of a record that gets
		// created and then fails its very first deploy.
		if err := validateTemplateParams(app, app.TemplateParams); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	if err := h.store.PutApp(app); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// Creation is the first deployment: kick it off right away so a new app
	// goes from form to running container without a second click. The engine
	// returns as soon as the record is queued — the front-end already polls
	// deploy status on the detail page. A queue/engine failure must not fail
	// the create itself (the app record is valid and deploy can be retried).
	resp := gin.H{"data": app}
	if h.engine != nil {
		dep, err := h.engine.StartDeployment(app, "create", usernameOf(c))
		if err != nil {
			resp["deploy_warning"] = "应用已创建，但自动部署未能启动: " + err.Error()
		} else {
			resp["deployment"] = dep
		}
	}
	c.JSON(http.StatusOK, resp)
}

// updateAppReq is the body of PUT /apps/:id. Every mutable field is a pointer
// so an omitted key means "leave unchanged". Explicit false / "" / {} still
// clears a field; nil means untouched.
//
// host_id, source_type and container_name stay immutable here (moving an app
// to another host is a migration, not an edit).
type updateAppReq struct {
	Name                *string   `json:"name"`
	RepoURL             *string   `json:"repo_url"`
	Branch              *string   `json:"branch"`
	AuthVaultID         *string   `json:"auth_vault_id"`
	RegistryVaultID     *string   `json:"registry_vault_id"`
	CIRepo              *string   `json:"ci_repo"`
	AutoDeploy          *bool     `json:"auto_deploy"`
	WatchPaths          *[]string `json:"watch_paths"`
	LegacyWebhookNotice *bool     `json:"legacy_webhook_notice"`

	BuildType      *string `json:"build_type"`
	Dockerfile     *string `json:"dockerfile"`
	BuildContext   *string `json:"build_context"`
	BuildTimeout   *int32  `json:"build_timeout_sec"`
	ComposeContent *string `json:"compose_content"`
	Image          *string `json:"image"`

	// TemplateParams is only meaningful for source_type=template: the catalog
	// fields (server_url, DERP map, ...) render config.yaml at every deploy, so
	// editing them here plus a redeploy is how an already deployed template app
	// changes its generated config without being recreated.
	TemplateParams *map[string]string `json:"template_params"`

	EnvVars        *map[string]string `json:"env_vars"`
	Ports          *[]PortMapping     `json:"ports"`
	Volumes        *[]string          `json:"volumes"`
	HealthcheckURL *string            `json:"healthcheck_url"`

	MeshForwardEnabled    *bool   `json:"mesh_forward_enabled"`
	MeshForwardHostID     *string `json:"mesh_forward_host_id"`
	MeshForwardEntryPort  *int    `json:"mesh_forward_entry_port"`
	MeshForwardTargetPort *int    `json:"mesh_forward_target_port"`
}

func (h *AppHandlers) updateApp(c *gin.Context) {
	id := c.Param("id")
	oldApp, ok := h.store.GetApp(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	var req updateAppReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "应用名称不能为空"})
		return
	}
	if req.EnvVars != nil {
		for k, v := range *req.EnvVars {
			if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "环境变量名与值都不能为空"})
				return
			}
		}
	}
	if req.TemplateParams != nil {
		if oldApp.SourceType != "template" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "仅「应用模板」来源的应用支持修改模板参数"})
			return
		}
		// Resolve a throwaway copy so the catalog rules that run at deploy
		// (required server_url, DERP map shape) reject a bad value now instead
		// of letting the app be saved into a state its next deploy cannot render.
		if err := validateTemplateParams(oldApp, *req.TemplateParams); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if req.Image != nil {
		img := strings.TrimSpace(*req.Image)
		if img == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "镜像地址不能为空"})
			return
		}
		// Template images are derived from the catalog and Git/compose supply
		// their own build output; only a pre-built image app can retag.
		if oldApp.SourceType != "image" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "仅「镜像」来源的应用支持修改镜像地址"})
			return
		}
		*req.Image = img
	}
	if req.Ports != nil {
		for _, pm := range *req.Ports {
			if pm.Host <= 0 || pm.Host > 65535 || pm.Container <= 0 || pm.Container > 65535 {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("端口映射非法: %d:%d", pm.Host, pm.Container)})
				return
			}
		}
	}
	if req.WatchPaths != nil {
		if oldApp.SourceType != "git" && len(*req.WatchPaths) > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "监听目录仅适用于 Git 来源应用"})
			return
		}
		normalized, err := NormalizeWatchPaths(*req.WatchPaths)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		*req.WatchPaths = normalized
	}
	if req.RepoURL != nil {
		u := strings.TrimSpace(*req.RepoURL)
		if oldApp.SourceType == "git" {
			if u == "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Git 仓库地址不能为空"})
				return
			}
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				c.JSON(http.StatusBadRequest, gin.H{"error": "仅支持 http(s) Git 仓库地址"})
				return
			}
		}
		*req.RepoURL = u
	}
	if req.BuildType != nil && oldApp.SourceType == "git" {
		bt := strings.TrimSpace(*req.BuildType)
		if bt != "" && bt != "dockerfile" && bt != "compose" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "不支持的构建模式: " + bt})
			return
		}
		*req.BuildType = bt
	}
	if req.BuildContext != nil {
		if strings.TrimSpace(*req.BuildContext) == "" {
			*req.BuildContext = ""
		} else {
			ctxDir, err := repoinspect.NormalizeSubdir(*req.BuildContext)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if ctxDir == "" {
				*req.BuildContext = "."
			} else {
				*req.BuildContext = ctxDir
			}
		}
	}

	// Mesh-forward rules are validated on the EFFECTIVE config (stored values
	// with this request applied), and only when the request touches a relay
	// field — an unrelated edit must not fail because the entry host went
	// offline since the relay was configured.
	meshTouched := req.MeshForwardEnabled != nil || req.MeshForwardHostID != nil ||
		req.MeshForwardEntryPort != nil || req.MeshForwardTargetPort != nil
	effMeshEnabled := oldApp.MeshForwardEnabled
	effMeshHost := oldApp.MeshForwardHostID
	effEntryPort := oldApp.MeshForwardEntryPort
	effTargetPort := oldApp.MeshForwardTargetPort
	if req.MeshForwardEnabled != nil {
		effMeshEnabled = *req.MeshForwardEnabled
	}
	if req.MeshForwardHostID != nil {
		effMeshHost = strings.TrimSpace(*req.MeshForwardHostID)
	}
	if req.MeshForwardEntryPort != nil {
		effEntryPort = *req.MeshForwardEntryPort
	}
	if req.MeshForwardTargetPort != nil {
		effTargetPort = *req.MeshForwardTargetPort
	}
	if meshTouched {
		// host_id is immutable here, so validate against the existing app host.
		if err := validateMeshForward(oldApp.HostID, effMeshEnabled, effMeshHost, effEntryPort, effTargetPort); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if effMeshEnabled {
			if h.reg.Hub(effMeshHost) == nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "组网转发入口主机 Agent 不在线"})
				return
			}
			if err := h.meshForwardConflict(id, effMeshHost, effEntryPort); err != nil {
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
				return
			}
		}
	}

	// Tear down the old relay BEFORE the record stops pointing at it. Once
	// the coordinates are cleared, a failed cleanup leaves an orphaned
	// container that purge can no longer find — so a failed teardown
	// refuses the update (409) instead of silently orphaning the relay.
	// (The disable case counts as abandoning: the update closure below
	// clears the coordinates when enabled flips to false.)
	abandonOldRelay := meshTouched && oldApp.MeshForwardHostID != "" &&
		(!effMeshEnabled || effMeshHost != oldApp.MeshForwardHostID)
	if abandonOldRelay && h.engine != nil {
		if err := h.engine.CleanMeshForwarder(oldApp.MeshForwardHostID, id); err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": "清理旧组网转发中继容器失败，配置未变更: " + err.Error()})
			return
		}
	}

	if err := h.store.UpdateApp(id, func(a *Application) error {
		if req.Name != nil {
			a.Name = strings.TrimSpace(*req.Name)
		}
		if req.RepoURL != nil {
			a.RepoURL = strings.TrimSpace(*req.RepoURL)
		}
		if req.Branch != nil {
			a.Branch = strings.TrimSpace(*req.Branch)
		}
		if req.AuthVaultID != nil {
			a.AuthVaultID = *req.AuthVaultID
		}
		if req.RegistryVaultID != nil {
			a.RegistryVaultID = strings.TrimSpace(*req.RegistryVaultID)
		}
		if req.CIRepo != nil {
			a.CIRepo = strings.TrimSpace(*req.CIRepo)
		}
		if req.AutoDeploy != nil {
			a.AutoDeploy = *req.AutoDeploy
		}
		if req.WatchPaths != nil {
			a.WatchPaths = *req.WatchPaths
		}
		if req.LegacyWebhookNotice != nil {
			a.LegacyWebhookNotice = *req.LegacyWebhookNotice
		}
		// Explicit "" / 0 clears: the pipeline re-applies its defaults
		// (Dockerfile, "." context, 900s timeout) for empty values, so
		// storing the empty value is exactly "reset to default", not a
		// lost update.
		if req.Dockerfile != nil {
			a.Dockerfile = *req.Dockerfile
		}
		if req.BuildContext != nil {
			a.BuildContext = *req.BuildContext
		}
		if req.BuildTimeout != nil {
			a.BuildTimeout = *req.BuildTimeout
		}
		if req.EnvVars != nil {
			a.EnvVars = *req.EnvVars
		}
		if req.TemplateParams != nil {
			a.TemplateParams = *req.TemplateParams
		}
		if req.Ports != nil {
			a.Ports = *req.Ports
		}
		if req.Volumes != nil {
			a.Volumes = *req.Volumes
		}
		if req.ComposeContent != nil {
			a.ComposeContent = *req.ComposeContent
		}
		if req.Image != nil {
			a.Image = *req.Image
		}
		if req.BuildType != nil {
			a.BuildType = *req.BuildType
		}
		if req.HealthcheckURL != nil {
			a.HealthcheckURL = strings.TrimSpace(*req.HealthcheckURL)
		}
		if req.MeshForwardEnabled != nil {
			a.MeshForwardEnabled = *req.MeshForwardEnabled
		}
		if req.MeshForwardHostID != nil {
			a.MeshForwardHostID = strings.TrimSpace(*req.MeshForwardHostID)
		}
		if req.MeshForwardEntryPort != nil {
			a.MeshForwardEntryPort = *req.MeshForwardEntryPort
		}
		if req.MeshForwardTargetPort != nil {
			a.MeshForwardTargetPort = *req.MeshForwardTargetPort
		}
		if !a.MeshForwardEnabled {
			// A disabled relay keeps no coordinates: leaving them behind makes
			// the record point at a container that purge would then chase.
			a.MeshForwardHostID = ""
			a.MeshForwardEntryPort = 0
			a.MeshForwardTargetPort = 0
			a.MeshForwardTarget = ""
		}
		return nil
	}); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	app, _ := h.store.GetApp(id)
	resp := gin.H{"data": app}
	if app != nil && h.engine != nil {
		meshChanged := oldApp.MeshForwardEnabled != app.MeshForwardEnabled ||
			oldApp.MeshForwardHostID != app.MeshForwardHostID ||
			oldApp.MeshForwardEntryPort != app.MeshForwardEntryPort ||
			oldApp.MeshForwardTargetPort != app.MeshForwardTargetPort
		if meshChanged {
			// The old relay was normally already torn down before the
			// store update above; this is a second pass for the case
			// where the record changed underneath. A failure here is
			// surfaced, never silently dropped.
			if oldApp.MeshForwardHostID != "" && oldApp.MeshForwardHostID != app.MeshForwardHostID {
				if err := h.engine.CleanMeshForwarder(oldApp.MeshForwardHostID, id); err != nil {
					resp["mesh_forward_warning"] = "旧组网转发中继容器清理失败，旧中继可能仍在运行: " + err.Error()
				}
			}
			deployed := app.ContainerName != "" || app.CurrentCommit != "" || app.SourceType == "raw_compose"
			if deployed && app.MeshForwardEnabled {
				// Synchronous so the user sees the relay outcome in the
				// update response instead of a discarded goroutine error.
				target, err := h.engine.SyncMeshForwarder(app)
				switch {
				case err != nil:
					resp["mesh_forward_warning"] = "组网转发中继同步失败: " + err.Error()
				case target != "":
					resp["mesh_forward_target"] = target
				}
			}
		}
	}
	c.JSON(http.StatusOK, resp)
}

func (h *AppHandlers) deleteApp(c *gin.Context) {
	id := c.Param("id")
	purge := c.Query("purge") == "true" || c.Query("purge") == "1"
	app, ok := h.store.GetApp(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	// Deleting under a running deployment or volume op was the one write
	// path with no in-flight guard: purge would remove the old container
	// and volumes while the pipeline still swapped a -next container into
	// place (or while a restore was unpacking), orphaning the result.
	if h.engine != nil {
		if h.engine.IsRunning(id) {
			c.JSON(http.StatusConflict, gin.H{"error": "该应用有部署或迁移任务在执行，请先终止后再删除"})
			return
		}
		if h.engine.VolumeBusy(id) {
			c.JSON(http.StatusConflict, gin.H{"error": "该应用正在执行数据卷备份或恢复，请稍后再删除"})
			return
		}
	}
	var warnings []string
	if purge {
		var err error
		warnings, err = h.purgeAppResources(app)
		if err != nil {
			// A volume op that started between the VolumeBusy check above
			// and the purge's slot claim is the same 409 conflict, not a
			// 503: the agent is fine, the app is just busy.
			if errors.Is(err, errPurgeVolumeSlotBusy) {
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
				return
			}
			// Agent offline etc: refuse so resources are not silently orphaned.
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
	}
	if err := h.store.DeleteApp(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	resp := gin.H{"ok": true}
	if purge {
		resp["purged"] = true
		if len(warnings) > 0 {
			resp["warnings"] = warnings
		}
	}
	c.JSON(http.StatusOK, resp)
}

func (h *AppHandlers) listTriggerEvents(c *gin.Context) {
	id := c.Param("id")
	if _, ok := h.store.GetApp(id); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.store.ListTriggerEvents(id)})
}

// precheckMigrate reports whether a target host is ready to receive the app:
// agent reachability, Docker availability, port conflicts and volume-migration
// prerequisites. It mutates nothing, so it lives on the read group without an
// operation-audit record; every problem is advisory (a warning), not a refusal.
func (h *AppHandlers) precheckMigrate(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment engine unavailable"})
		return
	}
	var req struct {
		TargetHostID string `json:"target_host_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误"})
		return
	}
	target := strings.TrimSpace(req.TargetHostID)
	if target == "" {
		target = strings.TrimSpace(c.Query("target_host_id"))
	}
	if target == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择目标主机"})
		return
	}
	resp, err := h.engine.PrecheckMigration(app, target)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": resp})
}

// migrateApp moves an application to another host, optionally carrying its
// declared volumes through S3. The run is asynchronous (202): the caller polls
// the deployment record for progress, and the engine rolls the app back onto
// the source host if any stage fails.
func (h *AppHandlers) migrateApp(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment engine unavailable"})
		return
	}
	var req MigrateAppReq
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误"})
		return
	}
	req.TargetHostID = strings.TrimSpace(req.TargetHostID)
	if req.TargetHostID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择目标主机"})
		return
	}
	dep, err := h.engine.StartMigration(app, req, usernameOf(c))
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": dep})
}

func (h *AppHandlers) deployApp(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment engine unavailable"})
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	_ = c.ShouldBindJSON(&req)
	force := req.Force || c.Query("force") == "true" || c.Query("force") == "1"

	if force {
		h.engine.CancelDeployment(app.ID, usernameOf(c))
	}

	dep, err := h.engine.StartDeployment(app, "manual", usernameOf(c))
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": dep})
}

// upgradeApp starts an upgrade deployment: the pipeline first pulls the
// latest images for the app's source (image/template: docker pull;
// raw_compose: docker compose pull; git: fetch+build already refreshes)
// and then runs the normal rollout, so a floating tag actually moves.
// Like deployApp it returns the deployment record immediately; progress is
// polled through the deployments list. No force flag: the button is
// disabled while a deployment is in flight.
func (h *AppHandlers) upgradeApp(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment engine unavailable"})
		return
	}
	dep, err := h.engine.StartUpgrade(app, usernameOf(c))
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": dep})
}

func (h *AppHandlers) cancelDeployment(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if h.engine == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "deployment engine unavailable"})
		return
	}
	cancelled := h.engine.CancelDeployment(app.ID, usernameOf(c))
	msg := "当前没有正在执行的部署任务"
	if cancelled {
		msg = "已成功终止部署任务"
	}
	c.JSON(http.StatusOK, gin.H{
		"ok":        true,
		"cancelled": cancelled,
		"message":   msg,
	})
}

// rollbackApp re-deploys a historical version. For git-backed apps it
// re-runs the pipeline pinned to the recorded commit (checkout after fetch,
// so the rollback goes through the same audited path as a normal deploy).
// For raw_compose apps there is no git history; rollback restores the
// compose.yaml snapshot recorded on the target deployment.
func (h *AppHandlers) rollbackApp(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	depID := c.Query("deployment_id")
	if depID == "" {
		// Roll back to the previous successful deployment.
		success := h.store.ListSuccessfulDeployments(app.ID)
		if len(success) < 2 || success[0].ID == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "没有可回滚的历史版本"})
			return
		}
		depID = success[1].ID
	}
	target, ok := h.store.GetDeployment(app.ID, depID)
	if !ok || target.Status != DeploySuccess {
		c.JSON(http.StatusConflict, gin.H{"error": "目标部署记录不存在或未成功"})
		return
	}
	pinned := *app
	pinned.Branch = app.Branch
	if app.SourceType == "raw_compose" {
		if target.ComposeContent == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "该历史版本没有 Compose 内容快照，无法回滚（仅支持此次更新之后的部署）"})
			return
		}
		pinned.ComposeContent = target.ComposeContent
		dep, err := h.engine.StartRollback(&pinned, "", usernameOf(c))
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": dep})
		return
	}
	if app.SourceType == "image" {
		if target.ImageRef == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "该部署记录缺少镜像版本快照，无法回滚（建议 CI 使用不可变 Commit SHA 标签）"})
			return
		}
		pinned.Image = target.ImageRef
		dep, err := h.engine.StartRollback(&pinned, "", usernameOf(c))
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": dep})
		return
	}
	if target.CommitHash == "" {
		c.JSON(http.StatusConflict, gin.H{"error": "该部署记录缺少 Commit 信息，无法回滚"})
		return
	}
	// Check out the recorded commit after fetch: simplest reliable path is a
	// deploy whose fetch script additionally pins to the target commit.
	dep, err := h.engine.StartRollback(&pinned, target.CommitHash, usernameOf(c))
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": dep})
}

// diagnoseDeployment uses the AI engine to analyze a failed deployment log.
func (h *AppHandlers) diagnoseDeployment(c *gin.Context) {
	if h.ai == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "AI 助手未启用或未配置"})
		return
	}
	appID := c.Param("id")
	depID := c.Param("depID")
	dep, ok := h.store.GetDeployment(appID, depID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "deployment not found"})
		return
	}
	if dep.Status != DeployFailed && dep.Error == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅支持对失败的部署记录进行智能排障"})
		return
	}

	cmd := "docker build / git deploy"
	stdout := dep.BuildLog
	stderr := dep.Error
	res, err := h.ai(c.Request.Context(), cmd, stdout, stderr, dep.ExitCode)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "AI 诊断失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": res})
}

func (h *AppHandlers) stopApp(c *gin.Context) {
	h.containerAction(c, "stop")
}

func (h *AppHandlers) startApp(c *gin.Context) {
	h.containerAction(c, "start")
}

func (h *AppHandlers) restartApp(c *gin.Context) {
	h.containerAction(c, "restart")
}

func (h *AppHandlers) containerAction(c *gin.Context, op string) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	hub := h.reg.Hub(app.HostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	var (
		res         *agentpb.ExecResult
		err         error
		fallbackErr string
	)
	if isComposeApp(app) {
		if h.composeUnsupported(app) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Compose 应用暂仅支持 Linux 主机"})
			return
		}
		// Compose 应用的「已部署」信号是 CurrentCommit（finishDeploySuccess 写
		// "compose"）：ContainerName 在创建时就被派生填充，拿它兜底判断永远为真，
		// 对从未部署的应用会下发一条必然失败的 docker compose 命令。
		if app.CurrentCommit == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "应用尚未部署过"})
			return
		}
		composeFile, workDir := composeConfigPath(app)
		proj := composeProjectName(app.ID)
		var cmd string
		if workDir != "" {
			cmd = fmt.Sprintf("cd %s && docker compose -f %s -p %s %s", shellQuote(workDir), shellQuote(composeFile), shellQuote(proj), op)
		} else {
			cmd = fmt.Sprintf("docker compose -f %s -p %s %s", shellQuote(composeFile), shellQuote(proj), op)
		}
		// op=restart 走 docker compose restart：只重启正在运行的服务，已停止的
		// 服务不会被拉起（要全栈起来用 start），与 docker 语义一致。
		res, err = execOnAgent(nil, hub, "app-ctl-"+randomToken(4), cmd, 120, 0, nil)
		if err != nil {
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": err.Error()})
			return
		}
		if res.GetExitCode() != 0 {
			// 配置漂移（compose 文件被删/路径不对/解析失败）时按项目 label 回退，
			// 避免整栈操作直接卡在配置文件上。
			fallback := fmt.Sprintf(
				`CIDS=$(docker ps -a --filter %s -q); if [ -n "$CIDS" ]; then docker %s $CIDS; else echo 'no containers found' >&2; exit 1; fi`,
				shellQuote("label=com.docker.compose.project="+proj), op,
			)
			fres, ferr := execOnAgent(nil, hub, "app-ctl-fb-"+randomToken(4), fallback, 60, 0, nil)
			switch {
			case ferr != nil:
				fallbackErr = "回退执行失败: " + ferr.Error()
			case fres.GetExitCode() != 0:
				fallbackErr = fmt.Sprintf("回退执行失败(exit %d): %s", fres.GetExitCode(), strings.TrimSpace(string(fres.GetStderr())))
			default:
				res = fres
			}
		}
	} else {
		container := app.ContainerName
		if container == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "应用尚未部署过"})
			return
		}
		res, err = execOnAgent(nil, hub, "app-ctl-"+randomToken(4), "docker "+op+" "+shellQuote(container), 60, 0, nil)
		if err != nil {
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": err.Error()})
			return
		}
	}
	resp := gin.H{"ok": res.GetExitCode() == 0, "output": string(res.GetStdout())}
	// stderr 一并回传：命令失败时真正的原因几乎都在 stderr，只给 stdout 会让
	// 前端只能弹一句「操作失败」。
	var stderrParts []string
	if s := strings.TrimSpace(string(res.GetStderr())); s != "" {
		stderrParts = append(stderrParts, s)
	}
	if fallbackErr != "" {
		stderrParts = append(stderrParts, fallbackErr)
	}
	if len(stderrParts) > 0 {
		resp["stderr"] = strings.Join(stderrParts, "\n")
	}
	if app.MeshForwardEnabled && app.MeshForwardHostID != "" {
		fwdHub := h.reg.Hub(app.MeshForwardHostID)
		if fwdHub == nil {
			resp["relay_warning"] = "组网转发入口主机离线，中继容器未同步操作"
		} else {
			fwdContainer := "watchman-fwd-" + app.ID
			fres, ferr := execOnAgent(nil, fwdHub, "fwd-ctl-"+randomToken(4), "docker "+op+" "+shellQuote(fwdContainer), 30, 0, nil)
			switch {
			case ferr != nil:
				resp["relay_warning"] = "中继容器 " + op + " 失败: " + ferr.Error()
			case fres.GetExitCode() != 0:
				resp["relay_warning"] = fmt.Sprintf("中继容器 %s 失败(exit %d): %s", op, fres.GetExitCode(), strings.TrimSpace(string(fres.GetStderr())))
			}
		}
	}
	c.JSON(http.StatusOK, resp)
}

func (h *AppHandlers) listDeployments(c *gin.Context) {
	offset := intQuery(c, "offset", 0)
	pageSize := intQuery(c, "page_size", 20)
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	list, total := h.store.ListDeployments(c.Param("id"), offset, pageSize)
	if list == nil {
		list = []*Deployment{}
	}
	// 列表只带元信息：BuildLog 单条上限 64KB，20 条就是兆级 payload，
	// 而部署进行中前端每 2 秒轮询一次列表，带上日志会把轮询变成流量灾难。
	// 日志正文由 GET /deployments/:depID 单独取。
	for _, d := range list {
		d.BuildLog = ""
	}
	c.JSON(http.StatusOK, gin.H{"data": list, "total": total, "offset": offset, "page_size": pageSize})
}

func (h *AppHandlers) getDeployment(c *gin.Context) {
	dep, ok := h.store.GetDeployment(c.Param("id"), c.Param("depID"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "deployment not found"})
		return
	}
	// 构建中的记录只在管线结束时才把整段日志写到记录上；这里叠加运行中
	// 缓冲，前端轮询同一个接口就能看到实时输出（任务结束后缓冲移除，
	// 以记录里的终态日志为准）。
	if h.engine != nil {
		if live, ok := h.engine.LiveLog(dep.ID); ok && len(live) > len(dep.BuildLog) {
			dep.BuildLog = live
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": dep})
}

// composeUnsupported reports whether Compose control/status cannot run on the
// app's host. Compose apps are Linux-only (deploy paths hardcode /var/lib and
// POSIX shell); the status probe and label fallback are POSIX scripts, which the
// Windows agent would run under PowerShell and fail — surfacing that as
// "missing" would be a lie.
func (h *AppHandlers) composeUnsupported(app *Application) bool {
	return h.engine != nil && h.engine.hostIsWindows(app.HostID)
}

// parseComposeStatusOutput aggregates multi-container `docker inspect`
// (`{{.State.Status}}|{{.State.StartedAt}}|{{oneoff}}`) lines for a Compose project.
func parseComposeStatusOutput(stdout string) (state, startedAt string) {
	var (
		total            int
		running          int
		restarting       int
		paused           int
		dead             int
		exited           int
		created          int
		firstState       string
		runningStartedAt string
		anyStartedAt     string
	)
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || line == "missing" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		st := strings.TrimSpace(parts[0])
		if st == "" || st == "missing" {
			continue
		}
		// `docker compose run` 的一次性容器同样挂在项目 label 下，但跑完就退出；
		// 计入聚合会让整栈状态永远停在 "degraded"。
		if len(parts) > 2 && strings.TrimSpace(parts[2]) == "True" {
			continue
		}
		var started string
		if len(parts) > 1 {
			started = strings.TrimSpace(parts[1])
			if started == "0001-01-01T00:00:00Z" {
				started = ""
			}
		}
		total++
		if firstState == "" {
			firstState = st
		}
		if anyStartedAt == "" && started != "" {
			anyStartedAt = started
		}
		switch st {
		case "running":
			running++
			if started != "" && (runningStartedAt == "" || started < runningStartedAt) {
				runningStartedAt = started
			}
		case "restarting":
			restarting++
		case "paused":
			paused++
		case "dead":
			dead++
		case "exited":
			exited++
		case "created":
			created++
		}
	}
	if total == 0 {
		return "missing", ""
	}
	switch {
	case running == total:
		return "running", runningStartedAt
	case running > 0 && restarting > 0:
		return "restarting", runningStartedAt
	case running > 0:
		return "degraded", runningStartedAt
	case restarting > 0:
		return "restarting", anyStartedAt
	case paused > 0:
		return "paused", anyStartedAt
	case dead > 0:
		return "dead", anyStartedAt
	case exited > 0:
		return "exited", anyStartedAt
	case created > 0:
		return "created", anyStartedAt
	default:
		return firstState, anyStartedAt
	}
}

// appStatus returns the live container state of the app on its host.
func (h *AppHandlers) appStatus(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.appStatusOf(app)})
}

// appStatuses returns the live state of every app in one response. The list
// page polls statuses on a timer; one request per row meant N serial agent
// round trips (and overlapping timers when the list is long), so the fan-out
// happens here with a small concurrency window instead.
func (h *AppHandlers) appStatuses(c *gin.Context) {
	apps := h.store.ListApps()
	statuses := make([]gin.H, len(apps))
	const maxParallel = 8
	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for i, app := range apps {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, app *Application) {
			defer wg.Done()
			defer func() { <-sem }()
			statuses[i] = h.appStatusOf(app)
		}(i, app)
	}
	wg.Wait()
	c.JSON(http.StatusOK, gin.H{"data": statuses})
}

// appStatusOf probes one app's container state. It is shared by the single-app
// endpoint (detail page) and the batch endpoint (list page), so both surfaces
// report identical fields.
func (h *AppHandlers) appStatusOf(app *Application) gin.H {
	resp := gin.H{
		"app_id":         app.ID,
		"deploying":      h.engine.IsRunning(app.ID),
		"current_commit": app.CurrentCommit,
	}
	hub := h.reg.Hub(app.HostID)
	if hub == nil {
		resp["agent_online"] = false
		resp["state"] = "unknown"
		return resp
	}
	resp["agent_online"] = true
	if isComposeApp(app) {
		if h.composeUnsupported(app) {
			resp["state"] = "unknown"
			resp["unsupported"] = "Compose 应用暂仅支持 Linux 主机"
			return resp
		}
		proj := composeProjectName(app.ID)
		// 第三列取 oneoff 标签，交回 parseComposeStatusOutput 剔除 compose run
		// 的一次性容器（标签缺失时 index 输出 <no value>，按非一次性处理）。
		cmd := fmt.Sprintf(
			`CIDS=$(docker ps -a --filter %s -q 2>/dev/null); if [ -z "$CIDS" ]; then echo 'missing'; else docker inspect --format '{{.State.Status}}|{{.State.StartedAt}}|{{index .Config.Labels "com.docker.compose.oneoff"}}' $CIDS 2>/dev/null || echo 'missing'; fi`,
			shellQuote("label=com.docker.compose.project="+proj),
		)
		res, err := execOnAgent(nil, hub, "app-stat-"+randomToken(4), cmd, 20, 0, nil)
		if err != nil {
			resp["state"] = "unknown"
			return resp
		}
		state, startedAt := parseComposeStatusOutput(string(res.GetStdout()))
		if state == "missing" && app.CurrentCommit == "" {
			state = "undeployed"
		}
		resp["state"] = state
		if startedAt != "" {
			resp["started_at"] = startedAt
		}
		return resp
	}
	container := app.ContainerName
	if container == "" {
		resp["state"] = "undeployed"
		return resp
	}
	// 单容器的状态探测同样被执行端 shell 决定：POSIX 下 `2>/dev/null || echo`
	// 是合法写法，交给 Windows 的 PowerShell 会被解析错，stdout 里落进 shell
	// 自己的输出（曾把 PowerShell 版权 banner 当成 state 显示在列表状态列），
	// 所以 Windows 主机单独用 PowerShell 语法探测。
	cmd := fmt.Sprintf("docker inspect --format '{{.State.Status}}|{{.State.StartedAt}}' %s 2>/dev/null || echo 'missing'", shellQuote(container))
	if h.composeUnsupported(app) {
		// PowerShell 里 `$LASTEXITCODE` 会留在非零值上成为整个脚本的退出码，
		// 容器不存在时会被 agent 当成执行失败（原本只想打印 missing），故显式
		// `exit 0`；`2>$null` 吞掉 docker 的 "no such object" 噪声。
		cmd = fmt.Sprintf(`$out = docker inspect --format "{{.State.Status}}|{{.State.StartedAt}}" '%s' 2>$null; if ($LASTEXITCODE -eq 0) { $out } else { "missing" }; exit 0`,
			strings.ReplaceAll(container, "'", "''"))
	}
	res, err := execOnAgent(nil, hub, "app-stat-"+randomToken(4), cmd, 20, 0, nil)
	if err != nil {
		resp["state"] = "unknown"
		return resp
	}
	state, startedAt := parseContainerStatusOutput(string(res.GetStdout()))
	if state == "" {
		// 探测脚本出错时 stdout 可能是别的文本（旧版 Windows agent 的
		// PowerShell banner 之类），宁可回 unknown 也不把噪声写进状态列。
		resp["state"] = "unknown"
		return resp
	}
	resp["state"] = state
	if startedAt != "" {
		resp["started_at"] = startedAt
	}
	return resp
}

// parseContainerStatusOutput 逐行找 docker 自报的容器状态：正常输出只有
// 一行 `status|StartedAt`，但 Windows 上 shell 可能额外输出 banner/提示符，
// 取最后一行合法状态即可（找不到返回空串）。
func parseContainerStatusOutput(stdout string) (state, startedAt string) {
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "|")
		if len(fields) > 0 && knownContainerState(fields[0]) {
			state = strings.TrimSpace(fields[0])
			if len(fields) > 1 {
				startedAt = strings.TrimSpace(fields[1])
			}
		}
	}
	return state, startedAt
}

// knownContainerState 判定探测输出是否为 docker 的容器状态值（外加本项目
// 合成的 missing/undeployed），用于挡住 shell 噪声被当成状态展示。
func knownContainerState(s string) bool {
	switch strings.TrimSpace(s) {
	case "created", "running", "restarting", "removing", "paused", "exited", "dead", "missing", "undeployed":
		return true
	}
	return false
}

func usernameOf(c *gin.Context) string {
	if v, ok := c.Get("username"); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func intQuery(c *gin.Context, name string, def int) int {
	raw := c.Query(name)
	if raw == "" {
		return def
	}
	n := 0
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return def
		}
		n = n*10 + int(ch-'0')
		if n > 1_000_000 {
			return def
		}
	}
	return n
}
