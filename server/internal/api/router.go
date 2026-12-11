// Package api implements the control server's REST API.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"watchman/internal/binval"
	"watchman/internal/version"
	"watchman/proto/agentpb"
	"watchman/server/internal/ai"
	"watchman/server/internal/alert"
	"watchman/server/internal/apps"
	"watchman/server/internal/audit"
	"watchman/server/internal/auth"
	"watchman/server/internal/backup"
	"watchman/server/internal/cert"
	"watchman/server/internal/commands"
	"watchman/server/internal/githubapp"
	"watchman/server/internal/groups"
	"watchman/server/internal/install"
	"watchman/server/internal/metrics"
	"watchman/server/internal/network"
	"watchman/server/internal/panelsec"
	"watchman/server/internal/policy"
	"watchman/server/internal/registry"
	"watchman/server/internal/release"
	"watchman/server/internal/repoinspect"
	"watchman/server/internal/rpc"
	"watchman/server/internal/scan"
	"watchman/server/internal/secentry"
	"watchman/server/internal/session"
	"watchman/server/internal/settings"
	"watchman/server/internal/snapshots"
	"watchman/server/internal/vault"
	"watchman/server/internal/ws"
	"watchman/server/web"

	"github.com/gin-gonic/gin"
)

// CurrentAgentVersion is the fallback agent target version, used only when
// no release manifest is deployed (dev builds). In production install.sh
// deploys /opt/watchman/manifest.json and api.SetAgentRelease makes the
// manifest the source of truth — see agentTargetVersion in release.go.
// It comes from the linker (see internal/version) so releasing a new agent
// only requires rebuilding with -ldflags, never editing a hardcoded string.
var CurrentAgentVersion = version.Get()

// HostDTO is the public representation of a managed host.
type HostDTO struct {
	ID         string   `json:"id"`
	Hostname   string   `json:"hostname"`
	OS         string   `json:"os"`
	Arch       string   `json:"arch"`
	Distro     string   `json:"distro"`
	Version    string   `json:"agent_version"`
	Status     string   `json:"status"`
	LastSeen   string   `json:"last_seen"`
	Registered string   `json:"registered"`
	Groups     []string `json:"groups"`
	Tags       []string `json:"tags"`
	Uptime     int64    `json:"uptime"`
	CPUCores   int32    `json:"cpu_cores"`
	MemTotal   int64    `json:"mem_total"`
	InternalIP string   `json:"internal_ip"`
	PublicIP   string   `json:"public_ip"`
	// IPv6Addrs lists every usable IPv6 address (global unicast first, then
	// ULA). Omitted for hosts without IPv6 and for old agents.
	IPv6Addrs []string `json:"ipv6_addrs,omitempty"`
	Location  string   `json:"location"`
	// Control-plane address this agent last reported dialing, and the
	// redirect target it last reported failing to reach (migration
	// visibility; empty for old agents that never reported them).
	ServerAddr           string `json:"server_addr,omitempty"`
	RedirectFailedTarget string `json:"redirect_failed_target,omitempty"`
	// Optional billing & traffic quota configurations
	Price           float64           `json:"price,omitempty"`
	Currency        string            `json:"currency,omitempty"`
	BillingCycle    string            `json:"billing_cycle,omitempty"`
	ExpiresAt       string            `json:"expires_at,omitempty"`
	AutoRenewal     bool              `json:"auto_renewal,omitempty"`
	TrafficLimitGB  float64           `json:"traffic_limit_gb,omitempty"`
	TrafficCalcType string            `json:"traffic_calc_type,omitempty"`
	TrafficResetDay int               `json:"traffic_reset_day,omitempty"`
	RenewalURL      string            `json:"renewal_url,omitempty"`
	ProbeEnabled    bool              `json:"probe_enabled"`
	ProbeTargets    map[string]string `json:"probe_targets,omitempty"`
	Notes           string            `json:"notes,omitempty"`
	// Extended live metrics (from the agent's latest sample).
	CpuModel  string  `json:"cpu_model,omitempty"`
	Load1     float64 `json:"load1"`
	SwapUsage float64 `json:"swap_usage"`
	MonthRx   int64   `json:"month_rx"`
	MonthTx   int64   `json:"month_tx"`
	// In-progress upgrade tracking (survives page refreshes until reconnected or timeout).
	Upgrading          bool   `json:"upgrading"`
	UpgradeStage       string `json:"upgrade_stage,omitempty"`
	UpgradeTarget      string `json:"upgrade_target,omitempty"`
	UpgradeError       string `json:"upgrade_error,omitempty"`
	AgentLatestVersion string `json:"agent_latest_version,omitempty"`
	AgentOutdated      bool   `json:"agent_outdated"`
}

