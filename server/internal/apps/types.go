package apps

import "time"

// Application is a managed, stateful application entity (Dokploy-style
// "link Git to application"). It aggregates the target host, the container
// runtime config, the Git source driving continuous deploys, the reverse
// proxy binding and (later) the backup policy into one lifecycle object.
type Application struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	HostID string `json:"host_id"`
	// SourceType: "git" (build from a linked Git repo) | "image" (pre-built
	// image) | "template" (built-in one-click catalog app) | "raw_compose"
	// (multi-service stack via raw YAML).
	SourceType string `json:"source_type"`

	// Template configuration (SourceType == "template").
	TemplateID     string            `json:"template_id,omitempty"`
	TemplateParams map[string]string `json:"template_params,omitempty"`

	// Git link configuration (SourceType == "git").
	RepoURL     string `json:"repo_url,omitempty"`
	Branch      string `json:"branch,omitempty"`
	AuthVaultID string `json:"auth_vault_id,omitempty"` // vault credential: git token / deploy key
	AutoDeploy  bool   `json:"auto_deploy"`
	// WatchPaths limits push-triggered auto-deploy to changes under these
	// repo-relative directory prefixes (or exact file paths). Empty watches
	// everything (the pre-existing behavior). Only the GitHub App and
	// per-repo webhook push paths consult it; manual deploy/upgrade always
	// run. A push whose delivery carries no file list deploys as before
	// (fail-open) instead of being judged by an incomplete list.
	WatchPaths          []string `json:"watch_paths,omitempty"`
	WebhookToken        string   `json:"webhook_token,omitempty"` // secret path segment for /apps/webhook/:token
	LegacyWebhookNotice bool     `json:"legacy_webhook_notice,omitempty"`
	// Compat-only read fields for pre-App PAT apps; cleared on load into
	// LegacyWebhookNotice so they never persist forward.
	WebhookAutoManaged bool   `json:"webhook_auto_managed,omitempty"`
	GitHubHookID       int64  `json:"github_hook_id,omitempty"`
	WebhookError       string `json:"webhook_error,omitempty"`

	// Build configuration.
	BuildType      string `json:"build_type,omitempty"`    // "dockerfile" | "compose"
	Dockerfile     string `json:"dockerfile,omitempty"`    // relative path, default "Dockerfile"
	BuildContext   string `json:"build_context,omitempty"` // relative dir, default "."
	BuildTimeout   int32  `json:"build_timeout_sec,omitempty"`
	ComposeContent string `json:"compose_content,omitempty"` // raw compose.yaml for source_type == "raw_compose"

	// Runtime configuration.
	Image           string `json:"image,omitempty"`             // resolved image for source_type=image / after build
	RegistryVaultID string `json:"registry_vault_id,omitempty"` // vault credential for private container registries
	CIRepo          string `json:"ci_repo,omitempty"`           // optional linked GitHub repo for GitHub Actions workflow generation
	// Command is the container command appended after the image at deploy
	// time. It is resolved from the template by ResolveTemplate and never
	// persisted: the template catalog is the only source (e.g. Headscale's
	// image ships Entrypoint /ko-app/headscale with no default Cmd, so a
	// bare `docker run` would exit printing usage).
	Command        []string          `json:"-"`
	EnvVars        map[string]string `json:"env_vars,omitempty"` // supports "{{ vault:<id>:<key> }}" references
	Ports          []PortMapping     `json:"ports,omitempty"`
	Volumes        []string          `json:"volumes,omitempty"`         // "host:container" docker -v specs
	HealthcheckURL string            `json:"healthcheck_url,omitempty"` // e.g. "http://127.0.0.1:8080/healthz"
	ContainerName  string            `json:"container_name,omitempty"`
	// Takeover tracking: non-empty only when adopted from an unmanaged host
	// container or external Compose stack. Honored exclusively before the
	// first successful deployment (LastDeployAt.IsZero()).
	AdoptContainer      string `json:"adopt_container,omitempty"`
	AdoptComposeProject string `json:"adopt_compose_project,omitempty"`

	// Mesh Forwarding (TCP Relay via an entry host).
	// When enabled, an alpine/socat relay container runs on MeshForwardHostID,
	// listening on MeshForwardEntryPort and forwarding to MeshForwardTarget
	// (resolved from MeshForwardTargetPort on the app host).
	MeshForwardEnabled    bool   `json:"mesh_forward_enabled"`
	MeshForwardHostID     string `json:"mesh_forward_host_id,omitempty"`     // Entry host ID
	MeshForwardEntryPort  int    `json:"mesh_forward_entry_port,omitempty"`  // Port on entry host
	MeshForwardTargetPort int    `json:"mesh_forward_target_port,omitempty"` // Target port on app host
	MeshForwardTarget     string `json:"mesh_forward_target,omitempty"`      // Resolved host:port target

	// Reverse proxy binding.
	// Domain is a LEGACY field: it only exists so json.Unmarshal can capture
	// old apps.json records; loadApps migrates it into ProxyDomains (with an
	// empty CertID = legacy entry) and clears it. New code must never read or
	// write it.
	Domain string `json:"domain,omitempty"`
	// ProxyDomains lists every bound hostname with the certificate that
	// serves it. An empty CertID is a supported state, not a broken record: the
	// domain is served over plain HTTP (https=false, or HTTPS still waiting for
	// the background issuance). Missing certs never fail a bind — the binding
	// lands over HTTP and proxy_pending upgrades it to :443 once the certificate
	// arrives.
	ProxyDomains       []DomainBinding `json:"proxy_domains,omitempty"`
	ProxyMode          string          `json:"proxy_mode,omitempty"`            // "local" | "gateway"
	ProxyGatewayHostID string          `json:"proxy_gateway_host_id,omitempty"` // gateway node host id
	ProxyUpstream      string          `json:"proxy_upstream,omitempty"`        // e.g. "127.0.0.1:8080" or mesh IP
	// ProxyUpstreamManual records that ProxyUpstream was supplied by the
	// operator at bind time (req.Upstream non-empty) rather than computed
	// by defaultUpstream. SyncProxyForHost's gateway branch honors it by
	// keeping the stored value verbatim across migrations; without it the
	// old-host heuristic could recompute away a manual value that happens
	// to collide with the old host + first published port, or preserve a
	// computed value whose host IP has since drifted. Legacy records
	// (false) keep the heuristic. Cleared on unbind with the rest of the
	// binding.
	ProxyUpstreamManual bool `json:"proxy_upstream_manual,omitempty"`
	// ProxyWebSocket persists the bind-time WebSocket choice (Upgrade /
	// Connection headers + 300s read timeout). It must survive migrations:
	// SyncProxyForHost used to hardcode websocket=true, silently flipping
	// apps whose websocket support was off. It is a pointer on purpose:
	// nil means "no choice recorded" (legacy records, and binds from
	// callers that do not send the field, e.g. the create page), which
	// renders exactly like the pre-change behavior — Upgrade headers on.
	// Only an explicit false turns them off. A plain bool could not tell
	// "legacy, always-on" apart from "explicitly off", and migrations
	// would have silently dropped Upgrade headers from legacy apps.
	ProxyWebSocket *bool `json:"proxy_websocket,omitempty"`

	// ProxyPending records a binding request whose certificates are not
	// available yet and are being issued in the background (async bind). The
	// requested binding is already live over plain HTTP; this field only carries
	// the intent to upgrade it to :443. The reconciler replays the whole request
	// in one atomic push once every domain is covered and clears the field. A
	// failed issuance leaves the intent here with status=failed and its reason,
	// so the UI can offer a retry without re-typing the form — and without
	// accumulating certificate rows (the center row is keyed by the domain set).
	ProxyPending *ProxyPending `json:"proxy_pending,omitempty"`

	// Runtime state.
	CurrentCommit string    `json:"current_commit,omitempty"`
	LastDeployAt  time.Time `json:"last_deploy_at,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	// UpdatedAt advances on every persisted mutation (config edit, deploy
	// result, proxy bind/unbind, mesh forward sync). Store.UpdateApp is the
	// single write point, so no call site can forget it.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// PortMapping is one published container port.
type PortMapping struct {
	Host      int `json:"host"`
	Container int `json:"container"`
	// BindScope: "public" (binds to 0.0.0.0) | "mesh" (binds to Tailscale IP).
	// Empty string defaults to "public".
	BindScope string `json:"bind_scope,omitempty"`
}

// ProxyPending statuses.
const (
	ProxyPendingIssuing = "issuing" // 证书后台签发中（或待重试的签发任务）
	ProxyPendingFailed  = "failed"  // 最近一次签发/落地失败，等待人工重试
)

// ProxyPending is a domain-binding intent whose missing certificates are
// being issued in the background. It stores the complete requested binding
// set (not just the missing domains) so completion applies the request as one
// full-replace bind — a partial bind could leave the site in a state the user
// never asked for. Domains keep their explicit CertID override when the user
// chose one; empty CertID is resolved automatically at completion time.
type ProxyPending struct {
	Domains       []DomainBinding `json:"domains"`
	Mode          string          `json:"mode"`
	GatewayHostID string          `json:"gateway_host_id,omitempty"`
	Upstream      string          `json:"upstream,omitempty"`
	WebSocket     *bool           `json:"websocket,omitempty"`
	AccountID     string          `json:"account_id,omitempty"`
	Challenge     string          `json:"challenge,omitempty"`
	MergeCertID   string          `json:"merge_cert_id,omitempty"`
	SeparateCerts bool            `json:"separate_certs,omitempty"`
	TaskID        string          `json:"task_id,omitempty"`
	TaskIDs       []string        `json:"task_ids,omitempty"`
	Status        string          `json:"status"`
	Error         string          `json:"error,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at,omitempty"`
	ServingHostID string          `json:"serving_host_id,omitempty"`
}

func (p *ProxyPending) allTaskIDs() []string {
	if p == nil {
		return nil
	}
	if len(p.TaskIDs) > 0 {
		return p.TaskIDs
	}
	if p.TaskID != "" {
		return []string{p.TaskID}
	}
	return nil
}

// DomainBinding is one bound hostname plus the certificate that serves it.
// CertID always holds the concrete certificate in use: when the caller leaves
// cert_id empty (auto), the server resolves the best usable covering cert and
// materializes its ID here at save time — there is no dynamic SNI at request
// time, so renewal re-push / delete guard keep working off the stored ID.
// Auto records that the ID was picked by the server; the UI shows such rows as
// "自动匹配" and re-resolves on the next save instead of pinning the old cert.
type DomainBinding struct {
	Domain string `json:"domain"`
	// CertID is the concrete certificate serving this domain. Empty means the
	// domain is served over plain HTTP only (no certificate needed): either
	// https=false, or HTTPS was requested but no usable certificate exists yet
	// (the binding is already live on :80 and gets upgraded when the
	// background issuance lands).
	CertID string `json:"cert_id"`
	Auto   bool   `json:"auto,omitempty"`
	// HTTPS controls whether the domain is served over TLS. nil keeps the
	// historical default: use a certificate when one is available, otherwise
	// plain HTTP. false explicitly disables HTTPS for this domain — no cert is
	// matched or issued. true asks for HTTPS; a missing certificate is issued
	// in the background and the domain is served over HTTP until it lands.
	HTTPS *bool `json:"https,omitempty"`
	// ForceHTTPS, when true, makes the port-80 vhost 301-redirect to
	// HTTPS. False (the default) serves the app directly over plain
	// HTTP on :80 — the redirect is opt-in, never assumed. Ignored while the
	// domain has no certificate (there is no HTTPS endpoint to redirect to yet).
	ForceHTTPS bool `json:"force_https,omitempty"`
}

// Deployment statuses.
const (
	DeployQueued    = "queued"
	DeployBuilding  = "building"
	DeployDeploying = "deploying"
	DeploySuccess   = "success"
	DeployFailed    = "failed"
	// DeployCancelled marks a run aborted by an operator via the cancel
	// endpoint: distinct from DeployFailed (a pipeline error) so the UI and
	// alerts can tell "the user stopped it" from "the build broke".
	DeployCancelled = "cancelled"
)

// TriggerUpgrade marks a deployment started by POST /apps/:id/upgrade: the
// pipeline pulls the latest images before the normal rollout (see
// runWithPin). Git apps carry no pull step — fetch+build already refreshes
// them — so for git an upgrade run is a redeploy with this trigger.
const (
	TriggerUpgrade = "upgrade"
	TriggerCI      = "ci"
)

// Deployment records one build+rollout attempt of an application.
type Deployment struct {
	ID            string    `json:"id"`
	AppID         string    `json:"app_id"`
	CommitHash    string    `json:"commit_hash,omitempty"`
	CommitMessage string    `json:"commit_message,omitempty"`
	ImageRef      string    `json:"image_ref,omitempty"`
	Trigger       string    `json:"trigger"` // "create" | "webhook" | "github-app" | "ci" | "manual" | "rollback" | "migrate" | "upgrade"
	Status        string    `json:"status"`
	StartedBy     string    `json:"started_by,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at,omitempty"`
	DurationMS    int64     `json:"duration_ms,omitempty"`
	ExitCode      int32     `json:"exit_code,omitempty"`
	Error         string    `json:"error,omitempty"`
	// BuildLog holds the captured stdout/stderr of the build+rollout steps,
	// trimmed to a sane bound so the JSONL history stays readable.
	BuildLog string `json:"build_log,omitempty"`
	// ComposeContent snapshots the raw compose.yaml for source_type ==
	// "raw_compose" deployments, so rollback can restore exactly this
	// version. Older records predate the snapshot and cannot be rolled back.
	ComposeContent string `json:"compose_content,omitempty"`
	// CancelledBy records the username that aborted this run (only set when
	// Status == DeployCancelled).
	CancelledBy string `json:"cancelled_by,omitempty"`
}

// Trigger event outcomes recorded for push / CI deliveries.
const (
	TriggerTriggered = "triggered"
	TriggerSkipped   = "skipped"
	TriggerRejected  = "rejected"
)

// TriggerEvent records one incoming Git push or CI webhook evaluation for an
// application so operators can diagnose skipped or rejected deliveries.
type TriggerEvent struct {
	ID           string    `json:"id"`
	AppID        string    `json:"app_id"`
	Source       string    `json:"source"` // "github-app" | "webhook" | "ci"
	DeliveryID   string    `json:"delivery_id,omitempty"`
	Ref          string    `json:"ref,omitempty"`
	Commit       string    `json:"commit,omitempty"`
	Actor        string    `json:"actor,omitempty"`
	Outcome      string    `json:"outcome"` // "triggered" | "skipped" | "rejected"
	Reason       string    `json:"reason,omitempty"`
	DeploymentID string    `json:"deployment_id,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// MigrateAppReq is the payload of POST /apps/:id/migrate.
type MigrateAppReq struct {
	TargetHostID   string `json:"target_host_id"`
	MigrateVolumes bool   `json:"migrate_volumes"`
	CleanSource    bool   `json:"clean_source"`
}

// MigratePrecheckResp reports target-host readiness for a migration. It is
// advisory: problems surface as warnings so the operator can still decide.
type MigratePrecheckResp struct {
	TargetHostID  string   `json:"target_host_id"`
	AgentOnline   bool     `json:"agent_online"`
	DockerRunning bool     `json:"docker_running"`
	VolumeCount   int      `json:"volume_count"`
	S3Ready       bool     `json:"s3_ready"`
	S3Bucket      string   `json:"s3_bucket,omitempty"`
	PortConflicts []int    `json:"port_conflicts,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}