// Router builds the gin engine with all routes mounted under /api/v1.
// authStore may be nil for a degraded (token-less) mode used only in tests;
// in production it is always provided. sessStore tracks terminal sessions
// for audit (may be nil to disable auditing). auditStore records the unified
// operational audit trail (may be nil to disable). commandStore backs the
// saved-command library, groupStore backs host grouping + per-group user
// authorization, prefsStore backs per-user terminal preferences and
// backupStore backs control-plane backup/restore; all may be nil to disable
// those features.
func Router(reg *rpc.Registry, log *slog.Logger, authStore *auth.Store, sessStore *session.Store, alertStore *alert.Store, vaultStore *vault.Store, aiAssistant *ai.Assistant, metricsStore *metrics.Store, scanStore *scan.Store, policyStore *policy.Store, auditStore *audit.Store, commandStore *commands.Store, groupStore *groups.Store, settingsStore *settings.Store, backupStore *backup.Store, networkStore *network.Store, appStore *apps.Store, appEngine *apps.Engine, certHub *cert.Hub, snapshotStore *snapshots.Store, snapshotEngine *snapshots.Engine, githubAppStore *githubapp.Store, ghProvider *githubapp.TokenProvider, alertMon *alert.Monitor, opGRPCAddr string) *gin.Engine {
	if log == nil {
		log = slog.Default()
	}
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// Do not trust X-Forwarded-For from arbitrary peers: ClientIP() would
	// otherwise be attacker-controllable, defeating per-IP brute-force limits.
	_ = r.SetTrustedProxies(nil)
	r.Use(gin.Recovery(), requestLogger(log))

	// ACME HTTP-01 challenge answering (infrastructure path). While an
	// issuance is in flight, GET /.well-known/acme-challenge/<token> is
	// answered from the cert hub's shared registry by the panel's own HTTP
	// stack on its primary port: the panel never listens on :80 (the
	// application reverse proxy owns it), so the CA's fetch is routed here
	// by the issuance flow's temporary :80 listener when that port is free,
	// or by a serving-host forward vhost that proxies the challenge back to
	// the panel. The middleware runs ahead of the security guards on purpose —
	// the CA's fetch is always plain HTTP and carries whatever Host the
	// validated identifier resolves to (an IP literal for IP certificates),
	// so it must not be domain-gated, HTTPS-redirected or hidden behind the
	// secure entry. Read-only and stateless, exempt from the operation audit
	// (§7, same example as agent enroll / webhooks). Requests that match no
	// active challenge fall through to the normal panel handling.
	r.Use(func(c *gin.Context) {
		if cert.ServeSharedHTTP01(c.Writer, c.Request) {
			c.Abort()
			return
		}
		c.Next()
	})

	// Secure entry (安全入口): once enabled in system settings, the panel can
	// only be logged in through the secret entry URL. The guard 404s direct
	// page/API access without a valid JWT or entry cookie; agent
	// install/enroll, webhooks and share links stay exempt.
	// NOTE: r.Use must come before any group/route registration, otherwise
	// gin silently drops the middleware for the earlier routes.
	var jwtKey []byte
	if authStore != nil {
		jwtKey = authStore.SigningKey()
	}
	entryGuard := secentry.NewGuard(settingsStore, authStore, jwtKey, log)
	r.Use(entryGuard.Middleware())

	// Panel security: strict domain access check and force HTTPS redirection.
	panelCertProvider := panelsec.NewCertProvider(settingsStore, certHub, nil, log)
	panelGuard := panelsec.NewGuard(settingsStore, log)
	panelGuard.SetCertStateCheck(panelCertProvider.CertState)
	r.Use(panelGuard.HTTPSMiddleware(), panelGuard.DomainMiddleware())

	v1 := r.Group("/api/v1")
	entryGuard.RegisterRoutes(v1)
	h := &handlers{
		reg: reg, log: log, sess: sessStore, auth: authStore, metrics: metricsStore,
		policy: policyStore, audit: auditStore, groups: groupStore, settings: settingsStore,
		certHub: certHub, panelCert: panelsec.NewPanelCertIssuer(settingsStore, certHub, log),
		panelCertProvider: panelCertProvider, alertMon: alertMon, opGRPCAddr: opGRPCAddr,
		alertStore: alertStore, ai: aiAssistant, backupStore: backupStore,
		networkStore: networkStore, appStore: appStore, snapshotStore: snapshotStore,
	}

	// ---- Public routes (no auth) ----
	// Auth login.
	if authStore != nil {
		ah := auth.NewHandlers(authStore)
		if alertMon != nil {
			ah.OnLoginBruteForce(func(username, clientIP string, attempts int) {
				nameHash := auth.LoginNameHash(username)
				target := alert.EscapeMarkdown(auth.TruncateLoginName(username))
				if target == "" {
					target = "(空用户名)"
				}
				alertMon.Emit(alert.EmitRequest{
					Category:     alert.CategorySecurity,
					EventType:    "security.login_failed",
					RuleName:     "多次登录失败告警",
					Severity:     alert.SeverityCritical,
					ResourceType: "security",
					ResourceID:   clientIP,
					ResourceName: target + "@" + clientIP,
					TargetRoute:  "/audit",
					Message:      fmt.Sprintf("账号 %s 在来源 IP %s 10 分钟内连续登录失败 %d 次，疑似暴力破解", target, clientIP, attempts),
					DedupKey:     "login-fail:" + nameHash + ":" + clientIP,
					Cooldown:     15 * time.Minute,
				})
			})
		}
		v1.POST("/auth/login", h.loginWithAudit(ah.Login))
	}

	// Enroll (generates a one-time token; the install script uses it).
	v1.POST("/hosts/enroll", h.enroll)

	// Public share token info lookup for collaborative terminal guests
	v1.GET("/terminals/share/:token", h.getShareInfo)

	// ---- Authenticated routes ----
	authed := v1.Group("", auth.Middleware(authStore))

	// Role gates. A viewer is read-only by design (AGENTS.md 3.14/B.3), so any
	// route that changes a host — shell, file write, exec, docker, scan — needs
	// at least operator, and host lifecycle stays with admin.
	hostWrite := authed.Group("", auth.RequireRole(auth.RoleAdmin, auth.RoleOperator))
	adminOnly := authed.Group("", auth.RequireRole(auth.RoleAdmin))

	// Hosts.
	authed.GET("/hosts", h.listHosts)
	authed.GET("/hosts/:id", h.getHost)
	adminOnly.DELETE("/hosts/:id", h.deleteHost)
	adminOnly.PUT("/hosts/:id/group", h.setHostGroup)
	adminOnly.PUT("/hosts/:id/tags", h.setHostTags)
	adminOnly.PUT("/hosts/:id/billing", h.setHostBilling)
	adminOnly.Group("", h.auditMutation()).POST("/hosts/:id/traffic/correct", h.correctHostTraffic)

	// Terminal. An interactive shell is full write access to the host.
	hostWrite.POST("/hosts/:id/terminals", h.openTerminal)
	hostWrite.POST("/hosts/:id/terminals/:sid/share", h.shareTerminal)
	// Explicit close for a live session (AGENTS.md §8.5): audited through the
	// mutation middleware, so it needs a rule in deriveAllMutationRules.
	hostWrite.Group("", h.auditMutation()).DELETE("/terminals/:sid", h.closeTerminal)

	// Files: reads are open to every role, writes are not.
	authed.GET("/hosts/:id/files", h.fileList)
	authed.GET("/hosts/:id/files/stat", h.fileStat)
	authed.GET("/hosts/:id/files/download", h.fileDownload)
	authed.GET("/hosts/:id/files/content", h.fileContent)
	// File operations on hosts are audited via the mutation middleware.
	fileWrite := hostWrite.Group("", h.auditMutation())
	fileWrite.POST("/hosts/:id/files/mkdir", h.fileMkdir)
	fileWrite.POST("/hosts/:id/files/move", h.fileMove)
	fileWrite.POST("/hosts/:id/files/copy", h.fileCopy)
	fileWrite.POST("/hosts/:id/files/chmod", h.fileChmod)
	fileWrite.POST("/hosts/:id/files/compress", h.fileCompress)
	fileWrite.DELETE("/hosts/:id/files", h.fileRemove)
	fileWrite.POST("/hosts/:id/files/upload", h.fileUpload)

	// Exec (push command).
	hostWrite.POST("/hosts/:id/exec", h.execCommand)
	hostWrite.POST("/hosts/batch-exec", h.batchExec)

	// Metrics.
	authed.GET("/hosts/:id/metrics", h.getMetrics)
	authed.GET("/hosts/:id/metrics/history", h.getMetricsHistory)

	// SysInfo.
	authed.GET("/hosts/:id/sysinfo/:kind", h.getSysInfo)
	hostWrite.POST("/hosts/:id/processes/:pid/kill", h.killProcess)

	// Firewall port control (Linux v1): list rides the read-only sysinfo
	// path (GET /hosts/:id/sysinfo/firewall); allow/deny/delete are mutating
	// hostWrite routes with explicit high-risk audit entries, mirroring
	// killProcess. The handlers record the audit themselves — port in the
	// detail, failures included — so these routes must stay out of
	// deriveAllMutationRules (see TestExplicitAuditRoutesExcludedFromMutationTable).
	hostWrite.POST("/hosts/:id/firewall/allow", h.firewallAllow)
	hostWrite.POST("/hosts/:id/firewall/deny", h.firewallDeny)
	hostWrite.POST("/hosts/:id/firewall/delete", h.firewallDelete)

	// System cleanup: preview rides the read-only sysinfo path
	// (GET /hosts/:id/sysinfo/cleanup); execution is a mutating hostWrite
	// route with its own audit entry.
	hostWrite.POST("/hosts/:id/system-cleanup", h.systemCleanup)

	// Docker: inspection is read-only, container/image operations are not.
	authed.GET("/hosts/:id/docker/ps", h.dockerPs)
	authed.GET("/hosts/:id/docker/images", h.dockerImages)
	authed.GET("/hosts/:id/docker/all", h.dockerAll)
	authed.GET("/hosts/:id/docker/system-df", h.dockerSystemDf)
	authed.GET("/hosts/:id/docker/mirrors", h.dockerGetMirrors)
	hostWrite.PUT("/hosts/:id/docker/mirrors", h.dockerSetMirrors)
	hostWrite.POST("/hosts/:id/docker/:op", h.dockerOp)

	// App Store & templates. Installing an app or Docker runs commands on the
	// host, so those routes require a role that may change host state and are
	// recorded in the audit trail.
	apps.NewHandlers(reg).Register(authed,
		authed.Group("", auth.RequireRole(auth.RoleAdmin, auth.RoleOperator), h.auditMutation()))

	var ghClient *githubapp.Client
	if githubAppStore != nil {
		ghClient = githubapp.NewClient()
		if ghProvider == nil {
			ghProvider = githubapp.NewTokenProvider(githubAppStore, ghClient)
		}
	}

	var repoInspector *repoinspect.Service
	{
		var appTok repoinspect.AppTokenResolver
		if ghProvider != nil {
			appTok = ghProvider
		}
		var vaultFn repoinspect.VaultSecretResolver
		if vaultStore != nil {
			vaultFn = func(id string) (string, bool) {
				if cred, ok := vaultStore.Get(id); ok {
					return cred.Secret, true
				}
				return "", false
			}
		}
		repoInspector = repoinspect.NewService(appTok, vaultFn)
	}

	// Linked applications (Dokploy-style lifecycle: GitHub App, CI images,
	// auto-deploy, rollback, build log). Mutations are audited; webhook
	// endpoints are public with per-app token or HMAC authentication.
	var proxyHandler *apps.ProxyHandler

	// panelChallengeBase resolves the address a serving host's nginx must
	// proxy http-01 challenge fetches back to. The panel serves only on its
	// primary port, so the target is plain http://<panel-host public IP>:<primary
	// port>: the serving host reaches the panel directly, bypassing any CDN
	// in front of the panel domain (which does not forward the primary port).
	// The challenge path is public by design and answered from the shared
	// registry on any port the panel serves, so plain HTTP is enough. When
	// the panel host is not enrolled (or has no public IP), fall back to the
	// panel base URL — a domain that resolves directly at the panel still
	// works. c may be nil (background renewals carry no request).
	panelChallengeBase := func(c *gin.Context) (string, bool) {
		if proxyHandler != nil {
			if _, ip, ok := proxyHandler.PanelHost(); ok && ip != "" {
				if port := settingsStore.PrimaryPort(); port != "" {
					return "http://" + net.JoinHostPort(ip, port), true
				}
			}
		}
		base, ok := settings.RequestBaseURL(c, settingsStore)
		if !ok || strings.TrimSpace(base) == "" {
			return "", false
		}
		return base, true
	}
	if appStore != nil {
		appWrite := authed.Group("", auth.RequireRole(auth.RoleAdmin, auth.RoleOperator), h.auditMutation())
		appHandlers := apps.NewAppHandlers(reg, appStore, appEngine)
		appHandlers.SetSettings(settingsStore)
		// Headscale 预授权密钥可在应用详情页一键写入组网预设；写入只改
		// 全局 auth_key，不动控制面地址，因此不需要重跑控制面探测。
		if networkStore != nil {
			appHandlers.SetNetworkPreset(
				func() (string, bool) {
					cfg := networkStore.GetConfig()
					return cfg.ServerURL, strings.TrimSpace(cfg.AuthKey) != ""
				},
				func(key string) error {
					cfg := networkStore.GetConfig()
					cfg.AuthKey = key
					return networkStore.UpdateConfig(cfg)
				},
			)
		}
		appHandlers.SetProbers(registry.Inspect, repoInspector.InspectRepo)
		var imgVaultFn apps.ImageVaultFunc
		if vaultStore != nil {
			imgVaultFn = func(id string) (string, string, bool) {
				if cred, ok := vaultStore.Get(id); ok {
					return cred.Username, cred.Secret, true
				}
				return "", "", false
			}
		}
		appHandlers.SetImageAuthProber(registry.InspectWithOptions, imgVaultFn)
		if githubAppStore != nil {
			appHandlers.SetActionsSetup(githubapp.NewActionsSetupService(githubAppStore, ghClient, ghProvider))
		}
		if aiAssistant != nil {
			appHandlers.SetAI(func(ctx context.Context, command, stdout, stderr string, exitCode int32) (any, error) {
				return aiAssistant.AnalyzeExecResult(ctx, command, stdout, stderr, exitCode)
			})
		}
		appHandlers.RegisterAppRoutes(
			authed.Group(""),
			appWrite,
			v1)
		// Reverse-proxy domain binding (cert + nginx vhost distribution),
		// available when both the app store and the cert hub are wired.
		if certHub != nil {
			ph := apps.NewProxyHandler(reg, appStore, certHub)
			ph.SetNetworkStore(networkStore)
			ph.SetLogger(log)
			ph.SetPrimaryPortProvider(settingsStore.PrimaryPort)
			// The panel itself serves its bound domain, so merge expansion must
			// count it as a live identifier instead of dropping it as unbound.
			ph.SetPanelDomainProvider(func() string { return settingsStore.PanelSecurity().PanelDomain })
			ph.SetPanelDomainsProvider(func() []string { return settingsStore.PanelSecurity().AllDomains() })
			// Renewals shrink with the binding set for the same reason:
			// names nobody serves must not be re-validated forever.
			certHub.SetServingDomainsFilter(ph.LiveCertDomains)
			reg.OnAgentConnected(ph.ReconcileHostOnce)
			// Background async binds issue certificates without an HTTP
			// request; http-01's serving-host forward needs the panel's
			// address, resolved as a direct callback target (panel public
			// IP + primary port) with the panel base URL as fallback.
			ph.SetPanelBaseURLProvider(func() string {
				base, _ := panelChallengeBase(nil)
				return base
			})
			ph.SetRequestBaseURLProvider(func(c *gin.Context) string {
				base, _ := panelChallengeBase(c)
				return base
			})
			ph.Register(appWrite)
			proxyHandler = ph
			// Reconciler for pending async binds (202 responses): applies the
			// recorded binding once its certificates are issued. nil stop =
			// process lifetime.
			go ph.RunPendingLoop(nil)
			// The deployment engine needs the proxy handler to re-point a bound
			// domain when an application migrates to another host (and to roll it
			// back on failure).
			if appEngine != nil {
				appEngine.SetProxyHandler(ph)
			}
			// Renewal re-distribution: every certificate that lands in the
			// hub (renewal, fresh issuance covering already-bound domains,
			// manual DNS-01 confirmation, import) is re-pushed to the nginx
			// hosts serving the covered app domains, so bound sites never
			// serve material that went stale at expiry. Runs on its own
			// goroutine inside the hub (notifyRenewed); system action, so
			// logged but not operation-audited (§7).
			certHub.SetOnRenewed(ph.RepushAppCerts)
		}
	}

	// SSL certificate hub (ACME with compatible DNS-01/HTTP-01 challenge
	// solvers, plus manual certificate import). Certificate material is
	// sensitive, so mutations (config, issue, import, renew, delete) stay admin-only
	// and audited; reads are open to every authenticated role.
	if certHub != nil {
		certHandlers := cert.NewHandlers(certHub,
			// Panel usage mirrors panelsec's binding: an explicit cert id, plus
			// the SNI fallback against the panel domain when unbound. The
			// binding only counts as active (delete-guarding) while SSL is
			// enabled with a cert_center source; a stale SSLCertID left
			// after switching to custom PEM or disabling SSL must not
			// block deleting a certificate the panel no longer serves.
			func() cert.PanelCertBinding {
				p := settingsStore.PanelSecurity()
				return cert.PanelCertBinding{
					CertID: p.SSLCertID,
					Domain: p.PanelDomain,
					Active: p.SSLEnabled && p.SSLMode == "cert_center",
				}
			},
			// App reverse-proxy bindings carry their explicit CertID; one ref
			// per domain binding so the detail endpoint and the delete guard
			// can reverse both directions.
			func() []cert.AppDomainRef {
				apps := appStore.ListApps()
				out := make([]cert.AppDomainRef, 0, len(apps))
				for _, a := range apps {
					for _, b := range a.ProxyDomains {
						if b.Domain == "" {
							continue
						}
						out = append(out, cert.AppDomainRef{ID: a.ID, Name: a.Name, Domain: b.Domain, CertID: b.CertID})
					}
				}
				return out
			},
		)
		certHandlers.SetAppCertBindingClearer(func(certID string) []string {
			var names []string
			for _, a := range appStore.ListApps() {
				cleared := false
				_ = appStore.UpdateApp(a.ID, func(x *apps.Application) error {
					for i := range x.ProxyDomains {
						if x.ProxyDomains[i].CertID == certID {
							x.ProxyDomains[i].CertID = ""
							cleared = true
						}
					}
					return nil
				})
				if cleared {
					names = append(names, a.Name)
				}
			}
			return names
		})
		// HTTP-01 via the serving host: app-bound domains point their DNS at
		// the app/gateway host, never at the panel, so http-01 for them is
		// answered through a temporary forward vhost on that host (proxied
		// back to the panel's shared challenge registry). The issue endpoint
		// receives the serving host explicitly from the binding flow
		// (proxy_host_id); renew / auto-renew resolve it from the bound apps
		// — plus the bound panel domain, whose DNS points at the panel host.
		if proxyHandler != nil {
			certHandlers.SetAppCertBindingSwitcher(proxyHandler.SwitchCertBindings)
			certHandlers.SetHTTP01Forward(
				proxyHandler.InstallHTTP01Forward,
				func(c *gin.Context) string {
					base, _ := panelChallengeBase(c)
					return base
				},
			)
			certHub.SetHTTP01ForwardFactory(func(domains []string) (func() (func(), error), bool) {
				hostDomains := proxyHandler.ServingHostsForDomainsWithPanels(domains, settingsStore.PanelSecurity().AllDomains())
				if len(hostDomains) == 0 {
					return nil, false
				}
				// Background renewals carry no request: the challenge target
				// must be an address the serving host can reach directly
				// (panel public IP) or the panel base URL as a fallback. When
				// all targets live on the panel host itself, 127.0.0.1:<port>
				// works even without a public IP or bound panel domain.
				base, ok := panelChallengeBase(nil)
				if !ok {
					if panelHostID, _, pOK := proxyHandler.PanelHost(); pOK && len(hostDomains) == 1 {
						if _, onlyPanel := hostDomains[panelHostID]; onlyPanel {
							if port := settingsStore.PrimaryPort(); port != "" {
								base = "http://127.0.0.1:" + port
								ok = true
							}
						}
					}
				}
				if !ok {
					return nil, false
				}
				return func() (func(), error) {
					return proxyHandler.InstallHTTP01ForwardMulti(base, hostDomains)
				}, true
			})
			// Auto mode's http-01 preference is only workable when the CA's
			// fetch can reach the panel. App-bound domains point at the serving
			// host; with no callback address for either side, the challenge
			// would sit pending for the whole 10-minute poll window. Tell the
			// hub to start with dns-01 instead.
			certHub.SetHTTP01LocalUnusable(func(domains []string) bool {
				if _, found := proxyHandler.ServingHostForDomains(domains); !found {
					return false
				}
				_, ok := panelChallengeBase(nil)
				return !ok
			})
		}
		certHandlers.Register(
			authed.Group(""),
			adminOnly.Group("", h.auditMutation()),
		)
	}

	// Host & container volume snapshots / database hot-backup (阶段 3).
	// Mutations execute commands on the managed host, so they require
	// hostWrite and are audited.
	if snapshotStore != nil {
		snapshots.NewHandlers(reg, snapshotStore, snapshotEngine).Register(
			authed.Group(""),
			hostWrite.Group("", h.auditMutation()),
		)
	}

	// GitHub App integration (App-level push events).
	// Management is admin-only (it handles the App private key); the event
	// endpoint is public and verifies the HMAC signature itself.
	if githubAppStore != nil {
		var ghTrigger githubapp.PushTrigger
		if appStore != nil && appEngine != nil {
			ghTrigger = &apps.GitHubAppTrigger{Apps: appStore, Triggers: appStore, Starter: appEngine}
			appEngine.SetGitHubAppTokenProvider(ghProvider)
		}
		githubapp.NewHandlers(githubAppStore, ghClient, ghProvider, settingsStore, ghTrigger).Register(
			authed.Group(""),
			adminOnly.Group("", h.auditMutation()),
			v1,
		)
	}

	// Security scanning.
	if scanStore != nil {
		sh := scan.NewHandlers(reg, scanStore, log)
		if alertMon != nil {
			sh.SetOnScanComplete(func(job *scan.ScanJob) {
				if job == nil || job.Status != "completed" || len(job.FindingsJSON) == 0 {
					return
				}
				var findings []struct {
					Severity string `json:"severity"`
					Title    string `json:"title"`
				}
				if err := json.Unmarshal(job.FindingsJSON, &findings); err != nil {
					return
				}
				critCount, highCount := 0, 0
				for _, f := range findings {
					switch strings.ToLower(strings.TrimSpace(f.Severity)) {
					case "critical":
						critCount++
					case "high":
						highCount++
					}
				}
				if critCount+highCount == 0 {
					return
				}
				sev := alert.SeverityWarning
				if critCount > 0 {
					sev = alert.SeverityCritical
				}
				hostLabel := job.Hostname
				if hostLabel == "" {
					hostLabel = job.HostID
				}
				alertMon.Emit(alert.EmitRequest{
					Category:     alert.CategorySecurity,
					EventType:    "security.scan_high_risk",
					RuleName:     "安全扫描高危发现",
					Severity:     sev,
					HostID:       job.HostID,
					Hostname:     hostLabel,
					ResourceType: "scan",
					ResourceID:   job.ID,
					ResourceName: hostLabel,
					TargetRoute:  "/hosts/" + job.HostID + "?tab=vulnerabilities",
					Message:      fmt.Sprintf("主机 %s 完成 %s 安全扫描，检出 %d 个严重、%d 个高危风险项", hostLabel, job.Type, critCount, highCount),
					DedupKey:     "scan-risk:" + job.HostID + ":" + job.Type,
					Cooldown:     6 * time.Hour,
				})
			})
		}
		sh.Register(authed, hostWrite.Group("", h.auditMutation()))
	}

	// Sessions (audit / recordings). Removing a recording destroys audit
	// evidence, so only an admin may do it.
	authed.GET("/sessions", h.listSessions)
	authed.GET("/sessions/:id", h.getSession)
	authed.GET("/sessions/:id/recording", h.getRecording)
	adminOnly.DELETE("/sessions/:id", h.deleteSession)

	// Health.
	authed.GET("/system/health", h.health)

	// Version info: server build + agent upgrade source of truth.
	authed.GET("/version", h.versionInfo)
	authed.GET("/system/check-update", h.checkUpdate)

	// Panel certificate status & inspection.
	adminOnly.GET("/system/panel-cert", h.getPanelCertStatus)
	// One-click panel certificate issuance (domain or public IP), async jobs.
	adminOnly.POST("/system/panel-cert/issue", h.issuePanelCert)
	adminOnly.GET("/system/panel-cert/issue/:job_id", h.getPanelCertJob)
	adminOnly.POST("/system/panel-cert/issue/:job_id/confirm", h.confirmPanelCertIssue)
	adminOnly.DELETE("/system/panel-cert/issue/:job_id", h.cancelPanelCertIssue)
	adminOnly.GET("/system/panel-cert/public-ip", h.getPanelPublicIP)

	// Agent upgrade.
	adminOnly.POST("/hosts/:id/upgrade", h.upgradeAgent)

	// Control-server binary hot self-upgrade (upload file/base64 binary, online upgrade, restart).
	adminOnly.POST("/system/upgrade", h.systemUpgrade)
	adminOnly.POST("/system/online-upgrade", h.onlineUpgrade)
	adminOnly.POST("/system/restart", h.systemRestart)
	adminOnly.POST("/system/upgrade-agents", h.upgradeAgentsBatch)

	// User management (admin-only for mutating routes). Deleting an account
	// also drops its terminal preferences, so a recreated account starts fresh.
	if authStore != nil {
		uh := auth.NewHandlers(authStore)
		if settingsStore != nil {
			uh.OnUserDeleted(settingsStore.DeleteUser)
		}
		uh.Register(authed.Group("", h.auditMutation()))
	}

	// Alerts (rules + events + webhook). Reads are open to every logged-in
	// role; mutations need at least operator. Both groups are audited.
	if alertStore != nil {
		alert.NewHandlers(alertStore).Register(
			authed.Group("", h.auditMutation()),
			hostWrite.Group("", h.auditMutation()),
		)
	}

	// Credential vault (admin-only).
	if vaultStore != nil {
		vault.NewHandlers(vaultStore).Register(authed.Group("", h.auditMutation()))
	}

	// AI diagnostics. Config changes and the plaintext key reveal (admin-only)
	// are audited; the middleware skips the diagnostic POSTs, which have no
	// mutation rules.
	if aiAssistant != nil {
		ai.NewHandlers(aiAssistant).Register(
			authed.Group("", h.auditMutation()),
			adminOnly.Group("", h.auditMutation()),
		)
	}

	// High-risk command control (policy + audit).
	if policyStore != nil {
		policy.NewHandlers(policyStore).Register(
			authed.Group("", h.auditMutation()),
			adminOnly.Group("", h.auditMutation()),
		)
	}

	// Unified operational audit trail (admin-only).
	if auditStore != nil {
		audit.NewHandlers(auditStore).Register(authed.Group("", auth.RequireRole(auth.RoleAdmin)))
	}

	// Saved-command library (used by 推送命令 and the settings page).
	if commandStore != nil {
		commands.NewHandlers(commandStore).Register(authed.Group("", h.auditMutation()))
	}

	// Host groups + per-group user authorization (mutations are admin-only).
	if groupStore != nil {
		groups.NewHandlers(groupStore, reg).Register(
			authed.Group(""),
			authed.Group("", auth.RequireRole(auth.RoleAdmin), h.auditMutation()),
		)
	}

	// Unified settings (Phase 2): user scope under /me, system scope admin-only.
	// Writes go through the audited groups so setting changes are logged.
	if settingsStore != nil {
		sh := settings.NewHandlers(settingsStore)
		sh.RegisterUser(authed, authed.Group("", h.auditMutation()))
		sh.RegisterSystem(adminOnly, adminOnly.Group("", h.auditMutation()))
	}

	// Control-plane backup / restore. An archive contains every credential,
	// recording and audit entry the server holds, and a restore rewrites all of
	// them, so these routes are admin-only and always audited.
	if backupStore != nil {
		backup.NewHandlers(backupStore).Register(
			authed.Group("", auth.RequireRole(auth.RoleAdmin), h.auditMutation()),
		)
	}

	// Overlay networking (Tailscale / Headscale).
	if networkStore != nil {
		network.NewHandlers(networkStore, reg, auditStore).Register(
			authed.Group(""),
			hostWrite.Group("", h.auditMutation()),
		)
	}

	// Reverse TCP tunnels (§3.9).
	h.registerTunnelRoutes(authed)
	h.registerOperatorTunnelRoutes(authed)

	// WebSocket endpoint (token via query param, since browsers can't set
	// Authorization headers on WebSocket upgrades easily; also supports share_token or code).
	r.GET("/api/v1/ws/terminal/:sid", func(c *gin.Context) {
		shareToken := c.Query("share_token")
		if shareToken == "" {
			shareToken = c.Query("code")
		}

		if shareToken != "" {
			if _, ok := ws.LookupShare(shareToken); !ok {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired share token"})
				return
			}
		} else if authStore != nil {
			tok := c.Query("token")
			if _, err := authStore.Validate(tok); err != nil {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid ws token"})
				return
			}
		}
		c.Request.SetPathValue("sid", c.Param("sid"))
		var onEnd, onStart func(string)
		if sessStore != nil {
			onEnd = func(sid string) { sessStore.End(sid) }
			// The audit record starts on first WS attach, not at REST time.
			// Operator/hostname come from RegisterSession (the REST caller),
			// so a share guest attaching first still attributes the opener.
			onStart = func(sid string) {
				if info, ok := ws.LookupSessionInfo(sid); ok {
					sessStore.Start(sid, info.AgentID, info.Hostname, info.Operator)
				}
			}
		}
		ws.TerminalHandler(reg, log, onEnd, onStart).ServeHTTP(c.Writer, c.Request)
	})

	// Web console (go:embed, see server/web). Mounted last: unknown /api/*
	// paths keep a JSON 404, everything else falls back to index.html
	// (Vue Router history mode). When the secure entry is enabled, the
	// guard middleware above already 404s unauthenticated requests here —
	// no reverse proxy needed to hide the pages.
	web.NewHandler().RegisterRoutes(r)

	return r
}

type handlers struct {
	reg               *rpc.Registry
	log               *slog.Logger
	sess              *session.Store
	auth              *auth.Store
	metrics           *metrics.Store
	policy            *policy.Store
	audit             *audit.Store
	groups            *groups.Store
	settings          *settings.Store
	certHub           *cert.Hub
	panelCert         *panelsec.PanelCertIssuer
	panelCertProvider *panelsec.CertProvider
	alertMon          *alert.Monitor
	alertStore        *alert.Store
	ai                *ai.Assistant
	backupStore       *backup.Store
	networkStore      *network.Store
	appStore          *apps.Store
	snapshotStore     *snapshots.Store
	// opGRPCAddr is the -opgrpc listen address ("" = operator tunnel data
	// plane disabled); used by /tunnels/client-info to advertise the endpoint.
	opGRPCAddr string
}

// canSeeHost reports whether the caller is allowed to reach the given host,
// based on the host's groups and the caller's group grants. A host is
// visible when the caller is granted any one of its groups (union). Users
// without any grant (and admins) are unrestricted, so grouping stays optional.
func (h *handlers) canSeeHost(c *gin.Context, a *rpc.Agent) bool {
	if h.groups == nil || a == nil {
		return true
	}
	return h.groups.CanAccessGroups(auth.Username(c), auth.RoleOf(c) == auth.RoleAdmin, a.Groups)
}

// recordAudit appends a unified audit entry, auto-filling the acting user and
// request metadata. Safe to call when auditing is disabled (nil store).
func (h *handlers) recordAudit(c *gin.Context, action, targetType, targetID, detail, risk, result string) {
	if h.audit == nil {
		return
	}
	ip, ua := audit.RequestInfo(c.Request)
	h.audit.Record(audit.Entry{
		Username:   auth.Username(c),
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Detail:     detail,
		IP:         ip,
		UserAgent:  ua,
		RiskLevel:  risk,
		Result:     result,
	})
}

// loginWithAudit wraps the login handler so successful and failed console
// logins are recorded in the audit trail (login runs before auth middleware,
// so the username is taken from the request body).
func (h *handlers) loginWithAudit(login gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		var username string
		if raw, err := io.ReadAll(c.Request.Body); err == nil {
			var body struct {
				Username string `json:"username"`
			}
			_ = json.Unmarshal(raw, &body)
			username = body.Username
			// Restore the body for the real handler.
			c.Request.Body = io.NopCloser(bytes.NewReader(raw))
		}
		login(c)
		if h.audit == nil {
			return
		}
		result := audit.ResultSuccess
		if c.Writer.Status() != http.StatusOK {
			result = audit.ResultFailed
		}
		ip, ua := audit.RequestInfo(c.Request)
		h.audit.Record(audit.Entry{
			Username:   username,
			Action:     "login",
			TargetType: "system",
			IP:         ip,
			UserAgent:  ua,
			RiskLevel:  audit.RiskMedium,
			Result:     result,
		})
	}
}

func (h *handlers) enroll(c *gin.Context) {
	token := h.reg.IssueEnrollToken()
	// Single resolution path for the panel's public address (AGENTS.md
	// §3.7 / settings.BaseURL): a bound panel domain follows the live
	// serving state, an unbound panel falls back to the request Host.
	serverURL, _ := settings.RequestBaseURL(c, h.settings)
	c.JSON(http.StatusOK, gin.H{
		"enroll_token": token,
		"expires_in":   86400,
		"install":      install.InstallCmdForOS(serverURL, "linux", token),
		"install_win":  install.InstallCmdForOS(serverURL, "windows", token),
	})
}

func (h *handlers) getPanelCertStatus(c *gin.Context) {
	if h.settings == nil {
		c.JSON(http.StatusOK, gin.H{"ssl_enabled": false})
		return
	}
	sec := h.settings.PanelSecurity()
	// Resolve the certificate provider once so the active/grace classification
	// here matches exactly what the domain guard (CertState) enforces.
	cp := h.panelCertProvider
	if cp == nil {
		cp = panelsec.NewCertProvider(h.settings, h.certHub, nil, h.log)
	}
	certState := cp.CertState()
	active := certState == panelsec.CertStateActive
	grace := sec.PanelDomain != "" && certState == panelsec.CertStateNone
	// 面板对外地址（派生值，不是独立配置）：绑定域名时为其 URL，
	// 未绑定则是本次请求的地址。
	publicBase, _ := settings.RequestBaseURL(c, h.settings)
	extraDomains := sec.ExtraDomains
	if extraDomains == nil {
		extraDomains = []string{}
	}
	res := gin.H{
		"ssl_enabled":         sec.SSLEnabled,
		"ssl_mode":            sec.SSLMode,
		"ssl_cert_id":         sec.SSLCertID,
		"panel_domain":        sec.PanelDomain,
		"panel_extra_domains": extraDomains,
		"panel_domains":       sec.AllDomains(),
		"domain_certs":        cp.InspectDomainCoverage(),
		// 仅当绑定域名且已有生效正式证书时，严格域名限制才拦截直连 IP；
		// 尚未配置证书时处于防锁死宽限态（ip_access_grace=true）。
		"strict_domain":   sec.PanelDomain != "" && !grace,
		"ip_access_grace": grace,
		"fallback_tls":    !active,
		"force_https":     sec.ForceHTTPS,
		"public_url":      publicBase,
		"active":          active,
		// The panel serves only on its primary port; the UI builds the panel
		// address as scheme://domain:<primary port> from this.
		"panel_http_port": h.settings.PrimaryPort(),
	}
	if h.certHub != nil || sec.SSLMode == "custom" {
		if summary, err := cp.InspectActiveCert(); err == nil && summary != nil {
			if sec.SSLMode == "custom" {
				res["source"] = "自定义上传"
			} else {
				res["source"] = "证书中心"
			}
			res["subject"] = summary.Subject
			res["issuer"] = summary.Issuer
			res["dns_names"] = summary.Domains
			res["not_after"] = summary.NotAfter.Format(time.RFC3339)
			res["days_left"] = summary.DaysRemaining
		} else if err != nil {
			res["error"] = err.Error()
		}
	}
	c.JSON(http.StatusOK, res)
}

// ---- Panel one-click certificate issuance ----

// issuePanelCert starts an async panel certificate issuance job.
// Body: {"mode": "domain"|"ip", "ip": "1.2.3.4" (optional for ip mode)}.
// mode=domain issues for the bound panel domain (HTTP-01 preferred, DNS-01
// via dns-mng as fallback); mode=ip issues a free IP certificate for a
// public IP (HTTP-01 on port 80).
// Returns 202 with the job; poll getPanelCertJob for progress.
func (h *handlers) issuePanelCert(c *gin.Context) {
	var req struct {
		Mode      string `json:"mode"`
		IP        string `json:"ip"`
		Challenge string `json:"challenge"`
		AccountID string `json:"account_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if h.panelCert == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "证书签发器不可用"})
		return
	}
	job, err := h.panelCert.StartIssueWithAccount(strings.TrimSpace(req.Mode), strings.TrimSpace(req.IP), strings.TrimSpace(req.Challenge), strings.TrimSpace(req.AccountID))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	h.recordAudit(c, "panel_cert_issue", "system", "panel-cert",
		fmt.Sprintf("启动面板证书签发任务(%s %s): %s", req.Mode, job.Target, job.ID),
		audit.RiskHigh, audit.ResultSuccess)
	c.JSON(http.StatusAccepted, gin.H{"data": job, "message": "签发任务已启动，可通过任务 ID 查询进度"})
}

func (h *handlers) getPanelCertJob(c *gin.Context) {
	if h.panelCert == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "证书签发器不可用"})
		return
	}
	job, ok := h.panelCert.GetJob(c.Param("job_id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "签发任务不存在或已过期"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": job})
}

// confirmPanelCertIssue starts CA validation for a manual DNS-01 panel job.
// The administrator must have provisioned the TXT records first; the job
// stays async, poll getPanelCertJob for progress.
func (h *handlers) confirmPanelCertIssue(c *gin.Context) {
	if h.panelCert == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "证书签发器不可用"})
		return
	}
	job, err := h.panelCert.ConfirmIssue(c.Param("job_id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	h.recordAudit(c, "panel_cert_issue_confirm", "system", "panel-cert",
		fmt.Sprintf("确认面板证书手动 DNS-01 验证(%s): %s", job.Target, job.ID),
		audit.RiskHigh, audit.ResultSuccess)
	c.JSON(http.StatusAccepted, gin.H{"data": job, "message": "已通知 CA 开始验证，可通过任务 ID 查询进度"})
}

// cancelPanelCertIssue discards a manual DNS-01 panel job that is no longer
// needed (e.g. the administrator gave up adding the TXT records). The
// underlying ACME pending order is cancelled as well.
func (h *handlers) cancelPanelCertIssue(c *gin.Context) {
	if h.panelCert == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "证书签发器不可用"})
		return
	}
	jobID := c.Param("job_id")
	if err := h.panelCert.CancelIssue(jobID); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	h.recordAudit(c, "panel_cert_issue_cancel", "system", "panel-cert",
		fmt.Sprintf("取消面板证书手动 DNS-01 签发任务: %s", jobID),
		audit.RiskHigh, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": "已取消签发任务"})
}

// getPanelPublicIP detects the server's public egress IP (for IP certs).
func (h *handlers) getPanelPublicIP(c *gin.Context) {
	ip, err := cert.DetectPublicIP()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"ip": ip}})
}

// ---- Hosts -----------------------------------------------------------

func (h *handlers) listHosts(c *gin.Context) {
	agents := h.reg.ListAgents()
	out := make([]HostDTO, 0, len(agents))
	for _, a := range agents {
		if !h.canSeeHost(c, a) {
			continue
		}
		out = append(out, h.toDTO(a))
	}
	c.JSON(http.StatusOK, gin.H{"data": out, "total": len(out)})
}

func (h *handlers) getHost(c *gin.Context) {
	a := h.reg.GetAgent(c.Param("id"))
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
		return
	}
	if !h.canSeeHost(c, a) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问该主机所属分组"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.toDTO(a)})
}

func (h *handlers) deleteHost(c *gin.Context) {
	id := c.Param("id")
	uninstallAgent := c.DefaultQuery("uninstall_agent", "false") == "true"

	uninstalled := false
	uninstallNote := ""
	if uninstallAgent {
		hub := h.reg.Hub(id)
		if hub == nil || hub.IsClosed() {
			c.JSON(http.StatusConflict, gin.H{"error": "agent offline: cannot remote-uninstall; unbind without uninstall, or bring the host online first"})
			return
		}
		if h.alertMon != nil {
			h.alertMon.SetHostMaintenance(id, 30*time.Second, "agent_uninstall")
		}
		// Ask the agent to uninstall itself, then wait for its stream hub to
		// close (it exits after cleanup). Best-effort: old agents ignore the
		// message and stay online.
		if !hub.Send(&agentpb.ServerMessage{
			Payload: &agentpb.ServerMessage_Uninstall{
				Uninstall: &agentpb.UninstallRequest{RemoveData: true},
			},
		}) {
			if h.alertMon != nil {
				h.alertMon.ClearHostMaintenance(id)
			}
			c.JSON(http.StatusConflict, gin.H{"error": "agent offline: cannot remote-uninstall; unbind without uninstall, or bring the host online first"})
			return
		}
		select {
		case <-hub.Done():
			uninstalled = true
		case <-time.After(15 * time.Second):
			uninstallNote = "agent 未确认卸载（可能版本过旧不支持远程卸载），请手动处理被管机"
			h.log.Warn("host unbind: agent did not go offline after uninstall request", "host_id", id)
		}
	}

	if err := h.reg.DeleteAgent(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	if h.alertMon != nil {
		h.alertMon.RemoveHost(id)
	}
	detail := "解绑并移除主机"
	if uninstallAgent {
		if uninstalled {
			detail = "解绑主机并远程卸载 Agent"
		} else {
			detail = "解绑主机（Agent 远程卸载未确认）"
		}
	}
	h.recordAudit(c, "host_unbind", "host", id, detail, audit.RiskHigh, audit.ResultSuccess)
	resp := gin.H{"ok": true, "uninstalled": uninstalled}
	if uninstallNote != "" {
		resp["warning"] = uninstallNote
	}
	c.JSON(http.StatusOK, resp)
}

func (h *handlers) setHostGroup(c *gin.Context) {
	var body struct {
		Groups []string `json:"groups"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.reg.SetAgentGroups(c.Param("id"), body.Groups); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	detail := "移出全部分组"
	if len(body.Groups) > 0 {
		detail = "设置分组: " + strings.Join(rpc.NormalizeGroups(body.Groups), "、")
	}
	h.recordAudit(c, "host_group", "host", c.Param("id"), detail, audit.RiskLow, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *handlers) setHostTags(c *gin.Context) {
	var body struct {
		Tags []string `json:"tags"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.reg.SetAgentTags(c.Param("id"), body.Tags); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	h.recordAudit(c, "host_tags", "host", c.Param("id"), "更新标签", audit.RiskLow, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *handlers) setHostBilling(c *gin.Context) {
	var body rpc.HostBillingConfig
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if h.reg.GetAgent(c.Param("id")) == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
		return
	}
	if err := h.reg.SetAgentBilling(c.Param("id"), body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Deliver the new runtime config (probe targets / switch, traffic reset
	// day) to the agent right away when it is online; offline agents receive
	// it from RegisterResponse on their next (re)connect.
	if !h.reg.PushRuntimeConfig(c.Param("id")) {
		h.log.Debug("runtime config push skipped (agent offline)", "host", c.Param("id"))
	}
	h.recordAudit(c, "host_billing", "host", c.Param("id"), "更新主机财务与流量配置", audit.RiskLow, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// correctHostTraffic applies a one-time manual override of the host's
// monthly traffic totals. The panel sends GB (binary, 1 GB = 1024^3 B,
// the same unit the panel displays); the agent stores bytes. The agent
// must be online: the correction is delivered over its live gRPC stream
// and there is no queued offline delivery — an offline agent keeps its
// old totals until it reconnects, and a correction entered now would be
// stale by then. The audit record is written by the auditMutation
// middleware via the traffic_correct rule.
func (h *handlers) correctHostTraffic(c *gin.Context) {
	var body struct {
		RxGB float64 `json:"rx_gb"`
		TxGB float64 `json:"tx_gb"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if math.IsNaN(body.RxGB) || math.IsNaN(body.TxGB) || math.IsInf(body.RxGB, 0) || math.IsInf(body.TxGB, 0) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "流量值必须为有限数字"})
		return
	}
	if body.RxGB < 0 || body.TxGB < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "流量值不能为负数"})
		return
	}
	// Guard against a unit slip (bytes typed as GB): 1 PiB in GB is far
	// above any real monthly total, so anything larger is a typo.
	const maxGB = 1 << 20 // 1 PiB expressed in GB (1 GB = 1024^3 B)
	if body.RxGB > maxGB || body.TxGB > maxGB {
		c.JSON(http.StatusBadRequest, gin.H{"error": "流量值过大，请确认单位为 GB"})
		return
	}
	if h.reg.GetAgent(c.Param("id")) == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "agent not found"})
		return
	}
	rxBytes := uint64(body.RxGB * float64(1<<30))
	txBytes := uint64(body.TxGB * float64(1<<30))
	if !h.reg.PushTrafficCorrection(c.Param("id"), rxBytes, txBytes) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline，校正未下发"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "month_rx": rxBytes, "month_tx": txBytes})
}

// ---- Terminal --------------------------------------------------------

func (h *handlers) openTerminal(c *gin.Context) {
	agentID := c.Param("id")
	a := h.reg.GetAgent(agentID)
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
		return
	}
	if h.reg.Hub(agentID) == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	var body struct {
		Shell string `json:"shell"`
	}
	_ = c.ShouldBindJSON(&body)

	// An unspecified shell falls back to the caller's saved default, so the
	// preference applies even when the request comes from a client that does
	// not read preferences (share links, older UI, API scripts).
	if body.Shell == "" && h.settings != nil {
		body.Shell = h.settings.Terminal(auth.Username(c)).DefaultShell
	}

	sid := randomToken(12)
	// Only the mapping is registered here. The audit record is created on
	// first WS attach (see the onStart closure at the WS endpoint): a session
	// whose socket never connects must leave no phantom "0s 进行中" row.
	ws.RegisterSession(sid, agentID, auth.Username(c), a.Hostname, body.Shell)
	shell := body.Shell
	if shell == "" {
		shell = "default"
	}
	h.recordAudit(c, "terminal_open", "host", agentID,
		fmt.Sprintf("打开终端会话 %s (shell=%s, 主机=%s)", sid, shell, a.Hostname),
		audit.RiskMedium, audit.ResultSuccess)
	// Build the WS URL with the caller's token so the browser can authenticate.
	wsURL := "/api/v1/ws/terminal/" + sid
	if tok := c.Query("ws_token"); tok != "" {
		wsURL += "?token=" + tok
	}
	c.JSON(http.StatusOK, gin.H{
		"session_id": sid,
		"ws_url":     wsURL,
	})
}

func (h *handlers) shareTerminal(c *gin.Context) {
	agentID := c.Param("id")
	sid := c.Param("sid")
	sessInfo, ok := ws.LookupSessionInfo(sid)
	if !ok || sessInfo.AgentID != agentID {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}

	var body struct {
		ExpireMinutes int    `json:"expire_minutes"`
		Mode          string `json:"mode"` // "view" | "control"
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		body.ExpireMinutes = 15
		body.Mode = "view"
	}
	if body.ExpireMinutes <= 0 {
		body.ExpireMinutes = 15
	}
	if body.Mode != "control" {
		body.Mode = "view"
	}

	share, err := ws.CreateShare(sid, agentID, body.Mode, time.Duration(body.ExpireMinutes)*time.Minute)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	h.recordAudit(c, "terminal_share", "session", sid,
		fmt.Sprintf("分享终端会话 (模式=%s, 有效期=%d分钟, 主机=%s)", body.Mode, body.ExpireMinutes, agentID),
		audit.RiskMedium, audit.ResultSuccess)

	c.JSON(http.StatusOK, gin.H{
		"share_token": share.Token,
		"share_code":  share.Code,
		"session_id":  share.SessionID,
		"mode":        share.Mode,
		"expires_at":  share.ExpiresAt.Format(time.RFC3339),
	})
}

func (h *handlers) getShareInfo(c *gin.Context) {
	token := c.Param("token")
	share, ok := ws.LookupShare(token)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "share link expired or invalid"})
		return
	}
	agent := h.reg.GetAgent(share.AgentID)
	hostname := share.AgentID
	if agent != nil {
		hostname = agent.Hostname
	}
	c.JSON(http.StatusOK, gin.H{
		"session_id": share.SessionID,
		"host_id":    share.AgentID,
		"hostname":   hostname,
		"mode":       share.Mode,
		"expires_at": share.ExpiresAt.Format(time.RFC3339),
	})
}

// ---- Exec (push command) --------------------------------------------

func (h *handlers) execCommand(c *gin.Context) {
	var body struct {
		Command  string `json:"command"`
		Shell    string `json:"shell"`
		Timeout  int32  `json:"timeout_sec"`
		IsScript bool   `json:"is_script"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// High-risk command policy check.
	risk := audit.RiskLow
	if h.policy != nil {
		res := h.policy.Check(body.Command)
		if res.RiskLevel == policy.RiskHigh {
			risk = audit.RiskHigh
		}
		username := auth.Username(c)
		hostID := c.Param("id")
		if !res.Allowed {
			h.policy.RecordAudit(policy.AuditEntry{
				Username: username, HostID: hostID, Command: body.Command, Shell: body.Shell,
				RiskLevel: res.RiskLevel, Result: "blocked", Reason: res.Reason,
			})
			h.recordAudit(c, "exec", "host", hostID,
				"命令被策略拦截: "+body.Command+" ("+res.Reason+")",
				audit.RiskHigh, audit.ResultBlocked)
			if h.alertMon != nil {
				hostLabel := hostID
				if ag := h.reg.GetAgent(hostID); ag != nil && ag.Hostname != "" {
					hostLabel = ag.Hostname
				}
				h.alertMon.Emit(alert.EmitRequest{
					Category:     alert.CategorySecurity,
					EventType:    "security.command_blocked",
					RuleName:     "高危命令拦截",
					Severity:     alert.SeverityWarning,
					HostID:       hostID,
					Hostname:     hostLabel,
					ResourceType: "audit",
					ResourceID:   hostID,
					ResourceName: hostLabel,
					TargetRoute:  "/audit",
					Message:      fmt.Sprintf("用户 %s 在主机 %s 上执行的命令被策略拦截：%s（%s）", username, hostLabel, truncateCmd(body.Command, 80), res.Reason),
					DedupKey:     commandBlockDedupKey(username, hostID, body.Command),
					Cooldown:     commandBlockCooldown,
				})
			}
			c.JSON(http.StatusForbidden, gin.H{"error": res.Reason, "risk_level": res.RiskLevel, "matched_pattern": res.MatchedPattern})
			return
		}
		if res.NeedsConfirm && c.GetHeader("X-Confirm-Risk") != "true" {
			h.policy.RecordAudit(policy.AuditEntry{
				Username: username, HostID: hostID, Command: body.Command, Shell: body.Shell,
				RiskLevel: res.RiskLevel, Result: "denied", Reason: "未确认高危命令",
			})
			h.recordAudit(c, "exec", "host", hostID,
				"高危命令等待二次确认: "+body.Command,
				audit.RiskHigh, audit.ResultBlocked)
			c.JSON(http.StatusConflict, gin.H{
				"error":           res.Reason,
				"risk_level":      res.RiskLevel,
				"matched_pattern": res.MatchedPattern,
				"needs_confirm":   true,
			})
			return
		}
		// Allowed (confirmed or low-risk): record audit.
		resultLabel := "allowed"
		if res.NeedsConfirm {
			resultLabel = "confirmed"
		}
		h.policy.RecordAudit(policy.AuditEntry{
			Username: username, HostID: hostID, Command: body.Command, Shell: body.Shell,
			RiskLevel: res.RiskLevel, Result: resultLabel, Reason: res.Reason,
		})
	}

	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	execID := randomToken(8)
	resultCh := make(chan *agentpb.ExecResult, 1)
	hub.SetRespHandler(execID, func(msg *agentpb.AgentMessage) {
		if msg == nil {
			resultCh <- nil
			return
		}
		if msg.GetExecResult() == nil {
			// Streaming chunk (ExecOutput): not the result; keep waiting.
			return
		}
		resultCh <- msg.GetExecResult()
	})

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_Exec{
			Exec: &agentpb.ExecRequest{
				ExecId:     execID,
				Shell:      body.Shell,
				Command:    body.Command,
				IsScript:   body.IsScript,
				TimeoutSec: body.Timeout,
				// Stall detection stays off here: an ad-hoc command may
				// legitimately stay silent for minutes, and only the
				// wall-clock timeout bounds it.
				StallTimeoutSec: 0,
			},
		},
	})

	defer hub.SetRespHandler(execID, nil)
	// Wait long enough for the requested command. A one-liner defaults to 60s,
	// but an install script (Docker, etc.) can legitimately run for minutes, so
	// honor the caller's timeout_sec plus round-trip headroom, capped so a stuck
	// command can't pin a goroutine indefinitely.
	waitFor := 120 * time.Second
	if body.Timeout > 0 {
		waitFor = time.Duration(body.Timeout+30) * time.Second
	}
	if waitFor > 900*time.Second {
		waitFor = 900 * time.Second
	}
	select {
	case res := <-resultCh:
		if res == nil {
			h.recordAudit(c, "exec", "host", c.Param("id"), "执行命令失败(agent断开): "+body.Command, risk, audit.ResultFailed)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		result := audit.ResultSuccess
		if res.GetExitCode() != 0 || res.GetError() != "" {
			result = audit.ResultFailed
		}
		h.recordAudit(c, "exec", "host", c.Param("id"),
			fmt.Sprintf("执行命令 (shell=%s, 退出码=%d): %s", body.Shell, res.GetExitCode(), body.Command),
			risk, result)
		c.JSON(http.StatusOK, gin.H{
			"exec_id":     res.GetExecId(),
			"exit_code":   res.GetExitCode(),
			"stdout":      string(res.GetStdout()),
			"stderr":      string(res.GetStderr()),
			"duration_ms": res.GetDurationMs(),
			"error":       res.GetError(),
		})
	case <-time.After(waitFor):
		h.recordAudit(c, "exec", "host", c.Param("id"), "执行命令超时: "+body.Command, risk, audit.ResultFailed)
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "exec timeout"})
	}
}

func (h *handlers) batchExec(c *gin.Context) {
	var body struct {
		HostIDs []string `json:"host_ids"`
		Command string   `json:"command"`
		Shell   string   `json:"shell"`
		Timeout int32    `json:"timeout_sec"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Dedupe host ids up front: each host runs the command once, and the
	// completion check below compares the answered count against the host
	// list. A repeated id used to leave the handler spinning until the
	// deadline (the pending map could only ever yield one row per host) and
	// also produced duplicate table row keys.
	seen := make(map[string]bool, len(body.HostIDs))
	uniq := make([]string, 0, len(body.HostIDs))
	for _, hid := range body.HostIDs {
		hid = strings.TrimSpace(hid)
		if hid == "" || seen[hid] {
			continue
		}
		seen[hid] = true
		uniq = append(uniq, hid)
	}
	body.HostIDs = uniq
	if len(body.HostIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "host_ids 不能为空"})
		return
	}

	// High-risk command policy check (batch).
	batchRisk := audit.RiskLow
	if h.policy != nil {
		res := h.policy.Check(body.Command)
		if res.RiskLevel == policy.RiskHigh {
			batchRisk = audit.RiskHigh
		}
		username := auth.Username(c)
		if !res.Allowed {
			h.policy.RecordAudit(policy.AuditEntry{
				Username: username, HostIDs: body.HostIDs, Command: body.Command, Shell: body.Shell,
				RiskLevel: res.RiskLevel, Result: "blocked", Reason: res.Reason,
			})
			h.recordAudit(c, "batch_exec", "host", strings.Join(body.HostIDs, ","),
				fmt.Sprintf("批量命令被策略拦截 (%d 台主机): %s", len(body.HostIDs), body.Command),
				audit.RiskHigh, audit.ResultBlocked)
			if h.alertMon != nil {
				h.alertMon.Emit(alert.EmitRequest{
					Category:     alert.CategorySecurity,
					EventType:    "security.command_blocked",
					RuleName:     "高危命令拦截",
					Severity:     alert.SeverityWarning,
					ResourceType: "audit",
					ResourceID:   strings.Join(body.HostIDs, ","),
					ResourceName: fmt.Sprintf("批量 %d 台主机", len(body.HostIDs)),
					TargetRoute:  "/audit",
					Message:      fmt.Sprintf("用户 %s 批量执行（%d 台主机）的命令被策略拦截：%s（%s）", username, len(body.HostIDs), truncateCmd(body.Command, 80), res.Reason),
					DedupKey:     commandBlockDedupKey(username, "batch", body.Command),
					Cooldown:     commandBlockCooldown,
				})
			}
			c.JSON(http.StatusForbidden, gin.H{"error": res.Reason, "risk_level": res.RiskLevel, "matched_pattern": res.MatchedPattern})
			return
		}
		if res.NeedsConfirm && c.GetHeader("X-Confirm-Risk") != "true" {
			h.policy.RecordAudit(policy.AuditEntry{
				Username: username, HostIDs: body.HostIDs, Command: body.Command, Shell: body.Shell,
				RiskLevel: res.RiskLevel, Result: "denied", Reason: "未确认高危命令",
			})
			h.recordAudit(c, "batch_exec", "host", strings.Join(body.HostIDs, ","),
				fmt.Sprintf("批量高危命令等待二次确认 (%d 台主机): %s", len(body.HostIDs), body.Command),
				audit.RiskHigh, audit.ResultBlocked)
			c.JSON(http.StatusConflict, gin.H{
				"error":           res.Reason,
				"risk_level":      res.RiskLevel,
				"matched_pattern": res.MatchedPattern,
				"needs_confirm":   true,
			})
			return
		}
		resultLabel := "allowed"
		if res.NeedsConfirm {
			resultLabel = "confirmed"
		}
		h.policy.RecordAudit(policy.AuditEntry{
			Username: username, HostIDs: body.HostIDs, Command: body.Command, Shell: body.Shell,
			RiskLevel: res.RiskLevel, Result: resultLabel, Reason: res.Reason,
		})
	}

	type result struct {
		HostID     string `json:"host_id"`
		ExitCode   int32  `json:"exit_code"`
		Stdout     string `json:"stdout"`
		Stderr     string `json:"stderr"`
		DurationMs int64  `json:"duration_ms"`
		Error      string `json:"error"`
	}
	results := make([]result, 0, len(body.HostIDs))
	done := make(chan result, len(body.HostIDs))
	// One cleanser per dispatched exec id: after the batch returns, a host that
	// is still running must not keep a handler (and its done-channel closure)
	// registered in the hub until the agent finally answers or reconnects.
	cleanups := make([]func(), 0, len(body.HostIDs))

	for _, hid := range body.HostIDs {
		hub := h.reg.Hub(hid)
		if hub == nil {
			done <- result{HostID: hid, Error: "agent offline"}
			continue
		}
		execID := randomToken(8)
		hidCopy := hid
		hub.SetRespHandler(execID, func(msg *agentpb.AgentMessage) {
			if msg == nil {
				hub.SetRespHandler(execID, nil)
				done <- result{HostID: hidCopy, Error: "agent disconnected"}
				return
			}
			r := msg.GetExecResult()
			if r == nil {
				// Streaming chunk (ExecOutput): not the result; keep waiting.
				return
			}
			hub.SetRespHandler(execID, nil)
			done <- result{
				HostID:     hidCopy,
				ExitCode:   r.GetExitCode(),
				Stdout:     string(r.GetStdout()),
				Stderr:     string(r.GetStderr()),
				DurationMs: r.GetDurationMs(),
				Error:      r.GetError(),
			}
		})
		hub.Send(&agentpb.ServerMessage{
			Payload: &agentpb.ServerMessage_Exec{
				Exec: &agentpb.ExecRequest{
					ExecId:     execID,
					Shell:      body.Shell,
					Command:    body.Command,
					TimeoutSec: body.Timeout,
					// Ad-hoc commands may stay silent legitimately; only
					// the wall-clock timeout bounds them (see the
					// single-exec endpoint above).
					StallTimeoutSec: 0,
				},
			},
		})
		hubRef, execRef := hub, execID
		cleanups = append(cleanups, func() { hubRef.SetRespHandler(execRef, nil) })
	}

	// One shared deadline for the whole batch. Waiting timeout_sec again per
	// silent host would stretch a 10-host push into tens of minutes, so the
	// whole batch shares the caller's timeout plus the same round-trip headroom
	// the single-host endpoint uses. Anything shorter would report timeout for a
	// host the single endpoint would still have waited for.
	waitFor := 120 * time.Second
	if body.Timeout > 0 {
		waitFor = time.Duration(body.Timeout+30) * time.Second
	}
	if waitFor > 900*time.Second {
		waitFor = 900 * time.Second
	}
	deadline := time.NewTimer(waitFor)
	defer deadline.Stop()
	pending := make(map[string]bool, len(body.HostIDs))
	for _, hid := range body.HostIDs {
		pending[hid] = true
	}
collect:
	for len(results) < len(body.HostIDs) {
		select {
		case r := <-done:
			// A host answers once; ignore duplicates instead of inflating rows.
			if !pending[r.HostID] {
				continue
			}
			delete(pending, r.HostID)
			results = append(results, r)
		case <-deadline.C:
			break collect
		}
	}
	// Report the hosts that never answered under their own id (previously an
	// anonymous empty-id row, which rendered as a blank line in the table).
	for _, hid := range body.HostIDs {
		if pending[hid] {
			results = append(results, result{HostID: hid, Error: "timeout"})
			delete(pending, hid)
		}
	}
	// Drop any handler still waiting for a late answer; otherwise a command that
	// outlives the batch window leaves its callback registered until the agent
	// replies or reconnects.
	for _, cl := range cleanups {
		cl()
	}
	// Keep the caller's pick order so the result table reads like the host list.
	order := make(map[string]int, len(body.HostIDs))
	for i, hid := range body.HostIDs {
		order[hid] = i
	}
	sort.SliceStable(results, func(i, j int) bool {
		return order[results[i].HostID] < order[results[j].HostID]
	})
	failed := 0
	for _, r := range results {
		if r.Error != "" || r.ExitCode != 0 {
			failed++
		}
	}
	resultLabel := audit.ResultSuccess
	if failed > 0 {
		resultLabel = audit.ResultFailed
	}
	h.recordAudit(c, "batch_exec", "host", strings.Join(body.HostIDs, ","),
		fmt.Sprintf("批量推送命令到 %d 台主机 (%d 台异常): %s", len(body.HostIDs), failed, body.Command),
		batchRisk, resultLabel)
	c.JSON(http.StatusOK, gin.H{"results": results})
}

// ---- Metrics ---------------------------------------------------------

func (h *handlers) getMetrics(c *gin.Context) {
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	// Always request a fresh one-shot sample so the agent can compute
	// per-second rates by diffing cumulative counters across calls.
	// Fall back to the cached sample if the agent doesn't respond in time.
	lm := hub.LastMetrics()

	resultCh := make(chan *agentpb.MetricsSample, 1)
	hub.SetRespHandler("metrics-live", func(msg *agentpb.AgentMessage) {
		hub.SetRespHandler("metrics-live", nil)
		if msg != nil {
			resultCh <- msg.GetMetrics()
		}
	})
	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_MetricsQ{
			MetricsQ: &agentpb.MetricsQuery{Live: false},
		},
	})
	select {
	case m := <-resultCh:
		if m == nil {
			if lm != nil {
				c.JSON(http.StatusOK, metricsToJSON(lm))
				return
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no metrics"})
			return
		}
		if h.metrics != nil {
			h.metrics.AddSample(c.Param("id"), m)
		}
		c.JSON(http.StatusOK, metricsToJSON(m))
	case <-time.After(3 * time.Second):
		hub.SetRespHandler("metrics-live", nil)
		if lm != nil {
			c.JSON(http.StatusOK, metricsToJSON(lm))
			return
		}
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "metrics timeout"})
	}
}

func metricsToJSON(m *agentpb.MetricsSample) gin.H {
	mounts := make([]gin.H, 0, len(m.GetMounts()))
	for _, mt := range m.GetMounts() {
		mounts = append(mounts, gin.H{
			"path":   mt.GetPath(),
			"total":  mt.GetTotal(),
			"used":   mt.GetUsed(),
			"device": mt.GetDevice(),
			"fstype": mt.GetFstype(),
		})
	}
	// Per-carrier network quality probe readings (snake_case so the frontend
	// gets latency_ms/loss_pct; proto map keys would marshal as Go field names).
	var netProbe gin.H
	if len(m.GetProbeResults()) > 0 {
		netProbe = make(gin.H, len(m.GetProbeResults()))
		for carrier, r := range m.GetProbeResults() {
			if r == nil {
				continue
			}
			netProbe[carrier] = gin.H{
				"latency_ms": r.GetLatencyMs(),
				"loss_pct":   r.GetLossPct(),
			}
		}
		if len(netProbe) == 0 {
			netProbe = nil
		}
	}
	return gin.H{
		"ts":              m.GetTs(),
		"cpu_usage":       m.GetCpuUsage(),
		"mem_usage":       m.GetMemUsage(),
		"mem_total":       m.GetMemTotal(),
		"mem_used":        m.GetMemUsed(),
		"net_rx":          m.GetNetRx(),
		"net_tx":          m.GetNetTx(),
		"disk_read":       m.GetDiskRead(),
		"disk_write":      m.GetDiskWrite(),
		"mounts":          mounts,
		"load1":           m.GetLoad1(),
		"load5":           m.GetLoad5(),
		"load15":          m.GetLoad15(),
		"swap_total":      m.GetSwapTotal(),
		"swap_used":       m.GetSwapUsed(),
		"tcp_established": m.GetTcpEstablished(),
		"udp_count":       m.GetUdpCount(),
		"process_count":   m.GetProcessCount(),
		"cpu_model":       m.GetCpuModel(),
		"month_rx":        m.GetMonthRx(),
		"month_tx":        m.GetMonthTx(),
		"net_probe":       netProbe,
	}
}

func (h *handlers) getMetricsHistory(c *gin.Context) {
	if h.metrics == nil {
		c.JSON(http.StatusOK, gin.H{"points": []any{}})
		return
	}
	hostID := c.Param("id")
	fromStr := c.Query("from")
	toStr := c.Query("to")
	stepStr := c.Query("step")

	// from/to 统一按 RFC3339 解析（与审计接口同口径）；同时兼容早期的
	// Unix 秒写法，避免旧前端/脚本调用失效。
	parseTimeParam := func(s string) (int64, bool) {
		if s == "" {
			return 0, false
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.Unix(), true
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return v, true
		}
		return 0, false
	}

	var from, to int64
	var step int
	if v, ok := parseTimeParam(fromStr); ok {
		from = v
	}
	if v, ok := parseTimeParam(toStr); ok {
		to = v
	}
	if v, err := strconv.Atoi(stepStr); err == nil {
		step = v
	}

	if to == 0 {
		to = time.Now().Unix()
	}
	if from == 0 {
		from = to - 3600 // default 1 hour
	}
	if step <= 0 {
		step = 15
	}

	points := h.metrics.QueryHistory(hostID, from, to, step)
	c.JSON(http.StatusOK, gin.H{
		"host_id": hostID,
		"from":    from,
		"to":      to,
		"step":    step,
		"points":  points,
	})
}

// ---- SysInfo ---------------------------------------------------------

func (h *handlers) getSysInfo(c *gin.Context) {
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	kind := c.Param("kind")
	switch kind {
	case "kill":
		// Killing is a mutation and has its own audited route; refuse to reach it
		// through the read-only sysinfo path.
		c.JSON(http.StatusBadRequest, gin.H{"error": "请使用 POST /hosts/:id/processes/:pid/kill"})
		return
	case "firewall_allow", "firewall_deny", "firewall_delete":
		// Firewall mutations have their own audited routes; refuse to reach
		// them through the read-only sysinfo path.
		c.JSON(http.StatusBadRequest, gin.H{"error": "请使用 POST /hosts/:id/firewall/allow|deny|delete"})
		return
	}
	h.sysInfoQuery(c, hub, &agentpb.SysInfoQuery{Kind: kind})
}

// killProcess terminates a single process on the target host. Admin/operator
// only, group-scoped, and audited as a high-risk action.
func (h *handlers) killProcess(c *gin.Context) {
	a := h.reg.GetAgent(c.Param("id"))
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
		return
	}
	if !h.canSeeHost(c, a) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问该主机所属分组"})
		return
	}
	pid, err := strconv.Atoi(c.Param("pid"))
	if err != nil || pid <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "非法 PID"})
		return
	}
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	var body struct {
		Force bool   `json:"force"`
		Name  string `json:"name"`
	}
	_ = c.ShouldBindJSON(&body)

	signal := "SIGTERM"
	if body.Force {
		signal = "SIGKILL"
	}
	detail := fmt.Sprintf("结束进程 PID=%d (%s)", pid, signal)
	if body.Name != "" {
		detail = fmt.Sprintf("结束进程 %s PID=%d (%s)", body.Name, pid, signal)
	}

	status, payload := h.sysInfoCall(hub, &agentpb.SysInfoQuery{
		Kind:  "kill",
		Pid:   int32(pid),
		Force: body.Force,
	})
	result := audit.ResultSuccess
	if status != http.StatusOK {
		result = audit.ResultFailed
	}
	h.recordAudit(c, "process_kill", "host", c.Param("id"), detail, audit.RiskHigh, result)
	if status != http.StatusOK {
		c.JSON(status, gin.H{"error": string(payload)})
		return
	}
	c.Data(http.StatusOK, "application/json", payload)
}

// ---- Firewall port control (Linux v1) -------------------------------

// firewallRuleBody is the shared request body for allow/deny/delete.
type firewallRuleBody struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"` // tcp | udp, empty defaults to tcp
}

// validFirewallRule validates a firewall port/protocol pair. Port 9090 is
// the Agent's dial-back port and is hard-refused on every backend; port 22
// is only double-confirmed in the UI, not blocked here.
func validFirewallRule(body firewallRuleBody) (int, string, error) {
	if body.Port < 1 || body.Port > 65535 {
		return 0, "", fmt.Errorf("端口须在 1~65535 之间")
	}
	if body.Port == 9090 {
		return 0, "", fmt.Errorf("9090 为 Agent 回连端口，禁止操作")
	}
	proto := strings.ToLower(strings.TrimSpace(body.Protocol))
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return 0, "", fmt.Errorf("未知协议: %s（仅支持 tcp/udp）", body.Protocol)
	}
	return body.Port, proto, nil
}

// firewallChange runs one firewall mutation (allow/deny/delete) against the
// target host: host-scoped, audited as a high-risk action with the port in
// the detail, mirroring killProcess. The agent answers through the sysinfo
// channel; an old agent that does not know the firewall kinds reports
// {"error":"unknown sysinfo kind: ..."} and surfaces as a 500 here, which
// the panel renders as "需升级 Agent".
func (h *handlers) firewallChange(c *gin.Context, kind, action, verb string) {
	a := h.reg.GetAgent(c.Param("id"))
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
		return
	}
	if !h.canSeeHost(c, a) {
		c.JSON(http.StatusForbidden, gin.H{"error": "无权访问该主机所属分组"})
		return
	}
	var body firewallRuleBody
	_ = c.ShouldBindJSON(&body)
	port, proto, err := validFirewallRule(body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	detail := fmt.Sprintf("%s防火墙端口 %d/%s", verb, port, proto)
	status, payload := h.sysInfoCall(hub, &agentpb.SysInfoQuery{
		Kind:     kind,
		Port:     int32(port),
		Protocol: proto,
	})
	result := audit.ResultSuccess
	if status != http.StatusOK {
		result = audit.ResultFailed
	}
	h.recordAudit(c, action, "host", c.Param("id"), detail, audit.RiskHigh, result)
	if status != http.StatusOK {
		c.JSON(status, gin.H{"error": string(payload)})
		return
	}
	c.Data(http.StatusOK, "application/json", payload)
}

// firewallAllow opens a port on the host firewall (idempotent: re-allowing
// an existing rule succeeds).
func (h *handlers) firewallAllow(c *gin.Context) {
	h.firewallChange(c, "firewall_allow", "firewall_allow", "放行")
}

// firewallDeny blocks a port on the host firewall (idempotent).
func (h *handlers) firewallDeny(c *gin.Context) {
	h.firewallChange(c, "firewall_deny", "firewall_deny", "拒绝")
}

// firewallDelete removes the firewall rule for a port/protocol pair,
// whichever action it currently carries.
func (h *handlers) firewallDelete(c *gin.Context) {
	h.firewallChange(c, "firewall_delete", "firewall_delete", "删除")
}

// sysInfoQuery issues a SysInfoQuery and writes the agent's raw JSON payload to
// the response.
func (h *handlers) sysInfoQuery(c *gin.Context, hub *rpc.Hub, q *agentpb.SysInfoQuery) {
	status, payload := h.sysInfoCall(hub, q)
	if status != http.StatusOK {
		c.JSON(status, gin.H{"error": string(payload)})
		return
	}
	// Return the raw JSON payload from the agent.
	c.Data(http.StatusOK, "application/json", payload)
}

// sysInfoCall performs one request/response round trip over the agent hub. On
// success it returns (200, jsonPayload); on failure (status, errorText).
func (h *handlers) sysInfoCall(hub *rpc.Hub, q *agentpb.SysInfoQuery) (int, []byte) {
	ref := "sysinfo:" + q.GetKind()
	resultCh := make(chan []byte, 1)
	hub.SetRespHandler(ref, func(msg *agentpb.AgentMessage) {
		hub.SetRespHandler(ref, nil)
		if msg == nil {
			resultCh <- nil
			return
		}
		si := msg.GetSysinfo()
		if si != nil {
			resultCh <- si.GetJsonPayload()
		} else {
			resultCh <- nil
		}
	})
	defer hub.SetRespHandler(ref, nil)

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_SysinfoQ{SysinfoQ: q},
	})

	select {
	case data := <-resultCh:
		if data == nil {
			return http.StatusServiceUnavailable, []byte("no response")
		}
		// The agent reports failures as {"error":"..."} through the same channel.
		var probe struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &probe) == nil && probe.Error != "" {
			return http.StatusInternalServerError, []byte(probe.Error)
		}
		return http.StatusOK, data
	case <-time.After(10 * time.Second):
		return http.StatusGatewayTimeout, []byte("sysinfo timeout")
	}
}

// validCleanupCategories validates a cleanup request: non-empty, known
// names only, no duplicates. The agent enforces the same allowlist.
// "apt_cache" is a historical id kept for wire compatibility; it selects the
// host's own package-manager cache (apt / dnf / yum) on the agent side.
func validCleanupCategories(categories []string) error {
	if len(categories) == 0 {
		return fmt.Errorf("未选择清理类别")
	}
	seen := map[string]bool{}
	for _, cat := range categories {
		switch cat {
		case "apt_cache", "journal", "tmp_stale", "logs_old":
		default:
			return fmt.Errorf("未知清理类别: %s", cat)
		}
		if seen[cat] {
			return fmt.Errorf("重复的清理类别: %s", cat)
		}
		seen[cat] = true
	}
	return nil
}

// systemCleanup executes a system cleanup on the target host. Categories are
// validated against the agent's allowlist (apt_cache/journal/tmp_stale/
// logs_old; apt_cache is the historical id for the host's package-manager
// cache — apt on Debian-family, dnf/yum on RHEL-family). Unknown or empty
// selections are rejected before anything runs. The agent runs one fixed
// argv per category and reports the reclaimed bytes per step; a failed step
// does not stop the remaining steps.
func (h *handlers) systemCleanup(c *gin.Context) {
	var body struct {
		Categories []string `json:"categories"`
	}
	_ = c.ShouldBindJSON(&body)
	if err := validCleanupCategories(body.Categories); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	detail := fmt.Sprintf("系统清理 %s", strings.Join(body.Categories, ","))
	cleanupID := randomToken(8)
	resultCh := make(chan *agentpb.CleanupEvent, 1)
	hub.SetRespHandler(cleanupID, func(msg *agentpb.AgentMessage) {
		hub.SetRespHandler(cleanupID, nil)
		if msg == nil {
			resultCh <- nil
			return
		}
		resultCh <- msg.GetCleanup()
	})
	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_Cleanup{
			Cleanup: &agentpb.CleanupRequest{
				CleanupId:  cleanupID,
				Categories: body.Categories,
			},
		},
	})
	defer hub.SetRespHandler(cleanupID, nil)
	select {
	case ev := <-resultCh:
		result := audit.ResultSuccess
		if ev == nil || !ev.GetOk() {
			result = audit.ResultFailed
		}
		h.recordAudit(c, "system_cleanup", "host", c.Param("id"), detail, audit.RiskHigh, result)
		if ev == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		if !ev.GetOk() {
			c.JSON(http.StatusInternalServerError, gin.H{"error": ev.GetError()})
			return
		}
		var parsed struct {
			Steps []any `json:"steps"`
		}
		if json.Unmarshal(ev.GetPayloadJson(), &parsed) == nil && parsed.Steps != nil {
			c.JSON(http.StatusOK, gin.H{"ok": true, "data": parsed.Steps})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "raw": string(ev.GetPayloadJson())})
	case <-time.After(5 * time.Minute):
		h.recordAudit(c, "system_cleanup", "host", c.Param("id"), detail, audit.RiskHigh, audit.ResultFailed)
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "cleanup timeout"})
	}
}

// ---- Docker ----------------------------------------------------------

func (h *handlers) dockerPs(c *gin.Context) {
	h.dockerCall(c, "ps", "", "", nil)
}

func (h *handlers) dockerImages(c *gin.Context) {
	h.dockerCall(c, "images", "", "", nil)
}

// dockerAll fetches containers + images in a single round trip to the agent
// (op "ps_images"), collapsing two HTTP calls into one for the dashboard.
func (h *handlers) dockerAll(c *gin.Context) {
	h.dockerCall(c, "ps_images", "", "", nil)
}

// dockerSystemDf reports per-category disk usage (docker system df) for the
// deep-clean preview. Read-only like ps/images: no audit.
func (h *handlers) dockerSystemDf(c *gin.Context) {
	h.dockerCall(c, "system_df", "", "", nil)
}

func (h *handlers) dockerOp(c *gin.Context) {
	op := c.Param("op")
	var body struct {
		Container string          `json:"container"`
		Image     string          `json:"image"`
		Args      json.RawMessage `json:"args_json"` // run op options (name/ports/volumes/env/...)
	}
	_ = c.ShouldBindJSON(&body)
	// Mutating docker operations are audited; read-only ones (ps/images) are not.
	switch op {
	case "start", "stop", "restart", "rm", "pull", "rmi", "prune", "remove_image", "run", "system_prune", "volume_prune":
		target := body.Container
		if target == "" {
			target = body.Image
		}
		risk := audit.RiskLow
		if op == "rm" || op == "rmi" || op == "remove_image" || op == "prune" || op == "system_prune" || op == "volume_prune" {
			risk = audit.RiskHigh
		}
		h.recordAudit(c, "docker_op", "host", c.Param("id"),
			fmt.Sprintf("Docker 操作 %s %s", op, target), risk, audit.ResultSuccess)
	}
	h.dockerCall(c, op, body.Container, body.Image, body.Args)
}

func (h *handlers) dockerCall(c *gin.Context, op, container, image string, argsJSON []byte) {
	hub := h.reg.Hub(c.Param("id"))
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	opID := randomToken(8)
	resultCh := make(chan *agentpb.DockerEvent, 1)
	hub.SetRespHandler(opID, func(msg *agentpb.AgentMessage) {
		hub.SetRespHandler(opID, nil)
		if msg == nil {
			resultCh <- nil
			return
		}
		resultCh <- msg.GetDocker()
	})
	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_DockerOp{
			DockerOp: &agentpb.DockerOp{
				OpId:      opID,
				Op:        op,
				Container: container,
				Image:     image,
				ArgsJson:  argsJSON,
			},
		},
	})
	defer hub.SetRespHandler(opID, nil)
	select {
	case ev := <-resultCh:
		if ev == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		if !ev.GetOk() {
			c.JSON(http.StatusInternalServerError, gin.H{"error": ev.GetError()})
			return
		}
		body := formatDockerPayload(op, ev.GetPayloadJson())
		c.JSON(http.StatusOK, body)
	case <-time.After(dockerOpTimeout(op)):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "docker timeout"})
	}
}

// formatDockerPayload turns raw agent DockerEvent payload bytes into the JSON
// response envelope. List ops (`ps`, `ps_all`, `images`) emit NDJSON (one
// JSON object per line), so 0/1/N items must all normalize to a JSON array;
// `logs` returns raw plain text; everything else parses as JSON with NDJSON /
// raw fallback.
func formatDockerPayload(op string, payload []byte) gin.H {
	if op == "ps" || op == "ps_all" || op == "images" {
		rows := parseNDJSON(payload)
		if rows == nil {
			rows = []any{}
		}
		return gin.H{"ok": true, "data": rows}
	}
	// logs is plain text (one log line per row). Structured wrapping makes
	// the frontend re-stringify it with indentation/brackets/commas and
	// break line semantics (colouring, timestamp parsing, search, copy).
	if op == "logs" {
		return gin.H{"ok": true, "raw": string(payload)}
	}
	var parsed any
	if json.Unmarshal(payload, &parsed) == nil {
		return gin.H{"ok": true, "data": parsed}
	}
	if rows := parseNDJSON(payload); rows != nil {
		return gin.H{"ok": true, "data": rows}
	}
	return gin.H{"ok": true, "raw": string(payload)}
}

// dockerOpTimeout returns the HTTP-side wait budget for a docker op. Pulls can
// take minutes, and `docker run` pulls a missing image before creating the
// container, so both match the agent's longer budget instead of forcing a 504
// at 30s while the agent keeps working. Prune ops share the long budget:
// deleting gigabytes of images and build cache routinely exceeds 30s.
func dockerOpTimeout(op string) time.Duration {
	if op == "pull" || op == "run" || op == "system_prune" || op == "prune" || op == "volume_prune" {
		return 5 * time.Minute
	}
	return 30 * time.Second
}

// parseNDJSON parses newline-delimited JSON into a []any. Returns nil if any
// non-empty line fails to parse or there are no non-empty lines.
func parseNDJSON(raw []byte) []any {
	var rows []any
	seen := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		seen = true
		var v any
		if json.Unmarshal(line, &v) != nil {
			return nil
		}
		rows = append(rows, v)
	}
	if !seen {
		return nil
	}
	return rows
}

// dockerGetMirrors reads the Docker daemon registry-mirrors configuration from the agent.
func (h *handlers) dockerGetMirrors(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	cmd := `if [ -f /etc/docker/daemon.json ]; then cat /etc/docker/daemon.json; else echo "{}"; fi`
	shell := "sh"
	agent := h.reg.GetAgent(hostID)
	if agent != nil && strings.Contains(strings.ToLower(agent.OS), "windows") {
		cmd = `$p = "$env:ProgramData\Docker\config\daemon.json"; if (Test-Path $p) { Get-Content $p -Raw } else { "{}" }`
		shell = "powershell"
	}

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
				TimeoutSec: 15,
				// Short read-only probe; stall detection is off by
				// design (only the deploy engine opts into it).
				StallTimeoutSec: 0,
			},
		},
	})
	defer hub.SetRespHandler(execID, nil)

	select {
	case res := <-resultCh:
		if res == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		if res.GetExitCode() != 0 {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read daemon.json: " + string(res.GetStderr())})
			return
		}
		var daemonCfg struct {
			RegistryMirrors []string `json:"registry-mirrors"`
		}
		out := bytes.TrimSpace(res.GetStdout())
		if len(out) > 0 {
			_ = json.Unmarshal(out, &daemonCfg)
		}
		if daemonCfg.RegistryMirrors == nil {
			daemonCfg.RegistryMirrors = []string{}
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "mirrors": daemonCfg.RegistryMirrors})
	case <-time.After(20 * time.Second):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "timeout reading mirrors from host"})
	}
}

// buildWindowsDockerMirrorsScript builds a PowerShell 5.1+ compatible script
// that updates %ProgramData%\Docker\config\daemon.json without UTF-8 BOM.
func buildWindowsDockerMirrorsScript(mirrorsJSON string) string {
	escaped := strings.ReplaceAll(mirrorsJSON, "'", "''")
	return fmt.Sprintf(`$cfgPath = "$env:ProgramData\Docker\config\daemon.json"
$dir = Split-Path $cfgPath
if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }
$cfg = New-Object PSObject
if (Test-Path $cfgPath) {
    try {
        $raw = Get-Content $cfgPath -Raw -Encoding UTF8
        if ($raw) {
            $parsed = $raw | ConvertFrom-Json
            if ($parsed -is [PSCustomObject]) { $cfg = $parsed }
        }
    } catch {}
}
$m = [string[]]('%s' | ConvertFrom-Json)
$cfg | Add-Member -MemberType NoteProperty -Name "registry-mirrors" -Value $m -Force
$json = $cfg | ConvertTo-Json -Depth 10
[System.IO.File]::WriteAllText($cfgPath, $json, (New-Object System.Text.UTF8Encoding($false)))
Restart-Service docker -ErrorAction SilentlyContinue
`, escaped)
}

// dockerSetMirrors updates the Docker daemon registry-mirrors configuration on the agent and reloads Docker.
func (h *handlers) dockerSetMirrors(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	var body struct {
		Mirrors []string `json:"mirrors"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}

	cleanMirrors := make([]string, 0, len(body.Mirrors))
	for _, m := range body.Mirrors {
		m = strings.TrimSpace(m)
		if m != "" {
			cleanMirrors = append(cleanMirrors, m)
		}
	}

	mirrorsJSON, _ := json.Marshal(cleanMirrors)
	agent := h.reg.GetAgent(hostID)
	isWindows := agent != nil && strings.Contains(strings.ToLower(agent.OS), "windows")

	var cmd, shell string
	if isWindows {
		shell = "powershell"
		cmd = buildWindowsDockerMirrorsScript(string(mirrorsJSON))
	} else {
		shell = "sh"
		cmd = fmt.Sprintf(`set -e
mkdir -p /etc/docker
CFG="/etc/docker/daemon.json"
if [ ! -f "$CFG" ]; then
    echo "{}" > "$CFG"
fi
python3 -c '
import json, sys
cfg_path = "/etc/docker/daemon.json"
mirrors = json.loads(sys.argv[1])
try:
    with open(cfg_path, "r") as f:
        data = json.load(f)
except Exception:
    data = {}
data["registry-mirrors"] = mirrors
with open(cfg_path, "w") as f:
    json.dump(data, f, indent=2)
' '%s' 2>/dev/null || perl -MJSON::PP -e '
my $path = "/etc/docker/daemon.json";
my $mirrors = decode_json($ARGV[0]);
my $data = {};
if (open my $fh, "<", $path) {
    local $/;
    eval { $data = decode_json(<$fh>); };
    close $fh;
}
$data->{"registry-mirrors"} = $mirrors;
open my $out, ">", $path;
print $out encode_json($data);
close $out;
' '%s' 2>/dev/null || {
    echo "{\"registry-mirrors\": %s}" > "$CFG"
}
if command -v systemctl >/dev/null 2>&1; then
    systemctl reload docker || systemctl restart docker || true
elif command -v service >/dev/null 2>&1; then
    service docker reload || service docker restart || true
fi
`, string(mirrorsJSON), string(mirrorsJSON), string(mirrorsJSON))
	}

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
				IsScript:   true,
				TimeoutSec: 30,
				// Short settings write; stall detection is off by
				// design (only the deploy engine opts into it).
				StallTimeoutSec: 0,
			},
		},
	})
	defer hub.SetRespHandler(execID, nil)

	select {
	case res := <-resultCh:
		if res == nil {
			h.recordAudit(c, "docker_mirrors", "host", hostID, "更新镜像加速失败(agent断开)", audit.RiskLow, audit.ResultFailed)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		if res.GetExitCode() != 0 {
			errStr := res.GetError()
			if errStr == "" {
				errStr = string(res.GetStderr())
			}
			h.recordAudit(c, "docker_mirrors", "host", hostID, fmt.Sprintf("更新镜像加速失败: %s", errStr), audit.RiskLow, audit.ResultFailed)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update daemon.json: " + errStr})
			return
		}
		h.recordAudit(c, "docker_mirrors", "host", hostID, fmt.Sprintf("配置 Docker 镜像加速: %v", cleanMirrors), audit.RiskLow, audit.ResultSuccess)
		c.JSON(http.StatusOK, gin.H{"ok": true, "mirrors": cleanMirrors})
	case <-time.After(35 * time.Second):
		h.recordAudit(c, "docker_mirrors", "host", hostID, "更新镜像加速超时", audit.RiskLow, audit.ResultFailed)
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "timeout updating mirrors on host"})
	}
}

// ---- Agent Upgrade ---------------------------------------------------

func (h *handlers) upgradeAgent(c *gin.Context) {
	agentID := c.Param("id")
	hub := h.reg.Hub(agentID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}
	a := h.reg.GetAgent(agentID)
	if a == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "host not found"})
		return
	}

	var body struct {
		Version string `json:"version"`
		Sha256  string `json:"sha256"`
	}
	_ = c.ShouldBindJSON(&body)
	if body.Version == "" {
		body.Version = agentTargetVersion()
	}

	// Build the binary download URL: the shared panel-URL resolver
	// (bound panel domain → this request's address).
	osName := strings.ToLower(a.OS)
	if osName == "" {
		osName = "linux"
	}
	archName := strings.ToLower(a.Arch)
	if archName == "" {
		archName = "amd64"
	}
	baseURL, _ := settings.RequestBaseURL(c, h.settings)
	binaryURL := fmt.Sprintf("%s/api/v1/agent/binary?os=%s&arch=%s",
		baseURL, osName, archName)

	// Collect upgrade progress messages.
	progressCh := make(chan *agentpb.UpgradeProgress, 16)
	hub.SetRespHandler("upgrade", func(msg *agentpb.AgentMessage) {
		if msg == nil {
			progressCh <- nil
			return
		}
		if p := msg.GetUpgradeProgress(); p != nil {
			progressCh <- p
		}
	})
	defer hub.SetRespHandler("upgrade", nil)

	// Suppress offline and reconnect alerts for this host during the upgrade window
	if h.alertMon != nil {
		h.alertMon.SetHostMaintenance(agentID, 180*time.Second, "agent_upgrade")
	}
	h.reg.SetAgentUpgrading(agentID, body.Version)

	if body.Sha256 == "" {
		// Prefer the release manifest: its sha256 matches the binaries in
		// /opt/watchman/bin that /api/v1/agent/binary actually serves.
		if sum, ok := manifestAgentSha256(osName, archName); ok {
			body.Sha256 = sum
		} else if sha, err := install.AgentBinarySha256("", osName, archName); err == nil {
			body.Sha256 = sha
		}
	}
	sig := signUpgrade(body.Version, body.Sha256)

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_Upgrade{
			Upgrade: &agentpb.UpgradeRequest{
				Version:   body.Version,
				Url:       binaryURL,
				Sha256:    body.Sha256,
				Signature: sig,
			},
		},
	})

	// Stream progress until done or error.
	var lastProgress *agentpb.UpgradeProgress
	timeout := time.After(120 * time.Second)
loop:
	for {
		select {
		case p := <-progressCh:
			if p == nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
				return
			}
			lastProgress = p
			// Failure is decided by stage, not by a non-empty Error: the
			// agent reuses Error as a status-message field on in-progress
			// stages (e.g. "verifying format and architecture"), so
			// treating any non-empty Error as fatal aborts every upgrade
			// at the verification step. Only stage "error" means failure.
			if p.GetStage() == "error" {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error": p.GetError(),
					"stage": p.GetStage(),
				})
				return
			}
			if p.GetStage() == "restarting" && p.GetProgress() >= 1 {
				break loop
			}
		case <-timeout:
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": "upgrade timeout", "stage": lastProgress.GetStage()})
			return
		}
	}

	h.recordAudit(c, "agent_upgrade", "host", c.Param("id"),
		fmt.Sprintf("升级 Agent 到 %s", body.Version), audit.RiskMedium, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{
		"ok":      true,
		"version": body.Version,
		"message": "upgrade complete, agent restarting",
	})
}

// ---- Audit helper for user/policy/vault mutations ---------------------

// auditMutation wraps admin mutation route groups and records successful
// writes to the unified audit trail. GETs and failed requests are skipped;
// the action name is derived from the HTTP method + route pattern.
func (h *handlers) auditMutation() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if h.audit == nil || c.Request.Method == http.MethodGet || c.Writer.Status() >= 400 {
			return
		}
		rule, ok := deriveMutationAction(c.Request.Method, c.FullPath())
		if !ok {
			return
		}
		targetType, targetID := rule.targetType, ""
		if targetType == "" {
			// Legacy heuristic for the earliest rules: user routes carry
			// :username, host routes carry :id, the rest fall back to :name.
			targetType, targetID = "system", c.Param("username")
			if id := c.Param("id"); id != "" {
				targetType, targetID = "host", id
			}
			if targetID == "" {
				targetID = c.Param("name")
			}
		} else if rule.targetParam != "" {
			targetID = c.Param(rule.targetParam)
		}
		risk := rule.risk
		if risk == "" {
			risk = audit.RiskMedium
		}
		// The rule's Chinese description is the audit detail; the route dump
		// is only a last-resort fallback for a rule added without a desc.
		// A handler that can name its actual targets (e.g. cert merge) sets
		// audit_detail before returning; the fixed rule text cannot express it.
		detail := rule.desc
		if override, ok := c.Get("audit_detail"); ok {
			if s, _ := override.(string); strings.TrimSpace(s) != "" {
				detail = s
			}
		}
		if detail == "" {
			detail = c.Request.Method + " " + c.FullPath()
		}
		h.recordAudit(c, rule.action, targetType, targetID, detail, risk, audit.ResultSuccess)
	}
}

// mutationRule maps one mutating route to its audit action. targetType pins
// the audited target type (empty = legacy param heuristic); targetParam names
// the gin param holding the target ID (empty = heuristic, or none when
// targetType is set); risk overrides the default medium level (empty = medium);
// desc is the Chinese operation description stored as the audit detail — the
// panel shows it verbatim, so it must read as an operation, never as an
// "METHOD /route" dump.
type mutationRule struct {
	method, pattern, action string
	targetType, targetParam string
	risk                    string
	desc                    string
}

// deriveAllMutationRules returns the full rule table. It exists so tests can
// assert table-wide invariants (every rule carries a Chinese desc) without
// enumerating every route by hand.
func deriveAllMutationRules() []mutationRule {
	return []mutationRule{
		{http.MethodPost, "/api/v1/auth/logout", "logout", "system", "", audit.RiskLow, "退出登录"},
		{http.MethodPost, "/api/v1/users", "user_create", "", "", "", "创建用户"},
		{http.MethodPut, "/api/v1/users/:username/password", "user_password", "", "", "", "修改用户密码"},
		{http.MethodPut, "/api/v1/users/:username/role", "user_role", "", "", "", "调整用户角色"},
		{http.MethodPost, "/api/v1/users/:username/reset-password", "user_reset_password", "", "", "", "重置用户密码"},
		{http.MethodDelete, "/api/v1/users/:username", "user_delete", "", "", audit.RiskHigh, "删除用户"},
		{http.MethodPut, "/api/v1/policy/command", "policy_update", "", "", audit.RiskHigh, "更新高危命令策略"},
		{http.MethodPost, "/api/v1/hosts/:id/apps/install", "app_install", "", "", "", "安装应用"},
		{http.MethodDelete, "/api/v1/hosts/:id/apps/:name", "app_uninstall", "", "", "", "卸载应用"},
		{http.MethodPost, "/api/v1/hosts/:id/docker/install-script", "docker_install", "", "", audit.RiskHigh, "一键安装 Docker"},
		{http.MethodPost, "/api/v1/hosts/:id/traffic/correct", "traffic_correct", "host", "id", "", "校正主机月流量"},
		// Terminal: closing a live session kills the shell, so it is high-risk.
		{http.MethodDelete, "/api/v1/terminals/:sid", "terminal_close", "session", "sid", audit.RiskHigh, "关闭终端会话"},
		{http.MethodPut, "/api/v1/me/settings", "user_settings_update", "", "", "", "更新个人设置"},
		{http.MethodPut, "/api/v1/settings", "system_settings_update", "", "", "", "更新系统设置"},
		// Control-plane backup / restore: a restore rewrites the whole dataset,
		// so it is recorded as a high-risk action.
		{http.MethodPost, "/api/v1/system/backup", "system_backup", "", "", "", "创建控制端备份"},
		{http.MethodDelete, "/api/v1/system/backups/:name", "system_backup_delete", "", "", audit.RiskHigh, "删除控制端备份"},
		{http.MethodPost, "/api/v1/system/backups/:name/restore", "system_restore", "", "", audit.RiskHigh, "从备份恢复控制端数据"},
		{http.MethodPost, "/api/v1/system/restore", "system_restore", "", "", audit.RiskHigh, "从备份恢复控制端数据"},
		{http.MethodPut, "/api/v1/system/backups/policy", "system_backup_policy", "system", "", audit.RiskMedium, "保存控制端自动备份策略"},
		{http.MethodDelete, "/api/v1/system/restore/pending", "system_restore_cancel", "system", "", audit.RiskHigh, "取消待应用的控制端恢复"},
		// App lifecycle (Dokploy-style): deploy/rollback/start/stop/restart
		// change the running state, so they are high-risk.
		{http.MethodPost, "/api/v1/apps", "app_create", "app", "", "", "创建应用"},
		{http.MethodPut, "/api/v1/apps/:id", "app_update", "app", "id", "", "更新应用配置"},
		{http.MethodDelete, "/api/v1/apps/:id", "app_delete", "app", "id", audit.RiskHigh, "删除应用"},
		{http.MethodPost, "/api/v1/apps/:id/deploy", "app_deploy", "app", "id", audit.RiskHigh, "部署应用"},
		{http.MethodPost, "/api/v1/apps/:id/upgrade", "app_upgrade", "app", "id", audit.RiskHigh, "升级应用"},
		{http.MethodPost, "/api/v1/apps/:id/deployments/cancel", "app_deploy_cancel", "app", "id", audit.RiskHigh, "终止进行中的部署任务"},
		{http.MethodPost, "/api/v1/apps/:id/rollback", "app_rollback", "app", "id", audit.RiskHigh, "回滚应用到上一版本"},
		{http.MethodPost, "/api/v1/apps/:id/stop", "app_stop", "app", "id", audit.RiskHigh, "停止应用"},
		{http.MethodPost, "/api/v1/apps/:id/start", "app_start", "app", "id", audit.RiskHigh, "启动应用"},
		{http.MethodPost, "/api/v1/apps/:id/restart", "app_restart", "app", "id", audit.RiskHigh, "重启应用"},
		// GitHub App integration: App-level push events replace per-repo webhooks.
		{http.MethodPost, "/api/v1/github-app/manifest", "github_app_manifest", "system", "", audit.RiskLow, "生成 GitHub App 创建清单"},
		{http.MethodPost, "/api/v1/github-app/manifest/exchange", "github_app_config", "system", "", audit.RiskHigh, "保存 GitHub App 配置"},
		{http.MethodPost, "/api/v1/github-app/config", "github_app_config", "system", "", audit.RiskHigh, "保存 GitHub App 配置"},
		{http.MethodDelete, "/api/v1/github-app", "github_app_disconnect", "system", "", audit.RiskHigh, "断开 GitHub App"},
		{http.MethodPost, "/api/v1/github-app/installations/sync", "github_app_install_sync", "system", "", "", "同步 GitHub App 安装"},
		{http.MethodPost, "/api/v1/apps/:id/actions/setup", "app_actions_setup", "app", "id", audit.RiskHigh, "推送 GitHub Actions 工作流与密钥到仓库"},
		// Headscale pre-auth key generation mints a network credential inside the
		// app container (users create + preauthkeys create) — high-risk.
		{http.MethodPost, "/api/v1/apps/:id/headscale/preauthkey", "app_headscale_preauthkey", "app", "id", audit.RiskHigh, "生成 Headscale 预授权密钥"},
		{http.MethodPost, "/api/v1/apps/:id/headscale/preauthkey/apply", "app_headscale_preauthkey_apply", "app", "id", audit.RiskHigh, "写入组网预设 Auth Key"},
		// Cross-host service migration: moves the app (and optionally its
		// volumes, via S3) to another host and reroutes traffic — high-risk.
		{http.MethodPost, "/api/v1/apps/:id/migrate", "app_migrate", "app", "id", audit.RiskHigh, "迁移应用"},
		// App volume backup/restore: a restore stops the app container and
		// overwrites live volume data, so it is high-risk like the container
		// lifecycle actions above.
		{http.MethodPost, "/api/v1/apps/:id/volume-backups", "app_volume_backup", "app", "id", "", "备份应用挂载卷数据"},
		{http.MethodPost, "/api/v1/apps/:id/volume-backups/:archiveID/restore", "app_volume_restore", "app", "id", audit.RiskHigh, "恢复应用挂载卷数据"},
		{http.MethodPost, "/api/v1/apps/:id/volume-backups/upload-scan", "app_volume_upload_scan", "app", "id", audit.RiskMedium, "上传备份文件并识别目标挂载卷"},
		{http.MethodPost, "/api/v1/apps/:id/volume-backups/upload-commit", "app_volume_upload_restore", "app", "id", audit.RiskHigh, "确认上传备份文件并恢复应用挂载卷数据"},
		{http.MethodDelete, "/api/v1/apps/:id/volume-backups/:archiveID", "app_volume_backup_delete", "app", "id", audit.RiskHigh, "删除应用挂载卷备份归档"},
		// Reverse-proxy domain binding: traffic-affecting, high-risk.
		{http.MethodPut, "/api/v1/apps/:id/proxy", "app_proxy_bind", "app", "id", audit.RiskHigh, "绑定反代域名"},
		{http.MethodDelete, "/api/v1/apps/:id/proxy", "app_proxy_unbind", "app", "id", audit.RiskHigh, "解绑反代域名"},
		// Certificate hub: key material is sensitive.
		{http.MethodPut, "/api/v1/certs/config", "cert_config_update", "cert", "", "", "更新证书 DNS 自动验证配置"},
		{http.MethodPost, "/api/v1/certs/accounts", "cert_account_create", "cert", "", "", "添加 ACME 账户"},
		{http.MethodPut, "/api/v1/certs/accounts/:id", "cert_account_update", "cert", "id", "", "更新 ACME 账户"},
		{http.MethodDelete, "/api/v1/certs/accounts/:id", "cert_account_delete", "cert", "id", audit.RiskHigh, "删除 ACME 账户"},
		// EAB HMAC key reveal in the account dialog: same convention as the
		// cert private key / AI API key reveals — adminOnly + high risk, one
		// audit row per view. Routine responses only ever carry the mask.
		{http.MethodPost, "/api/v1/certs/accounts/:id/key", "cert_account_key_reveal", "cert", "id", audit.RiskHigh, "查看 ACME 账户 EAB HMAC Key 明文"},
		{http.MethodPost, "/api/v1/certs/issue", "cert_issue", "cert", "", audit.RiskHigh, "签发证书"},
		{http.MethodPost, "/api/v1/certs/merge", "cert_merge", "cert", "", audit.RiskHigh, "合并签发多张证书"},
		{http.MethodPost, "/api/v1/certs/manual/:id/confirm", "cert_manual_dns_confirm", "cert", "id", audit.RiskHigh, "确认手动 DNS-01 解析并继续签发"},
		{http.MethodDelete, "/api/v1/certs/manual/:id", "cert_manual_dns_cancel", "cert", "id", audit.RiskHigh, "取消手动 DNS-01 签发订单"},
		{http.MethodPost, "/api/v1/certs/import", "cert_import", "cert", "", audit.RiskHigh, "导入已有证书"},
		{http.MethodPost, "/api/v1/certs/:id/renew", "cert_renew", "cert", "id", audit.RiskHigh, "续期证书"},
		{http.MethodPost, "/api/v1/certs/:id/reissue", "cert_reissue", "cert", "id", audit.RiskHigh, "按新配置重新签发证书"},
		// Remark edits are metadata-only, so the empty risk normalizes to
		// medium in the middleware (same convention as cert_config_update).
		{http.MethodPut, "/api/v1/certs/:id/remark", "cert_remark", "cert", "id", "", "编辑证书备注"},
		// Private-key reveal in the cert detail dialog: same convention as the
		// AI API key reveal — adminOnly + high risk, one audit row per view.
		{http.MethodPost, "/api/v1/certs/:id/key", "cert_key_reveal", "cert", "id", audit.RiskHigh, "查看证书私钥明文"},
		// Credential secret reveal: same admin-only + high-risk convention as
		// the cert private key / AI API key reveals; routine responses stay
		// masked. POST because the shared audit middleware skips GET, and every
		// reveal must leave one audit row.
		{http.MethodPost, "/api/v1/vault/credentials/:id/secret", "vault_secret_reveal", "credential", "id", audit.RiskHigh, "查看凭据密钥明文"},
		{http.MethodDelete, "/api/v1/certs/:id", "cert_delete", "cert", "id", audit.RiskHigh, "删除证书"},
		// File management on hosts: removal is destructive.
		{http.MethodPost, "/api/v1/hosts/:id/files/mkdir", "file_mkdir", "host", "id", "", "新建目录"},
		{http.MethodPost, "/api/v1/hosts/:id/files/move", "file_move", "host", "id", "", "移动/重命名文件"},
		{http.MethodPost, "/api/v1/hosts/:id/files/copy", "file_copy", "host", "id", "", "复制文件"},
		{http.MethodPost, "/api/v1/hosts/:id/files/chmod", "file_chmod", "host", "id", "", "修改文件权限"},
		{http.MethodPost, "/api/v1/hosts/:id/files/compress", "file_compress", "host", "id", "", "压缩文件"},
		{http.MethodDelete, "/api/v1/hosts/:id/files", "file_remove", "host", "id", audit.RiskHigh, "删除文件"},
		{http.MethodPost, "/api/v1/hosts/:id/files/upload", "file_upload", "host", "id", "", "上传文件"},
		// Security scan trigger: active probing on the host.
		{http.MethodPost, "/api/v1/hosts/:id/scans", "scan_trigger", "host", "id", "", "触发安全扫描"},
		// Snapshot / backup jobs: a restore overwrites live data.
		{http.MethodPost, "/api/v1/backups/jobs", "backup_job_create", "backup", "", "", "创建备份任务"},
		{http.MethodPut, "/api/v1/backups/jobs/:id", "backup_job_update", "backup", "id", "", "更新备份任务"},
		{http.MethodDelete, "/api/v1/backups/jobs/:id", "backup_job_delete", "backup", "id", audit.RiskHigh, "删除备份任务"},
		{http.MethodPost, "/api/v1/backups/jobs/:id/run", "backup_job_run", "backup", "id", "", "立即执行备份任务"},
		{http.MethodPost, "/api/v1/backups/jobs/:id/archives/:archiveID/restore", "backup_archive_restore", "backup", "archiveID", audit.RiskHigh, "从归档恢复数据"},
		{http.MethodDelete, "/api/v1/backups/jobs/:id/archives/:archiveID", "backup_archive_delete", "backup", "archiveID", audit.RiskHigh, "删除备份归档"},
		{http.MethodPost, "/api/v1/backups/s3-targets", "backup_s3_create", "backup", "", "", "添加 S3 备份目标"},
		{http.MethodPut, "/api/v1/backups/s3-targets/:id", "backup_s3_update", "backup", "id", "", "更新 S3 备份目标"},
		{http.MethodDelete, "/api/v1/backups/s3-targets/:id", "backup_s3_delete", "backup", "id", audit.RiskHigh, "删除 S3 备份目标"},
		{http.MethodPost, "/api/v1/backups/s3-targets/:id/test", "backup_s3_test", "backup", "id", audit.RiskLow, "测试 S3 备份目标连通性"},
		// Host groups + per-group grants: authorization changes are high-risk.
		{http.MethodPost, "/api/v1/groups", "group_create", "group", "", "", "创建分组"},
		{http.MethodPatch, "/api/v1/groups/:id", "group_update", "group", "id", "", "更新分组"},
		{http.MethodDelete, "/api/v1/groups/:id", "group_delete", "group", "id", audit.RiskHigh, "删除分组"},
		{http.MethodPost, "/api/v1/groups/:id/users", "group_grant", "group", "id", audit.RiskHigh, "授权用户访问分组"},
		{http.MethodDelete, "/api/v1/groups/:id/users/:username", "group_revoke", "group", "id", audit.RiskHigh, "移除用户的分组授权"},
		// Saved-command library.
		{http.MethodPost, "/api/v1/commands", "command_create", "command", "", "", "新建常用命令"},
		{http.MethodPatch, "/api/v1/commands/:id", "command_update", "command", "id", "", "更新常用命令"},
		{http.MethodDelete, "/api/v1/commands/:id", "command_delete", "command", "id", audit.RiskHigh, "删除常用命令"},
		// Alerts: rules/webhook changes and event evidence destruction.
		{http.MethodPost, "/api/v1/alerts/rules", "alert_rule_create", "alert", "", "", "创建告警规则"},
		{http.MethodPut, "/api/v1/alerts/rules/:id", "alert_rule_update", "alert", "id", "", "更新告警规则"},
		{http.MethodDelete, "/api/v1/alerts/rules/:id", "alert_rule_delete", "alert", "id", audit.RiskHigh, "删除告警规则"},
		{http.MethodPost, "/api/v1/alerts/events/ack-all", "alert_events_ack_all", "alert", "", audit.RiskLow, "全部确认告警"},
		{http.MethodPost, "/api/v1/alerts/events/:id/ack", "alert_event_ack", "alert", "id", audit.RiskLow, "确认告警"},
		{http.MethodDelete, "/api/v1/alerts/events/:id", "alert_event_delete", "alert", "id", audit.RiskHigh, "删除告警"},
		{http.MethodDelete, "/api/v1/alerts/events", "alert_events_clear", "alert", "", audit.RiskHigh, "清空告警记录"},
		{http.MethodPut, "/api/v1/alerts/webhook", "alert_webhook_update", "alert", "", "", "更新告警 Webhook 通知"},
		{http.MethodPost, "/api/v1/alerts/webhook/test", "alert_webhook_test", "alert", "", audit.RiskLow, "测试告警 Webhook 通知"},
		{http.MethodPut, "/api/v1/alerts/scenarios", "alert_scenarios_update", "alert", "", "", "更新消息订阅设置"},
		// AI assistant config: model/endpoint credentials.
		{http.MethodPut, "/api/v1/ai/config", "ai_config_update", "system", "", "", "更新 AI 模型配置"},
		{http.MethodPost, "/api/v1/ai/config/key", "ai_config_key_reveal", "system", "", audit.RiskHigh, "查看 AI API Key 明文"},
	}
}

// deriveMutationAction maps an HTTP method + gin route pattern to a concrete
// audit action name.
func deriveMutationAction(method, pattern string) (mutationRule, bool) {
	for _, r := range deriveAllMutationRules() {
		if method == r.method && pattern == r.pattern {
			return r, true
		}
	}
	// Vault credential mutations share one pattern family. Target type is
	// pinned so a credential ID is not mislabelled as a host by the legacy
	// param heuristic; the action keeps create/update/delete distinguishable.
	if strings.HasPrefix(pattern, "/api/v1/vault") {
		desc := "凭证库操作"
		switch method {
		case http.MethodPost:
			desc = "新增凭据"
		case http.MethodPut:
			desc = "更新凭据"
		case http.MethodDelete:
			desc = "删除凭据"
		}
		return mutationRule{
			method: method, pattern: pattern, action: "vault_op",
			targetType: "credential", targetParam: "id",
			risk: audit.RiskHigh, desc: desc,
		}, true
	}
	return mutationRule{}, false
}

// ---- Sessions / Audit ------------------------------------------------

func (h *handlers) listSessions(c *gin.Context) {
	if h.sess == nil {
		c.JSON(http.StatusOK, gin.H{"data": []any{}, "total": 0})
		return
	}
	list := h.sess.List()
	total := len(list)
	// Optional paging. Without page_size the full list is returned, so existing
	// callers keep working; total always reports the unpaged count so the client
	// can render a page count.
	offset, _ := strconv.Atoi(c.Query("offset"))
	pageSize, _ := strconv.Atoi(c.Query("page_size"))
	if pageSize > 0 {
		if offset < 0 {
			offset = 0
		}
		if offset > total {
			offset = total
		}
		end := offset + pageSize
		if end > total {
			end = total
		}
		list = list[offset:end]
	}
	c.JSON(http.StatusOK, gin.H{"data": list, "total": total})
}

func (h *handlers) getSession(c *gin.Context) {
	if h.sess == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	sess, ok := h.sess.Get(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": sess})
}

// getRecording fetches the asciinema cast file for a session. If the recording
// is already cached locally, it's served directly; otherwise the server pulls
// it from the agent via the file-read channel (agent writes cast files to its
// temp dir as <session_id>.cast).
func (h *handlers) getRecording(c *gin.Context) {
	if h.sess == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	sid := c.Param("id")
	sess, ok := h.sess.Get(sid)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}

	// Serve cached recording if available.
	if path := h.sess.RecordingPath(sid); path != "" {
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			normalized := normalizeCastRecording(raw, sess.Duration)
			c.Data(http.StatusOK, "application/json", normalized)
			return
		}
	}

	// Fetch from agent: the agent records to <recordDir>/<sid>.cast. We request
	// it via the file-read mechanism, but the agent's record dir is not a known
	// path to the caller. Instead, we send a FileOp read with a sentinel path
	// that the agent interprets as "send my recording for this session".
	hub := h.reg.Hub(sess.AgentID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline, recording not cached"})
		return
	}

	// Read the cast file from the agent. The agent's shell manager writes to
	// recordDir/<sid>.cast. We don't know the absolute path on the agent, so
	// we use a special protocol: send FileOp with op="read" and a path that
	// starts with "watchman-record:" — the agent's file handler recognizes this
	// prefix and resolves it to the recording directory.
	opID := randomToken(8)
	type chunkOrAck struct {
		chunk *agentpb.FileChunk
		ack   *agentpb.Ack
	}
	resultCh := make(chan chunkOrAck, 32)
	hub.SetRespHandler(opID, func(msg *agentpb.AgentMessage) {
		if msg == nil {
			resultCh <- chunkOrAck{}
			return
		}
		if fc := msg.GetFileChunk(); fc != nil {
			resultCh <- chunkOrAck{chunk: fc}
			return
		}
		if ack := msg.GetAck(); ack != nil {
			resultCh <- chunkOrAck{ack: ack}
		}
	})
	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_FileOp{
			FileOp: &agentpb.FileOp{
				OpId: opID,
				Op:   "read",
				Path: "watchman-record:" + sid,
			},
		},
	})

	// Collect chunks until EOF or an error Ack.
	var allData []byte
	timeout := time.After(15 * time.Second)
	defer hub.SetRespHandler(opID, nil)
loop:
	for {
		select {
		case r := <-resultCh:
			if r.ack != nil && !r.ack.GetOk() {
				c.JSON(http.StatusNotFound, gin.H{"error": r.ack.GetError()})
				return
			}
			if r.chunk != nil {
				allData = append(allData, r.chunk.GetData()...)
				if r.chunk.GetEof() {
					break loop
				}
			}
			// nil message (agent disconnected)
			if r.chunk == nil && r.ack == nil {
				break loop
			}
		case <-timeout:
			c.JSON(http.StatusGatewayTimeout, gin.H{"error": "recording fetch timeout"})
			return
		}
	}

	if len(allData) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "empty recording"})
		return
	}

	// Cache it.
	_ = h.sess.SaveRecording(sid, allData)
	normalized := normalizeCastRecording(allData, sess.Duration)
	c.Data(http.StatusOK, "application/json", normalized)
}

// normalizeCastRecording inspects an asciicast v2 file, ensures the header contains
// the session duration, and appends a closing event timestamp if missing, so the
// replay player's scrubber accurately covers the entire session lifetime rather
// than stopping after the last keyboard activity.
func normalizeCastRecording(raw []byte, durationSec int64) []byte {
	if len(raw) == 0 {
		return raw
	}
	lines := bytes.Split(raw, []byte("\n"))
	if len(lines) == 0 {
		return raw
	}

	// Parse header
	var header map[string]any
	if err := json.Unmarshal(lines[0], &header); err != nil {
		return raw
	}

	if durationSec > 0 {
		header["duration"] = float64(durationSec)
		if hb, err := json.Marshal(header); err == nil {
			lines[0] = hb
		}
	}

	// Find the timestamp of the last event
	var lastEventTime float64
	for i := len(lines) - 1; i >= 1; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var evt []any
		if err := json.Unmarshal(line, &evt); err == nil && len(evt) >= 2 {
			if t, ok := evt[0].(float64); ok {
				lastEventTime = t
				break
			}
		}
	}

	// If the recorded events cut off earlier than the session duration, append
	// an EOF close frame so the player timeline reaches the full duration.
	if durationSec > 0 && float64(durationSec) > lastEventTime {
		closeEvt := []any{float64(durationSec), "o", ""}
		if cb, err := json.Marshal(closeEvt); err == nil {
			// Find trailing non-empty line
			var filtered [][]byte
			for _, l := range lines {
				if len(bytes.TrimSpace(l)) > 0 {
					filtered = append(filtered, l)
				}
			}
			filtered = append(filtered, cb)
			return append(bytes.Join(filtered, []byte("\n")), '\n')
		}
	}

	return raw
}

func (h *handlers) deleteSession(c *gin.Context) {
	if h.sess == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	sid := c.Param("id")
	if err := h.sess.Delete(sid); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// Deleting a recording destroys audit evidence: always log it.
	h.recordAudit(c, "session_delete", "session", sid, "删除会话/录像", audit.RiskHigh, audit.ResultSuccess)
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// closeTerminal force-closes a live terminal session: it ends the audit
// record, drops the WS hub (attached browsers get the ended frame), tells the
// agent to close the PTY and forgets the session mapping. It is the explicit
// close the audit page offers for live sessions — a normal tab close still
// goes through the WS disconnect + grace period and never calls this, so
// closing your own tab cannot cut off a shared viewer. Only the session
// operator or an admin may close a session; a never-attached session (no
// record, only a mapping) is cleaned up the same way.
func (h *handlers) closeTerminal(c *gin.Context) {
	sid := c.Param("sid")
	agentID := ""
	operator := ""
	if info, ok := ws.LookupSessionInfo(sid); ok {
		agentID = info.AgentID
		operator = info.Operator
	}
	if h.sess != nil {
		if sess, ok := h.sess.Get(sid); ok {
			if agentID == "" {
				agentID = sess.AgentID
			}
			if operator == "" {
				operator = sess.Operator
			}
		}
	}
	if agentID == "" && operator == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
		return
	}
	caller := auth.Username(c)
	if operator != "" && caller != operator && auth.RoleOf(c) != auth.RoleAdmin {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the session operator or an admin can close it"})
		return
	}
	closed := ws.CloseSession(sid)
	ws.UnregisterSession(sid)
	if h.sess != nil {
		h.sess.End(sid)
	}
	if closed && h.reg != nil {
		if hub := h.reg.Hub(agentID); hub != nil {
			hub.SetTermHandler(sid, nil)
			hub.Send(&agentpb.ServerMessage{
				Payload: &agentpb.ServerMessage_TermClose{TermClose: &agentpb.TerminalClose{SessionId: sid}},
			})
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "closed": closed})
}

// versionInfo exposes build metadata and the agent-upgrade source of
// truth: which agent version upgrades target, whether it comes from the
// release manifest, and the public key agents can pin (-upgrade-pubkey)
// to verify upgrade signatures.
func (h *handlers) versionInfo(c *gin.Context) {
	panelTZ := ""
	if h.settings != nil {
		panelTZ = h.settings.Timezone()
	}
	publicBase, _ := settings.RequestBaseURL(c, h.settings)
	c.JSON(http.StatusOK, gin.H{
		"server_version":       version.Get(),
		"server_commit":        version.Commit,
		"build_time":           version.BuildTime,
		"agent_target_version": agentTargetVersion(),
		"agent_manifest":       agentRelease != nil,
		"upgrade_pubkey":       UpgradePubKeyHex,
		"public_url":           publicBase,
		// Panel timezone (IANA name) so every client renders times in the
		// same zone; "" = clients fall back to their local timezone.
		"timezone": panelTZ,
	})
}

// ---- Helpers ---------------------------------------------------------

func (h *handlers) toDTO(a *rpc.Agent) HostDTO {
	tags := a.Tags
	if tags == nil {
		tags = []string{}
	}
	groups := a.Groups
	if groups == nil {
		groups = []string{}
	}
	targetVer := agentTargetVersion()
	dto := HostDTO{
		ID:                   a.ID,
		Hostname:             a.Hostname,
		OS:                   a.OS,
		Arch:                 a.Arch,
		Distro:               a.Distro,
		Version:              a.Version,
		AgentLatestVersion:   targetVer,
		AgentOutdated:        a.Status == "online" && a.Version != "" && a.Version != targetVer,
		Status:               a.Status,
		LastSeen:             a.LastSeen.Format("2006-01-02T15:04:05Z07:00"),
		Registered:           a.Registered.Format("2006-01-02T15:04:05Z07:00"),
		Groups:               groups,
		Tags:                 tags,
		Uptime:               a.Uptime,
		CPUCores:             a.CPUCores,
		MemTotal:             a.MemTotal,
		InternalIP:           a.InternalIP,
		PublicIP:             a.PublicIP,
		IPv6Addrs:            a.IPv6Addrs,
		Location:             a.Location,
		ServerAddr:           a.ServerAddr,
		RedirectFailedTarget: a.RedirectFailedTarget,
		Price:                a.Price,
		Currency:             a.Currency,
		BillingCycle:         a.BillingCycle,
		ExpiresAt:            a.ExpiresAt,
		AutoRenewal:          a.AutoRenewal,
		TrafficLimitGB:       a.TrafficLimitGB,
		TrafficCalcType:      a.TrafficCalcType,
		TrafficResetDay:      a.TrafficResetDay,
		RenewalURL:           a.RenewalURL,
		ProbeEnabled:         a.ProbeEnabled,
		ProbeTargets:         panelProbeTargets(a),
		Notes:                a.Notes,
	}
	// Surface the real OS uptime and latest metrics
	live := false
	if hub := h.reg.Hub(a.ID); hub != nil {
		if m := hub.LastMetrics(); m != nil {
			live = true
			if m.GetUptime() > 0 {
				dto.Uptime = m.GetUptime()
			}
			if m.GetMemTotal() > 0 {
				dto.MemTotal = m.GetMemTotal()
			}
			dto.CpuModel = m.GetCpuModel()
			dto.Load1 = m.GetLoad1()
			dto.MonthRx = m.GetMonthRx()
			dto.MonthTx = m.GetMonthTx()
			if m.GetSwapTotal() > 0 {
				dto.SwapUsage = float64(m.GetSwapUsed()) / float64(m.GetSwapTotal()) * 100
			}
		}
	}
	if !live && h.metrics != nil {
		// Agent 离线或刚重连、尚无实时样本时，月流量不归零：回落到持久化
		// 指标里最近一点的当月累计值。超过当前计费周期起点的旧点不用，
		// 避免把上个月的用量算进这个月。
		if pt, ok := h.metrics.Latest(a.ID); ok && pt.Timestamp >= monthCycleStart(a.TrafficResetDay, time.Now()).Unix() {
			dto.MonthRx = pt.MonthRx
			dto.MonthTx = pt.MonthTx
		}
	}
	if upg := h.reg.GetAgentUpgrade(a.ID); upg != nil {
		if upg.Stage != "error" {
			dto.Upgrading = true
		}
		dto.UpgradeStage = upg.Stage
		dto.UpgradeTarget = upg.TargetVersion
		dto.UpgradeError = upg.Error
	}
	return dto
}

// monthCycleStart returns the start of the current billing cycle: the most
// recent date whose day-of-month is resetDay (1..28, clamped), at 00:00
// local time. When the reset day hasn't occurred yet this month, the cycle
// started on that day last month.
func monthCycleStart(resetDay int, now time.Time) time.Time {
	if resetDay < 1 {
		resetDay = 1
	}
	if resetDay > 28 {
		resetDay = 28
	}
	loc := now.Location()
	y, mo, d := now.Date()
	if d >= resetDay {
		return time.Date(y, mo, resetDay, 0, 0, 0, 0, loc)
	}
	prev := time.Date(y, mo, 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0)
	py, pmo, _ := prev.Date()
	return time.Date(py, pmo, resetDay, 0, 0, 0, 0, loc)
}

// panelProbeTargets returns the per-carrier probe targets shown in the host
// billing modal: the stored/effective targets when probing is on, otherwise
// the Zstatic defaults resolved from the host location — so the admin can
// see and edit what will be probed before switching the feature on.
func panelProbeTargets(a *rpc.Agent) map[string]string {
	if targets := rpc.EffectiveProbeTargets(a); targets != nil {
		return targets
	}
	return rpc.DefaultProbeTargets(a.Location)
}

func toDTO(a *rpc.Agent) HostDTO {
	tags := a.Tags
	if tags == nil {
		tags = []string{}
	}
	groups := a.Groups
	if groups == nil {
		groups = []string{}
	}
	targetVer := agentTargetVersion()
	return HostDTO{
		ID:                   a.ID,
		Hostname:             a.Hostname,
		OS:                   a.OS,
		Arch:                 a.Arch,
		Distro:               a.Distro,
		Version:              a.Version,
		AgentLatestVersion:   targetVer,
		AgentOutdated:        a.Status == "online" && a.Version != "" && a.Version != targetVer,
		Status:               a.Status,
		LastSeen:             a.LastSeen.Format("2006-01-02T15:04:05Z07:00"),
		Registered:           a.Registered.Format("2006-01-02T15:04:05Z07:00"),
		Groups:               groups,
		Tags:                 tags,
		Uptime:               a.Uptime,
		CPUCores:             a.CPUCores,
		MemTotal:             a.MemTotal,
		InternalIP:           a.InternalIP,
		PublicIP:             a.PublicIP,
		IPv6Addrs:            a.IPv6Addrs,
		Location:             a.Location,
		ServerAddr:           a.ServerAddr,
		RedirectFailedTarget: a.RedirectFailedTarget,
	}
}

func requestLogger(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		log.Debug("http",
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", c.Writer.Status(),
		)
	}
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// avoid unused import
var _ = fmt.Sprintf

// UpgradePayload defines the JSON body for uploading a new server binary.
type UpgradePayload struct {
	Data   string `json:"data"`   // Base64 encoded binary
	Sha256 string `json:"sha256"` // Optional expected SHA-256
}

// systemUpgrade accepts either a multipart/form-data upload or a base64-encoded binary,
// validates size, SHA-256 (if provided), ELF/PE format, and host architecture, executes
// a dry-run smoke test, and replaces the running watchman-server binary atomically.
func (h *handlers) systemUpgrade(c *gin.Context) {
	self, err := os.Executable()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	target, err := filepath.EvalSymlinks(self)
	if err != nil {
		target = self
	}

	dir := filepath.Dir(target)
	tmp := filepath.Join(dir, fmt.Sprintf("watchman-server.upgrade.%d", time.Now().UnixNano()))

	var fileSize int64
	var expectedSha string
	contentType := c.GetHeader("Content-Type")

	if strings.Contains(contentType, "multipart/form-data") {
		expectedSha = strings.TrimSpace(c.PostForm("sha256"))
		fileHeader, err := c.FormFile("file")
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请选择上传的文件: " + err.Error()})
			return
		}
		fileSize = fileHeader.Size
		src, err := fileHeader.Open()
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "打开上传文件失败: " + err.Error()})
			return
		}
		defer src.Close()

		dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("创建临时文件失败: %v", err)})
			return
		}

		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			_ = os.Remove(tmp)
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("写入文件失败: %v", err)})
			return
		}
		_ = dst.Close()
	} else {
		// Fallback: JSON base64
		var body UpgradePayload
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "无效的上传参数"})
			return
		}
		expectedSha = strings.TrimSpace(body.Sha256)
		raw, err := base64.StdEncoding.DecodeString(body.Data)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid base64 data"})
			return
		}
		fileSize = int64(len(raw))
		if err := os.WriteFile(tmp, raw, 0755); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("写入临时文件失败: %v", err)})
			return
		}
	}

	// 1. Calculate actual SHA-256 and verify against expected SHA-256 if provided
	actualSha, err := binval.FileSha256(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("计算二进制 SHA-256 失败: %v", err)})
		return
	}
	if expectedSha != "" && !strings.EqualFold(actualSha, expectedSha) {
		_ = os.Remove(tmp)
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("SHA-256 校验失败 (期望: %s, 实际: %s)，上传二进制可能已被篡改或不完整", expectedSha, actualSha)})
		return
	}

	// 2. Validate binary format and architecture compatibility
	if err := binval.ValidateFormat(tmp, runtime.GOOS, runtime.GOARCH, binval.MinServerBinarySize); err != nil {
		_ = os.Remove(tmp)
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("二进制格式/架构安全校验失败: %v", err)})
		return
	}

	// 3. Smoke-test dry run (-version) to verify runnability
	smokeOut, err := binval.SmokeTest(c.Request.Context(), tmp, runtime.GOOS, runtime.GOARCH, "watchman-server")
	if err != nil {
		_ = os.Remove(tmp)
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("二进制可执行性自检失败: %v", err)})
		return
	}

	// Safety backup of existing binary
	bakPath := filepath.Join(dir, fmt.Sprintf("watchman-server.bak.%d", time.Now().Unix()))
	_ = os.Rename(target, bakPath)

	// Atomic rename to replace the running binary
	if err := os.Rename(tmp, target); err != nil {
		// Rollback if possible
		_ = os.Rename(bakPath, target)
		_ = os.Remove(tmp)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("原子替换二进制失败: %v", err)})
		return
	}
	_ = os.Chmod(target, 0755)

	// Broadcast maintenance notice to all agents beforehand
	h.reg.BroadcastMaintenance("server_upgrade", 180)

	h.recordAudit(c, "update", "system", "server_binary",
		fmt.Sprintf("上传新版本控制端二进制并验证通过 (大小: %d 字节, SHA-256: %s, 自检: %s)", fileSize, actualSha, smokeOut),
		audit.RiskHigh, audit.ResultSuccess)

	c.JSON(http.StatusOK, gin.H{
		"ok":       true,
		"message":  "控制端二进制已通过格式、架构与运行自检，并成功安全替换！系统已向全网 Agent 下发维护预告，请点击平滑重启生效。",
		"path":     target,
		"size":     fileSize,
		"sha256":   actualSha,
		"bak_path": bakPath,
	})
}

// restartService restarts the control-plane process.
//
// Preferred path: `systemctl restart watchman-server`. The unit file written
// by install.sh carries Restart=always, but more importantly systemd enforces
// the stop with SIGKILL after TimeoutStopSec — so the restart is guaranteed
// even if the in-process graceful shutdown wedges (e.g. an old binary whose
// gRPC GracefulStop blocks forever on persistent agent streams; the process
// then never exits and a self-sent SIGINT alone would leave the panel dead).
//
// Fallback: when systemctl is unavailable or fails (non-systemd deployments,
// renamed units), send SIGINT to ourselves as before and rely on whatever
// supervisor is in place.
func restartService(log *slog.Logger) {
	go func() {
		time.Sleep(1 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "systemctl", "--no-block", "restart", "watchman-server").Run(); err != nil {
			if log != nil {
				log.Warn("systemctl restart failed, falling back to self SIGINT", "err", err)
			}
			if p, perr := os.FindProcess(os.Getpid()); perr == nil {
				_ = p.Signal(os.Interrupt)
			}
			return
		}
		if log != nil {
			log.Info("systemctl restart watchman-server issued")
		}
	}()
}

// systemRestart initiates graceful server restart under systemd / supervisor.
func (h *handlers) systemRestart(c *gin.Context) {
	h.reg.BroadcastMaintenance("server_restart", 120)
	h.recordAudit(c, "restart", "system", "watchman-server",
		"触发控制端平滑重启流程 (maintenance handshake)",
		audit.RiskHigh, audit.ResultSuccess)

	c.JSON(http.StatusOK, gin.H{
		"ok":      true,
		"message": "已广播停机维护预告，正在触发控制端平滑重载...",
	})

	restartService(h.log)
}

// checkUpdate queries GitHub Releases to determine whether an update is available.
func (h *handlers) checkUpdate(c *gin.Context) {
	force := c.Query("force") == "true" || c.Query("force") == "1"
	joinBeta := false
	if h.settings != nil {
		joinBeta = h.settings.JoinBetaProgram()
	}
	if betaParam := c.Query("beta"); betaParam != "" {
		joinBeta = betaParam == "true" || betaParam == "1"
	}

	info, err := release.CheckUpdate(c.Request.Context(), version.Get(), joinBeta, force)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "检查更新失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, info)
}

// onlineUpgrade downloads the official release package matching target_version or latest,
// verifies SHA-256 against CHECKSUMS.txt, extracts and replaces watchman-server,
// updates manifest.json and agent binaries, broadcasts maintenance, and restarts.
func (h *handlers) onlineUpgrade(c *gin.Context) {
	var body struct {
		TargetVersion string `json:"target_version"`
	}
	_ = c.ShouldBindJSON(&body)

	joinBeta := false
	if h.settings != nil {
		joinBeta = h.settings.JoinBetaProgram()
	}

	// Retrieve release info (force refresh to ensure latest download URL and checksums).
	info, err := release.CheckUpdate(c.Request.Context(), version.Get(), joinBeta, true)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "获取最新版本信息失败: " + err.Error()})
		return
	}

	if body.TargetVersion != "" && body.TargetVersion != info.LatestVersion {
		info.LatestVersion = body.TargetVersion
	}

	if info.AssetURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("未找到适用于当前系统/架构 (%s/%s) 的官方安装包", runtime.GOOS, runtime.GOARCH)})
		return
	}

	mPath := ManifestPath()
	if err := release.PerformOnlineUpgrade(c.Request.Context(), info.AssetURL, info.ChecksumsURL, info.LatestVersion, h.reg, mPath); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("在线升级失败: %v", err)})
		return
	}

	h.recordAudit(c, "upgrade", "system", "watchman-server",
		fmt.Sprintf("控制端一键在线升级至 %s (渠道: %s)", info.LatestVersion, info.Channel),
		audit.RiskHigh, audit.ResultSuccess)

	c.JSON(http.StatusOK, gin.H{
		"ok":             true,
		"message":        fmt.Sprintf("控制端已成功下载并升级至 %s，正在触发平滑重载...", info.LatestVersion),
		"target_version": info.LatestVersion,
	})

	restartService(h.log)
}

// upgradeAgentsBatch pushes an upgrade to several hosts at once. Every target
// gets a maintenance window first so the restart does not page anyone.
func (h *handlers) upgradeAgentsBatch(c *gin.Context) {
	var body struct {
		HostIDs []string `json:"host_ids"` // optional; empty = all outdated online hosts
		Force   bool     `json:"force"`    // re-push even to hosts already on the current version
	}
	_ = c.ShouldBindJSON(&body)

	allAgents := h.reg.ListAgents()
	var targets []*rpc.Agent

	if len(body.HostIDs) > 0 {
		targetMap := make(map[string]bool)
		for _, id := range body.HostIDs {
			targetMap[id] = true
		}
		for _, a := range allAgents {
			if targetMap[a.ID] && a.Status == "online" {
				targets = append(targets, a)
			}
		}
	} else {
		for _, a := range allAgents {
			// Force is needed for dev builds, where every binary reports the
			// same version and nothing would ever look outdated.
			if a.Status != "online" {
				continue
			}
			if body.Force || a.Version != agentTargetVersion() {
				targets = append(targets, a)
			}
		}
	}

	if len(targets) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"ok":      true,
			"message": "没有需要升级的在线 Agent 主机",
			"count":   0,
		})
		return
	}

	// Agent-facing download base: the shared panel-URL resolver (bound panel
	// domain → this request's address).
	downloadBase, _ := settings.RequestBaseURL(c, h.settings)

	dispatched := make([]string, 0, len(targets))
	shaCache := make(map[string]string)
	targetVersion := agentTargetVersion()
	for _, a := range targets {
		hub := h.reg.Hub(a.ID)
		if hub == nil {
			continue
		}

		// Suppress offline/online alert noise during the upgrade
		if h.alertMon != nil {
			h.alertMon.SetHostMaintenance(a.ID, 180*time.Second, "agent_upgrade")
		}
		h.reg.SetAgentUpgrading(a.ID, targetVersion)

		osName := strings.ToLower(a.OS)
		if osName == "" {
			osName = "linux"
		}
		archName := strings.ToLower(a.Arch)
		if archName == "" {
			archName = "amd64"
		}
		binaryURL := fmt.Sprintf("%s/api/v1/agent/binary?os=%s&arch=%s", downloadBase, osName, archName)

		key := osName + "/" + archName
		sha256Val, ok := shaCache[key]
		if !ok {
			// Prefer the release manifest: its sha256 matches the binaries
			// in /opt/watchman/bin that /api/v1/agent/binary serves.
			if sum, ok := manifestAgentSha256(osName, archName); ok {
				sha256Val = sum
			} else if sha, err := install.AgentBinarySha256("", osName, archName); err == nil {
				sha256Val = sha
			} else {
				h.log.Warn("batch upgrade: binary sha256 not found for agent", "agent_id", a.ID, "os", osName, "arch", archName, "err", err)
			}
			shaCache[key] = sha256Val
		}
		sig := signUpgrade(targetVersion, sha256Val)

		hub.Send(&agentpb.ServerMessage{
			Payload: &agentpb.ServerMessage_Upgrade{
				Upgrade: &agentpb.UpgradeRequest{
					Version:   targetVersion,
					Url:       binaryURL,
					Sha256:    sha256Val,
					Signature: sig,
				},
			},
		})
		dispatched = append(dispatched, a.Hostname)
	}

	h.recordAudit(c, "batch_upgrade", "system", "agents",
		fmt.Sprintf("批量升级 %d 台在线 Agent 到最新版本 %s", len(dispatched), targetVersion),
		audit.RiskMedium, audit.ResultSuccess)

	c.JSON(http.StatusOK, gin.H{
		"ok":      true,
		"message": fmt.Sprintf("已成功向 %d 台主机下发升级任务，已自动开启 3 分钟维护静默期", len(dispatched)),
		"count":   len(dispatched),
		"hosts":   dispatched,
	})
}

func truncateCmd(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}

// commandBlockCooldown collapses repeated blocks of the same command by the
// same user into a single notification window. Without it a retry loop or a
// batch push against many hosts floods the message centre and the webhook;
// the audit trail still records every single block.
const commandBlockCooldown = 10 * time.Minute

// commandBlockDedupKey identifies one (user, scope, command) triple. The
// command is hashed so an arbitrarily long command cannot bloat the key.
func commandBlockDedupKey(username, scope, command string) string {
	sum := sha256.Sum256([]byte(command))
	return "cmd-block:" + username + ":" + scope + ":" + hex.EncodeToString(sum[:8])
}
