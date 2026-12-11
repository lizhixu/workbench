// Package main is the watchman control server entrypoint.
//
// It starts the gRPC server (agents dial in) on -grpc and the REST/WS HTTP
// server (browsers connect) on -http, with the embedded Web console served
// directly from the binary (no nginx required).
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"watchman/internal/version"
	"watchman/proto/agentpb"
	"watchman/server/internal/ai"
	"watchman/server/internal/alert"
	"watchman/server/internal/api"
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
	"watchman/server/internal/session"
	"watchman/server/internal/settings"
	"watchman/server/internal/snapshots"
	"watchman/server/internal/vault"
	"watchman/server/internal/ws"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
)

func main() {
	startedAt := time.Now()
	grpcAddr := flag.String("grpc", ":9090", "gRPC listen address (agents)")
	opGRPCAddr := flag.String("opgrpc", "", "operator tunnel gRPC listen address (watchmanctl data plane; empty = disabled, requires -tls-cert/-tls-key)")
	httpAddr := flag.String("http", ":18080", "HTTP listen address (browsers)")
	dataDir := flag.String("data", "./data", "data directory (users.json, sessions, etc.)")
	jwtKey := flag.String("jwt-key", "", "JWT signing key (random if empty)")
	vaultPass := flag.String("vault-pass", "", "Passphrase for credential vault encryption (random if empty)")
	aiURL := flag.String("ai-url", "", "LLM endpoint URL (Ollama: http://localhost:11434, vLLM: http://localhost:8000/v1)")
	aiModel := flag.String("ai-model", "qwen2.5:14b", "LLM model name")
	aiKey := flag.String("ai-key", "", "LLM API key (for vLLM/OpenAI-compatible; empty for Ollama)")
	wsOrigins := flag.String("ws-origins", "", "comma-separated extra browser origins allowed to open WebSocket sessions (same-origin and loopback are always allowed; \"*\" disables the check)")
	manifestPath := flag.String("manifest", "/opt/watchman/manifest.json", "release manifest (deployed by install.sh); source of truth for agent upgrades")
	publicURL := flag.String("public-url", "", "deprecated and ignored; the bound panel domain is the only configured address source (系统设置 → 面板域名与证书)")
	tlsCert := flag.String("tls-cert", "", "TLS certificate for gRPC (empty = insecure)")
	tlsKey := flag.String("tls-key", "", "TLS private key for gRPC")
	httpTLS := flag.Bool("http-tls", false, "serve HTTPS on -http using -tls-cert/-tls-key")
	resetSecureEntry := flag.Bool("reset-secure-entry", false, "lockout recovery: disable the secure entry (安全入口) by flipping security.secure_entry_enabled to false in -data, then exit")
	resetPanelSSL := flag.Bool("reset-panel-ssl", false, "lockout recovery: disable panel SSL/HTTPS by flipping security.panel_ssl_enabled and security.panel_force_https to false in -data, then exit")
	resetPanelDomain := flag.Bool("reset-panel-domain", false, "lockout recovery: unbind the panel domain (binding a domain auto-enables strict domain check) by clearing security.panel_domain in -data, then exit")
	resetPanelPort := flag.Bool("reset-panel-port", false, "lockout recovery: drop the console-configured panel port (security.panel_http_port) so the panel follows the -http flag again, then exit")
	showVersion := flag.Bool("version", false, "print watchman-server version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("watchman-server %s (commit %s, built %s)\n", version.Get(), version.Commit, version.BuildTime)
		os.Exit(0)
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(log)

	// Secure-entry lockout recovery: runs before any other init and exits.
	if *resetSecureEntry {
		st, err := settings.NewStore(*dataDir, log)
		if err != nil {
			log.Error("settings store init", "err", err)
			os.Exit(1)
		}
		if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
			"security.secure_entry_enabled": json.RawMessage("false"),
		}); err != nil {
			log.Error("reset secure entry", "err", err)
			os.Exit(1)
		}
		log.Info("secure entry disabled; restart watchman-server to apply, panel login is open again")
		os.Exit(0)
	}

	// Panel SSL lockout recovery: runs before any other init and exits.
	if *resetPanelSSL {
		st, err := settings.NewStore(*dataDir, log)
		if err != nil {
			log.Error("settings store init", "err", err)
			os.Exit(1)
		}
		if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
			"security.panel_ssl_enabled": json.RawMessage("false"),
			"security.panel_force_https": json.RawMessage("false"),
		}); err != nil {
			log.Error("reset panel ssl", "err", err)
			os.Exit(1)
		}
		log.Info("panel SSL disabled and force HTTPS turned off; restart watchman-server to apply, HTTP login is restored")
		os.Exit(0)
	}

	// Panel domain lockout recovery: runs before any other init and exits.
	if *resetPanelDomain {
		st, err := settings.NewStore(*dataDir, log)
		if err != nil {
			log.Error("settings store init", "err", err)
			os.Exit(1)
		}
		if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
			"security.panel_domain":        json.RawMessage(`""`),
			"security.panel_extra_domains": json.RawMessage(`""`),
		}); err != nil {
			log.Error("reset panel domain", "err", err)
			os.Exit(1)
		}
		log.Info("panel domain unbound; panel SSL, force HTTPS and the certificate binding were cleared as well; restart watchman-server to apply, direct IP access is restored")
		os.Exit(0)
	}

	// Panel port lockout recovery: runs before any other init and exits. A
	// console-set port that the host cannot serve (firewall change, port taken
	// by another service) would otherwise be retried on every boot — the server
	// falls back to -http at startup, but dropping the setting is the durable
	// fix and keeps the console's reported port equal to what it serves.
	if *resetPanelPort {
		st, err := settings.NewStore(*dataDir, log)
		if err != nil {
			log.Error("settings store init", "err", err)
			os.Exit(1)
		}
		if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
			"security.panel_http_port": json.RawMessage("0"),
		}); err != nil {
			log.Error("reset panel port", "err", err)
			os.Exit(1)
		}
		log.Info("console-configured panel port cleared; the panel follows the -http flag again after restart")
		os.Exit(0)
	}

	// Apply a prepared restore before opening ANY business store or agent
	// listener. No old in-memory state can overwrite the restored generation.
	backupStore, err := backup.NewStore(*dataDir, log)
	if err != nil {
		log.Error("backup store init", "err", err)
		os.Exit(1)
	}
	if err := backupStore.ApplyPending(); err != nil {
		log.Error("restore startup transaction", "err", err)
		os.Exit(1)
	}
	keys, err := backup.EnsureServerSecrets(*dataDir, *jwtKey, *vaultPass)
	if err != nil {
		log.Error("server secrets init", "err", err)
		os.Exit(1)
	}
	*jwtKey, *vaultPass = keys.JWTKey, keys.VaultPass

	// TLS must be configured as a pair: half-configured TLS must not
	// silently fall back to plaintext.
	if (*tlsCert == "") != (*tlsKey == "") {
		log.Error("-tls-cert and -tls-key must be set together")
		os.Exit(1)
	}
	tlsEnabled := *tlsCert != ""

	// Browser origins allowed to open terminal/file WebSocket sessions.
	if *wsOrigins != "" {
		list := strings.Split(*wsOrigins, ",")
		ws.SetAllowedOrigins(list)
		log.Info("ws extra allowed origins", "origins", list)
	}

	// Release manifest: the source of truth for agent upgrades (target
	// version + per-arch sha256). Absent in dev; then the server falls
	// back to its own build version.
	api.SetManifestPath(*manifestPath)
	if m, err := release.Load(*manifestPath); err != nil {
		log.Warn("release manifest not loaded, agent upgrades fall back to server build version", "path", *manifestPath, "err", err)
	} else {
		api.SetAgentRelease(m)
		log.Info("release manifest loaded", "agent_version", m.Version, "commit", m.Commit)
	}

	// Upgrade signing: derive a persistent Ed25519 key from the vault
	// passphrase so upgrade payloads are signed. Agents without a pinned
	// key ignore signatures; agents with -upgrade-pubkey verify them.
	if *vaultPass != "" {
		if pubkey, err := api.InitSigner(*vaultPass); err != nil {
			log.Warn("upgrade signer not initialized", "err", err)
		} else {
			log.Info("upgrade signer initialized", "pubkey", pubkey)
		}
	} else {
		log.Warn("vault-pass empty, upgrade payloads will be unsigned")
	}

	// User store + JWT auth.
	authStore, err := auth.NewStore(*dataDir, *jwtKey)
	if err != nil {
		log.Error("auth store init", "err", err)
		os.Exit(1)
	}
	log.Info("auth store ready", "users", len(authStore.List()), "data_dir", *dataDir)
	log.Info("default admin account", "username", "admin", "password", "admin", "note", "change after first login")

	// Session audit store (terminal recordings).
	sessStore, err := session.NewStore(*dataDir)
	if err != nil {
		log.Error("session store init", "err", err)
		os.Exit(1)
	}
	log.Info("session audit store ready", "record_dir", sessStore.RecordDir())

	// Alert store (rules + events + webhook).
	alertStore, err := alert.NewStore(*dataDir)
	if err != nil {
		log.Error("alert store init", "err", err)
		os.Exit(1)
	}
	log.Info("alert store ready", "rules", len(alertStore.ListRules()))

	// Credential vault (AES-256-GCM encrypted).
	vaultStore, err := vault.NewStore(*dataDir, *vaultPass)
	if err != nil {
		log.Error("vault init", "err", err)
		os.Exit(1)
	}
	log.Info("credential vault ready", "credentials", len(vaultStore.List()))

	// Metrics historical store (7-day retention).
	metricsStore, err := metrics.NewStore(*dataDir, log)
	if err != nil {
		log.Error("metrics store init", "err", err)
		os.Exit(1)
	}
	log.Info("metrics historical store ready")

	// Scan job store (security scanning).
	scanStore, err := scan.NewStore(*dataDir, log)
	if err != nil {
		log.Error("scan store init", "err", err)
		os.Exit(1)
	}
	log.Info("scan store ready", "jobs", len(scanStore.ListJobs("", "", "")))

	// High-risk command policy store.
	policyStore, err := policy.NewStore(*dataDir, log)
	if err != nil {
		log.Error("policy store init", "err", err)
		os.Exit(1)
	}
	log.Info("command policy store ready", "enabled", policyStore.GetPolicy().Enabled)

	// Unified operational audit trail.
	auditStore, err := audit.NewStore(*dataDir, log)
	if err != nil {
		log.Error("audit store init", "err", err)
		os.Exit(1)
	}
	log.Info("audit store ready")

	// Saved-command library (推送命令 quick picks).
	commandStore, err := commands.NewStore(*dataDir, log)
	if err != nil {
		log.Error("command library init", "err", err)
		os.Exit(1)
	}
	log.Info("command library ready", "entries", len(commandStore.List("", "", "")))

	// Host groups + per-group user authorization.
	groupStore, err := groups.NewStore(*dataDir, log)
	if err != nil {
		log.Error("group store init", "err", err)
		os.Exit(1)
	}
	log.Info("group store ready", "groups", len(groupStore.List()))

	// Unified settings (Phase 2): terminal/appearance preferences live on the
	// server so they follow the user across machines.
	settingsStore, err := settings.NewStore(*dataDir, log)
	if err != nil {
		log.Error("settings store init", "err", err)
		os.Exit(1)
	}
	log.Info("settings store ready")
	// Panel timezone: point the process local time at the configured zone so
	// logs and API timestamps render in panel time from the first request.
	settingsStore.ApplyTimezone()
	if tz := settingsStore.Timezone(); tz != "" {
		log.Info("panel timezone applied", "timezone", tz)
	}
	// -public-url is retired: the bound panel domain is the only configured
	// address source (settings.BaseURL). Accept the flag so old service units
	// still boot, but say why it no longer has any effect. A one-off migration
	// of the retired server.public_url setting lives in settings.NewStore.
	if *publicURL != "" {
		log.Warn("-public-url is deprecated and ignored; bind a panel domain in 系统设置 → 面板域名与证书 instead", "value", *publicURL)
	}

	// Panel listen address: a port saved from the console
	// (security.panel_http_port) wins over the -http flag, which stays the
	// bootstrap/default and the recovery path. Only the port moves; the host
	// part of -http (empty = all interfaces) is preserved.
	httpHost, flagPortText := splitListenHostPort(*httpAddr)
	flagPort, _ := strconv.Atoi(flagPortText)
	panelListenAddr := *httpAddr
	if configured := settingsStore.PanelHTTPPort(); configured > 0 {
		panelListenAddr = net.JoinHostPort(httpHost, strconv.Itoa(configured))
	}

	// Control-plane backup/restore, so the whole dataset can be archived and
	// moved to another machine (AGENTS.md 5.1 数据自主可控).
	log.Info("backup store ready", "backup_dir", backupStore.BackupDir(), "archives", len(backupStore.List()))

	// Overlay networking store (Tailscale / Headscale).
	networkStore, err := network.NewStore(*dataDir, log)
	if err != nil {
		log.Error("network store init", "err", err)
		os.Exit(1)
	}
	log.Info("overlay network store ready")

	// Git-linked application store + deployment engine (Dokploy-style
	// application lifecycle management).
	appStore, err := apps.NewStore(*dataDir, log)
	if err != nil {
		log.Error("app store init", "err", err)
		os.Exit(1)
	}
	log.Info("application store ready", "apps", len(appStore.ListApps()))

	// SSL certificate hub (ACME DNS-01 delegated to the dns-mng service).
	certHub, err := cert.NewHub(*dataDir, log)
	if err != nil {
		log.Error("cert hub init", "err", err)
		os.Exit(1)
	}
	log.Info("certificate hub ready", "certs", len(certHub.List()))

	reg := rpc.NewRegistry(*dataDir, log)
	reg.SetTunnelCoordinator(rpc.NewTunnelCoordinator(reg, log))
	appEngine := apps.NewEngine(reg, appStore, vaultStore, log)
	appEngine.SetNetworkStore(networkStore)

	// App volume backup/restore archive metadata (volbackup.go). Host-side
	// archives live under /var/backups/watchman/apps/<appID>/; this store only
	// keeps the records the detail view lists, restores and deletes.
	volumeStore, err := apps.NewVolumeStore(appStore.Dir(), log)
	if err != nil {
		log.Error("volume backup store init", "err", err)
		os.Exit(1)
	}
	appEngine.SetVolumeStore(volumeStore)
	log.Info("volume backup store ready", "apps", len(appStore.ListApps()))

	// Panel-side staging for upload-restores (volupload.go): operator files
	// land here first, then the agent pulls them back over one-time tokens.
	// This is an auxiliary capability: a broken staging directory must not
	// stop the console from booting. The handlers return 503 when the store
	// is nil.
	volumeUploadStore, err := apps.NewVolumeUploadStore(appStore.Dir(), log)
	if err != nil {
		log.Warn("volume upload staging unavailable; upload-restore disabled", "err", err)
	}
	appEngine.SetVolumeUploadStore(volumeUploadStore)

	// GitHub App integration (App-level push events & installation tokens).
	githubAppStore, err := githubapp.NewStore(*dataDir, log)
	if err != nil {
		log.Error("github app store init", "err", err)
		os.Exit(1)
	}
	ghTokenProvider := githubapp.NewTokenProvider(githubAppStore, githubapp.NewClient())
	repoInspector := repoinspect.NewService(ghTokenProvider, func(id string) (string, bool) {
		if cred, ok := vaultStore.Get(id); ok {
			return cred.Secret, true
		}
		return "", false
	})
	log.Info("github app store ready")

	// Host & container volume snapshots / database hot-backup.
	snapshotStore, err := snapshots.NewStore(*dataDir, log)
	if err != nil {
		log.Error("snapshot store init", "err", err)
		os.Exit(1)
	}
	snapshotEngine := snapshots.NewEngine(reg, snapshotStore, log)
	backupStore.SetS3Targets(snapshotStore)
	// App volume archives are stored in the snapshot module's default S3
	// target; the store also resolves each archive's frozen target on restore.
	appEngine.SetS3TargetStore(snapshotStore)
	// Purging an application also drops its app_volume snapshot jobs, so the
	// scheduler never fires against a deleted app.
	appEngine.SetSnapshotJobStore(snapshotStore)
	// Snapshot jobs of kind=app_volume delegate execution (declared-volume
	// allowlist, S3-only archives, stop/restore/start) to the app engine.
	snapshotEngine.SetAppVolumeHost(appEngine)
	log.Info("snapshot store ready", "jobs", len(snapshotStore.ListJobs()))

	// AI diagnostics assistant (runtime configurable via settings).
	aiCfg := ai.Config{
		BaseURL: *aiURL,
		Model:   *aiModel,
		APIKey:  *aiKey,
		Enabled: *aiURL != "",
	}
	aiAssistant := ai.NewAssistant(*dataDir, aiCfg, reg, log)
	// Inject metrics + alert stores for ops reports / natural language Q&A.
	aiAssistant.SetMetricsStore(ai.NewMetricsStoreAdapter(metricsStore))
	aiAssistant.SetAlertStore(&alertStoreAdapter{store: alertStore})
	// Inject the command policy so multi-step plans flag high-risk steps.
	if policyStore != nil {
		aiAssistant.SetPolicyChecker(policyStore)
	}
	// Inject the app template catalog + mesh lookup so the create-app AI
	// assistant can ground its form drafts in real hosts/templates.
	aiAssistant.SetAppCatalog(appCatalogAdapter{})
	aiAssistant.SetMeshRef(networkMeshAdapter{store: networkStore})
	// Inject the ground-truth image/repository probers so drafts reconcile
	// with objectively read metadata instead of invented ports/variables.
	aiAssistant.SetAppProbers(ai.AppProbers{
		Image: func(ctx context.Context, ref string) *ai.AppImageProbe {
			meta, err := registry.Inspect(ctx, ref)
			if err != nil {
				return &ai.AppImageProbe{Err: err.Error()}
			}
			return &ai.AppImageProbe{
				Reference: meta.Reference,
				Ports:     meta.ExposedPorts,
				EnvVars:   meta.EnvVars,
				Volumes:   meta.Volumes,
				Cmd:       strings.Join(append(meta.Entrypoint, meta.Cmd...), " "),
			}
		},
		Repo: func(ctx context.Context, repoURL string) *ai.AppRepoProbe {
			meta, err := repoInspector.InspectRepo(ctx, repoURL, repoinspect.InspectOptions{})
			if err != nil {
				return &ai.AppRepoProbe{RepoURL: repoURL, Err: err.Error()}
			}
			probe := &ai.AppRepoProbe{
				RepoURL:        meta.RepoURL,
				Branch:         meta.Branch,
				HasCompose:     meta.HasCompose,
				ComposeFile:    meta.ComposeFile,
				HasDockerfile:  meta.HasDockerfile,
				DockerfilePath: meta.DockerfilePath,
				ExposedPorts:   meta.ExposedPorts,
				DockerfileEnv:  meta.DockerfileEnv,
			}
			for _, p := range meta.ComposePorts {
				probe.ComposePorts = append(probe.ComposePorts, ai.AppPortMapping{
					Host: p.Host, Container: p.Container, BindScope: "public",
				})
			}
			keys := make([]string, 0, len(meta.EnvExample))
			for k := range meta.EnvExample {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if len(keys) > 16 {
				keys = keys[:16]
			}
			probe.EnvExampleKeys = keys
			return probe
		},
	})
	currentAICfg := aiAssistant.Config()
	if currentAICfg.Enabled && currentAICfg.BaseURL != "" {
		log.Info("AI diagnostics enabled", "url", currentAICfg.BaseURL, "model", currentAICfg.Model)
	} else {
		log.Info("AI diagnostics ready (configure in Settings UI)")
	}

	grpcSrv := rpc.NewServer(reg, log)

	// gRPC server (agent inbound) with HTTP/2 transport keepalive to maintain
	// NAT state across firewalls and detect dead connections within 30s.
	grpcOpts := []grpc.ServerOption{
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	if tlsEnabled {
		creds, err := credentials.NewServerTLSFromFile(*tlsCert, *tlsKey)
		if err != nil {
			log.Error("load TLS credentials", "err", err)
			os.Exit(1)
		}
		grpcOpts = append(grpcOpts, grpc.Creds(creds))
		log.Info("gRPC TLS enabled")
	} else {
		log.Warn("gRPC running without TLS: agent traffic is unencrypted; use -tls-cert/-tls-key")
	}
	gs := grpc.NewServer(grpcOpts...)
	agentpb.RegisterAgentServiceServer(gs, grpcSrv)
	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		log.Error("grpc listen", "err", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go grpcSrv.StartReaper(ctx)

	// Operator tunnel data plane (§3.9.1): a user-authenticated gRPC service
	// on its own dedicated port, physically separate from the panel and the
	// agent ports. Fail-closed: refused without TLS (never serve user data
	// plane in cleartext) and entirely off by default (-opgrpc empty).
	var ops *grpc.Server
	if *opGRPCAddr != "" {
		if !tlsEnabled {
			log.Error("-opgrpc requires -tls-cert/-tls-key; operator tunnel listener not started")
			*opGRPCAddr = "" // fail-closed: client-info must not report enabled
		} else if opLis, err := net.Listen("tcp", *opGRPCAddr); err != nil {
			log.Error("opgrpc listen", "err", err)
			*opGRPCAddr = "" // fail-closed: ditto
		} else {
			opSvc := rpc.NewOperatorService(rpc.OperatorServiceDeps{
				Registry:    reg,
				Coordinator: reg.TunnelCoordinator(),
				Audit:       auditStore,
				Log:         log,
				CanAccessGroup: func(username string, isAdmin bool, groups []string) bool {
					return groupStore.CanAccessGroups(username, isAdmin, groups)
				},
				ResolveApp: func(appID string) (rpc.AppTargetInfo, bool) {
					app, ok := appStore.GetApp(appID)
					if !ok {
						return rpc.AppTargetInfo{}, false
					}
					info := rpc.AppTargetInfo{HostID: app.HostID, Name: app.Name}
					for _, p := range app.Ports {
						info.Ports = append(info.Ports, rpc.AppPortInfo{Port: p.Host, Mesh: p.BindScope == "mesh"})
					}
					return info, true
				},
				MeshIP: func(hostID string) string {
					st, ok := networkStore.GetNodeStatus(hostID)
					if !ok {
						return ""
					}
					return st.IP
				},
			})
			// Same keepalive + TLS creds as the agent listener, plus the JWT
			// interceptor. Enlarged HTTP/2 flow-control windows: the 64KB
			// defaults cap a stream near ~17 Mbps at 30ms RTT, which would
			// bottleneck tunneled throughput on anything but LAN.
			opOpts := append(append([]grpc.ServerOption{}, grpcOpts...),
				grpc.StreamInterceptor(rpc.OperatorAuthInterceptor(authStore)),
				grpc.InitialWindowSize(4*1024*1024),
				grpc.InitialConnWindowSize(16*1024*1024),
			)
			ops = grpc.NewServer(opOpts...)
			agentpb.RegisterOperatorServiceServer(ops, opSvc)
			go reg.TunnelCoordinator().StartReaper(ctx)
			go func(l net.Listener) {
				log.Info("operator tunnel server listening", "addr", *opGRPCAddr)
				if err := ops.Serve(l); err != nil {
					log.Error("opgrpc serve", "err", err)
					cancel()
				}
			}(opLis)
		}
	}

	// Background metrics auto-collector (15s) and 7-day retention janitor.
	go metricsStore.StartAutoCollector(ctx, reg, 15*time.Second)
	go metricsStore.StartJanitor(ctx, 7, 1*time.Hour)

	// Alert monitor: evaluates rules every 30s against the live registry.
	// metricsStore enables anomaly detection; aiAssistant enables alert interpretation.
	alertMonitor := alert.NewMonitor(alertStore, alert.NewHostProvider(reg), metricsStore, aiAssistant, log)
	// Certificate expiry reminder: certificates that never auto-renew
	// (manual DNS-01 issuance, manual upload) fire a one-shot builtin alert
	// before expiry (alert center + webhook).
	alertMonitor.SetCertProvider(alert.CertProviderFunc(func() []alert.CertInfo {
		out := make([]alert.CertInfo, 0)
		for _, c := range certHub.List() {
			out = append(out, alert.CertInfo{
				ID:        c.ID,
				Domains:   c.Domains,
				NotBefore: c.NotBefore,
				NotAfter:  c.NotAfter,
				AutoRenew: c.AutoRenew,
			})
		}
		return out
	}))
	// Certificate timing settings (system scope, admin): auto-renew lead time
	// (certs.auto_renew_days) and manual-certificate reminder lead time
	// (certs.expiry_reminder_days). Read live on every evaluation so changes
	// apply without a restart.
	certHub.SetRenewBeforeDaysProvider(func() int { return settingsStore.CertAutoRenewDays() })
	// Panel-domain source for the certificate hub: a bound domain means every
	// IP-only certificate is orphaned (strict domain restriction 403s direct
	// IP access), so its auto-renew must stop. The renewal loop reconciles
	// every scan; the hook below makes the pause land the instant the domain
	// binds instead of waiting up to 6 hours.
	certHub.SetPanelDomainProvider(func() string { return settingsStore.PanelSecurity().PanelDomain })
	settingsStore.SetPanelCertResolver(func(domain string) string {
		if c, ok := certHub.FindUsableByDomain(domain); ok && c != nil {
			return c.ID
		}
		return ""
	})
	// Explicit cert_id carried with a panel domain change is validated (exists,
	// covers the new domain, key material present) before the write enables
	// HTTPS; a non-covering certificate rejects the write without persisting.
	settingsStore.SetPanelCertVerifier(func(certID, domain string) error {
		c, ok := certHub.Get(certID)
		if !ok || c == nil {
			return fmt.Errorf("证书 %s 不存在", certID)
		}
		if c.Status == "pending" || c.Status == "failed" {
			return fmt.Errorf("证书 %s 尚未签发成功", certID)
		}
		if reason := cert.CertUnusableReason(c, time.Now()); reason != "" {
			return fmt.Errorf("证书 %s 不可用：%s", certID, reason)
		}
		covered := false
		for _, san := range c.Domains {
			if cert.DomainCovers(san, domain) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("证书 %s 不覆盖域名 %s", certID, domain)
		}
		if c.CertPEM == "" || c.KeyPEM == "" {
			return fmt.Errorf("证书 %s 缺少证书或私钥材料", certID)
		}
		if _, err := tls.X509KeyPair([]byte(c.CertPEM), []byte(c.KeyPEM)); err != nil {
			return fmt.Errorf("证书 %s 私钥不匹配或材料无效: %v", certID, err)
		}
		return nil
	})
	settingsStore.SetOnPanelDomainChange(func(oldDomain, newDomain string) { certHub.PauseOrphanedIPCerts() })
	alertMonitor.SetCertExpiryReminderDays(func() int { return settingsStore.CertExpiryReminderDays() })
	go alertMonitor.Start(ctx, 30*time.Second)

	// Certificate renewal loop: auto-renews certificates expiring within the
	// configured lead time (settings: certs.auto_renew_days) via ACME.
	certHub.RunRenewalLoop(ctx.Done())

	// Snapshot scheduler: evaluates cron expressions on backup jobs every minute.
	snapshotEngine.StartScheduler(ctx.Done(), log)
	backupStore.StartScheduler(ctx)

	// Application auto-healing: continuously checks application endpoints
	// and automatically restarts containers failing 3 consecutive probes.
	autoHealer := apps.NewAutoHealer(reg, appStore, log)
	autoHealer.SetEngine(appEngine)

	// Wire business-domain events into the unified Message Center.
	wireMessageCenterEvents(ctx, reg, alertMonitor, appEngine, autoHealer, certHub, backupStore, snapshotEngine, settingsStore, log)

	autoHealer.Start(ctx.Done())

	go func() {
		log.Info("grpc server listening", "addr", *grpcAddr)
		if err := gs.Serve(lis); err != nil {
			log.Error("grpc serve", "err", err)
			cancel()
		}
	}()

	// HTTP server (REST + WS).
	hr := api.Router(reg, log, authStore, sessStore, alertStore, vaultStore, aiAssistant, metricsStore, scanStore, policyStore, auditStore, commandStore, groupStore, settingsStore, backupStore, networkStore, appStore, appEngine, certHub, snapshotStore, snapshotEngine, githubAppStore, ghTokenProvider, alertMonitor, *opGRPCAddr)
	// Install endpoints (one-line agent install + binary download).
	installHandler := install.NewHandler(reg, "bin")
	installHandler.UpgradePubKey = api.UpgradePubKeyHex
	installHandler.ManifestPath = *manifestPath
	installHandler.GRPCHostOverride = settingsStore.AgentGRPCHost
	installHandler.RegisterRoutes(hr)
	// Dial-address provider + push hook: when the admin saves
	// agent.grpc_host, every connected agent is told the new
	// control-plane address at once (offline agents get it from
	// RegisterResponse on their next reconnect).
	reg.DialTarget = settingsStore.AgentGRPCHost
	settingsStore.SetOnAgentGRPCHostChange(func() {
		if n := reg.BroadcastRuntimeConfig(); n > 0 {
			log.Info("agent dial address saved, pushed to agents", "agents", n, "grpc_host", settingsStore.AgentGRPCHost())
		}
	})
	// Allow up to 21000MB for the application volume backup upload-scan
	// route (up to 10 files at the 2GB per-file cap, plus multipart
	// overhead). All other endpoints retain the 512MB body ceiling.
	maxBytesHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(512 << 20)
		if strings.HasSuffix(r.URL.Path, "/volume-backups/upload-scan") {
			limit = 21000 << 20
		}
		if r.URL.Path == "/api/v1/system/restore" {
			limit = backup.MaxUploadBytes + (1 << 20)
		}
		http.MaxBytesHandler(hr, limit).ServeHTTP(w, r)
	})
	hs := &http.Server{
		Addr:              panelListenAddr,
		Handler:           maxBytesHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// HTTP/HTTPS dynamic listener with TLS connection sniffing.
	// When panel SSL is enabled in Settings, incoming TLS connections are served
	// via HTTPS using the dynamic certificate provider, while plaintext requests
	// can be automatically 301 redirected to HTTPS on the same port without restart.
	//
	// The configured port is tried first, but a port that cannot be bound must
	// never keep the console offline: fall back to the -http flag (the bootstrap
	// port), record what actually serves, and write the fallback back so the
	// console reports the truth and the next boot does not retry a dead port.
	httpLis, err := net.Listen("tcp", panelListenAddr)
	if err != nil && panelListenAddr != *httpAddr {
		log.Error("panel listen on the configured port failed; falling back to the -http flag",
			"configured_addr", panelListenAddr, "fallback_addr", *httpAddr, "err", err)
		httpLis, err = net.Listen("tcp", *httpAddr)
		if err == nil && flagPort > 0 {
			if werr := settingsStore.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
				"security.panel_http_port": json.RawMessage(strconv.Itoa(flagPort)),
			}); werr != nil {
				log.Warn("persist fallback panel port failed", "err", werr)
			}
		}
	}
	if err != nil {
		log.Error("http listen", "err", err)
		os.Exit(1)
	}

	var fallbackCert *tls.Certificate
	if tlsEnabled {
		c, err := tls.LoadX509KeyPair(*tlsCert, *tlsKey)
		if err == nil {
			fallbackCert = &c
		} else {
			log.Warn("load gRPC tls cert pair for panel fallback failed", "err", err)
		}
	}
	certProvider := panelsec.NewCertProvider(settingsStore, certHub, fallbackCert, log)
	panelTLSConfig := &tls.Config{
		GetCertificate: certProvider.GetCertificate,
	}
	if *httpTLS && fallbackCert != nil {
		panelTLSConfig.Certificates = []tls.Certificate{*fallbackCert}
	}
	reloadableLis := panelsec.NewReloadableListener(httpLis)
	dynamicHTTPListener := panelsec.NewDynamicListener(reloadableLis, panelTLSConfig, settingsStore, log)

	// The panel serves only on its primary port and never listens on :80/:443:
	// those belong to the application reverse proxy, and the panel holding
	// them starved it of its listeners. A bound panel domain therefore
	// resolves to scheme://domain:<primary port> (see settings/baseurl.go).
	// The live value is what httpLis actually bound (not the requested
	// address): a boot fallback must be reflected in every advertised URL.
	primaryPort := ""
	if _, port, err := net.SplitHostPort(httpLis.Addr().String()); err == nil {
		primaryPort = port
	}
	var livePort atomic.Value // string
	livePort.Store(primaryPort)
	settingsStore.SetServingStateProvider(func() settings.ServingState {
		port, _ := livePort.Load().(string)
		return settings.ServingState{PrimaryPort: port}
	})

	// Console-driven port switching: the settings store calls this before
	// committing security.panel_http_port. Bind first (a port someone else owns
	// must fail the save, not the next boot), swap after the write lands.
	settingsStore.SetPanelPortHook(func(port int) (func(), func(), error) {
		target := port
		if target == 0 {
			// "Follow the -http flag" sentinel.
			if flagPort <= 0 {
				return nil, nil, errors.New("启动参数 -http 未提供可用端口，无法恢复默认端口")
			}
			target = flagPort
		}
		if live, _ := livePort.Load().(string); live == strconv.Itoa(target) {
			// Already serving there (the usual "follow -http" save on the flag
			// port): nothing to bind and nothing to swap.
			return func() {}, func() {}, nil
		}
		next, lerr := net.Listen("tcp", net.JoinHostPort(httpHost, strconv.Itoa(target)))
		if lerr != nil {
			return nil, nil, fmt.Errorf("端口 %d 无法监听（可能已被占用或无权限）: %w", target, lerr)
		}
		commit := func() {
			reloadableLis.Swap(next)
			livePort.Store(strconv.Itoa(target))
			log.Info("panel listen port switched", "port", target)
		}
		abort := func() { _ = next.Close() }
		return commit, abort, nil
	})

	// The serving-state provider is wired before the primary listener starts
	// serving, so the first request already sees the live serving state
	// instead of the setting-only fallback for the panel's advertised address.
	api.SetRuntimeInfo(api.RuntimeInfo{
		HTTPAddr:  httpLis.Addr().String(),
		GRPCAddr:  *grpcAddr,
		GRPCTLS:   tlsEnabled,
		StartedAt: startedAt,
	})
	go func() {
		log.Info("http/https server listening", "addr", httpLis.Addr().String())
		if err := hs.Serve(dynamicHTTPListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http serve", "err", err)
			cancel()
		}
	}()

	// Wait for shutdown signal.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	select {
	case s := <-sig:
		log.Info("shutdown signal", "sig", s)
	case <-ctx.Done():
	}

	// Cancel background worker tasks.
	cancel()

	shutdownCtx, sc := context.WithTimeout(context.Background(), 5*time.Second)
	defer sc()

	// Broadcast maintenance notice to all connected agents before stopping gRPC,
	// allowing agents to enter scheduled maintenance state and suppress reconnect alerts.
	reg.BroadcastMaintenance("server_restart", 120)
	time.Sleep(150 * time.Millisecond) // brief pause to flush outbound frame

	_ = hs.Shutdown(shutdownCtx)

	// Gracefully stop gRPC with timeout protection. Persistent bidirectional
	// agent streaming RPCs (AgentService.Connect) will block gs.GracefulStop()
	// indefinitely unless forced; if agents do not disconnect within 2 seconds,
	// force close via gs.Stop() to unblock main() and permit process exit.
	grpcStopped := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(grpcStopped)
	}()
	select {
	case <-grpcStopped:
		log.Info("gRPC server gracefully stopped")
	case <-time.After(2 * time.Second):
		log.Warn("gRPC graceful stop timed out, forcing stop")
		gs.Stop()
	}

	// Mirror the graceful stop for the operator tunnel listener (its
	// bidi streams likewise block GracefulStop, so keep the 2s fallback).
	if ops != nil {
		opStopped := make(chan struct{})
		go func() {
			ops.GracefulStop()
			close(opStopped)
		}()
		select {
		case <-opStopped:
			log.Info("operator gRPC server gracefully stopped")
		case <-time.After(2 * time.Second):
			log.Warn("operator gRPC graceful stop timed out, forcing stop")
			ops.Stop()
		}
	}

	// Drain async metric writes: agent streams and the auto-collector are
	// stopped, so no new AddSample calls can start. Bound the wait so a
	// stuck disk cannot block process exit.
	metricsDrained := make(chan struct{})
	go func() {
		metricsStore.Wait()
		close(metricsDrained)
	}()
	select {
	case <-metricsDrained:
		log.Info("metrics writes drained")
	case <-time.After(3 * time.Second):
		log.Warn("metrics drain timed out, some samples may be lost")
	}

	// Flush pending alert events: HTTP and agent streams are closed, so no new
	// events can arrive; Stop writes the last delayed-persist batch to disk.
	alertMonitor.Stop()

	log.Info("bye")
}

// appCatalogAdapter exposes the declarative apps.Catalog to the AI
// assistant (create-app form drafts) without an import cycle.
type appCatalogAdapter struct{}

func (appCatalogAdapter) AppTemplates() []ai.AppTemplateInfo {
	out := make([]ai.AppTemplateInfo, 0, len(apps.Catalog))
	for _, t := range apps.Catalog {
		info := ai.AppTemplateInfo{
			ID:            t.ID,
			Name:          t.Name,
			Category:      t.Category,
			Description:   t.Description,
			Image:         t.Image,
			DefaultPort:   t.DefaultPort,
			ContainerPort: t.ContainerPort,
			DefaultVolume: t.DefaultVolume,
		}
		for _, f := range t.EnvFields {
			info.EnvFields = append(info.EnvFields, ai.AppTemplateField{
				Key:         f.Key,
				Label:       f.Label,
				Description: f.Description,
				Default:     f.Default,
				Required:    f.Required,
				IsSecret:    f.IsSecret,
			})
		}
		out = append(out, info)
	}
	return out
}

// networkMeshAdapter resolves a host's cached overlay (Tailscale) IP for
// the AI assistant's bind_scope grounding.
type networkMeshAdapter struct {
	store *network.Store
}

func (a networkMeshAdapter) MeshIP(hostID string) string {
	if a.store == nil {
		return ""
	}
	if st, ok := a.store.GetNodeStatus(hostID); ok {
		return st.IP
	}
	return ""
}

// alertStoreAdapter wraps *alert.Store to satisfy ai.alertStoreRef without
// creating a circular import (alert imports ai, not vice versa).
type alertStoreAdapter struct {
	store *alert.Store
}

func (a *alertStoreAdapter) ListEvents(limit int) []ai.AlertEventProxy {
	events := a.store.ListEvents(limit)
	out := make([]ai.AlertEventProxy, len(events))
	for i, e := range events {
		out[i] = ai.AlertEventProxy{
			ID:       e.ID,
			RuleName: e.RuleName,
			Severity: string(e.Severity),
			HostID:   e.HostID,
			Hostname: e.Hostname,
			Message:  e.Message,
			FiredAt:  e.FiredAt,
			Resolved: e.Resolved,
		}
	}
	return out
}

// splitListenHostPort splits a listen address into host and port. A bare ":8080"
// yields an empty host (all interfaces), which is what net.Listen expects when
// the port is rebuilt with net.JoinHostPort.
func splitListenHostPort(addr string) (host, port string) {
	if h, p, err := net.SplitHostPort(addr); err == nil {
		return h, p
	}
	return "", ""
}

func wireMessageCenterEvents(
	ctx context.Context,
	reg *rpc.Registry,
	alertMonitor *alert.Monitor,
	appEngine *apps.Engine,
	autoHealer *apps.AutoHealer,
	certHub *cert.Hub,
	backupStore *backup.Store,
	snapshotEngine *snapshots.Engine,
	settingsStore *settings.Store,
	log *slog.Logger,
) {
	if alertMonitor == nil {
		return
	}

	hostNameOf := func(hostID string) string {
		if reg == nil || hostID == "" {
			return hostID
		}
		if ag := reg.GetAgent(hostID); ag != nil && ag.Hostname != "" {
			return ag.Hostname
		}
		return hostID
	}

	if appEngine != nil {
		appEngine.SetOnDeployEvent(func(ev apps.DeployNotifyEvent) {
			appLabel := ev.AppName
			if appLabel == "" {
				appLabel = ev.AppID
			}
			hostLabel := hostNameOf(ev.HostID)
			if ev.Success {
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryApp,
					EventType:    "app.auto_deploy_ok",
					RuleName:     "应用自动部署成功",
					Severity:     alert.SeverityInfo,
					HostID:       ev.HostID,
					Hostname:     hostLabel,
					ResourceType: "app",
					ResourceID:   ev.AppID,
					ResourceName: appLabel,
					TargetRoute:  "/apps/" + ev.AppID,
					Message:      fmt.Sprintf("应用 %s 通过 %s 自动部署成功", appLabel, ev.Trigger),
				})
				return
			}
			sev := alert.SeverityWarning
			if ev.RollbackIncomplete {
				sev = alert.SeverityCritical
			}
			alertMonitor.Emit(alert.EmitRequest{
				Category:     alert.CategoryApp,
				EventType:    "app.deploy_failed",
				RuleName:     "应用部署失败",
				Severity:     sev,
				HostID:       ev.HostID,
				Hostname:     hostLabel,
				ResourceType: "app",
				ResourceID:   ev.AppID,
				ResourceName: appLabel,
				TargetRoute:  "/apps/" + ev.AppID,
				Message:      fmt.Sprintf("应用 %s（触发方式: %s）部署失败：%s", appLabel, ev.Trigger, ev.Error),
			})
		})
	}

	if autoHealer != nil {
		autoHealer.SetOnHealEvent(func(ev apps.HealNotifyEvent) {
			appLabel := ev.AppName
			if appLabel == "" {
				appLabel = ev.AppID
			}
			hostLabel := hostNameOf(ev.HostID)
			if ev.RestartErr != nil {
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryApp,
					EventType:    "app.auto_heal",
					RuleName:     "容器自愈重启失败",
					Severity:     alert.SeverityCritical,
					HostID:       ev.HostID,
					Hostname:     hostLabel,
					ResourceType: "app",
					ResourceID:   ev.AppID,
					ResourceName: appLabel,
					TargetRoute:  "/apps/" + ev.AppID,
					Message:      fmt.Sprintf("应用 %s 连续 3 次健康探测失败（%s），自动重启容器 %s 失败：%v", appLabel, ev.HealthcheckURL, ev.ContainerName, ev.RestartErr),
					DedupKey:     "app-heal-fail:" + ev.AppID,
					Cooldown:     10 * time.Minute,
				})
				return
			}
			alertMonitor.Emit(alert.EmitRequest{
				Category:     alert.CategoryApp,
				EventType:    "app.auto_heal",
				RuleName:     "容器自愈已重启",
				Severity:     alert.SeverityWarning,
				HostID:       ev.HostID,
				Hostname:     hostLabel,
				ResourceType: "app",
				ResourceID:   ev.AppID,
				ResourceName: appLabel,
				TargetRoute:  "/apps/" + ev.AppID,
				Message:      fmt.Sprintf("应用 %s 连续 3 次健康探测失败（%s），已自动重启容器 %s", appLabel, ev.HealthcheckURL, ev.ContainerName),
				DedupKey:     "app-heal-ok:" + ev.AppID,
				Cooldown:     10 * time.Minute,
			})
		})
	}

	if certHub != nil {
		certHub.SetOnCertEvent(func(ev cert.CertNotifyEvent) {
			domains := strings.Join(ev.Domains, ", ")
			if domains == "" {
				domains = ev.CertID
			}
			switch ev.Kind {
			case "renew_failed":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryCert,
					EventType:    "cert.renew_failed",
					RuleName:     "证书自动续期失败",
					Severity:     alert.SeverityCritical,
					CertID:       ev.CertID,
					Hostname:     domains,
					ResourceType: "cert",
					ResourceID:   ev.CertID,
					ResourceName: domains,
					TargetRoute:  "/certs",
					Message:      fmt.Sprintf("证书 %s 自动续期失败：%s", domains, ev.Error),
					DedupKey:     "cert.renew_failed:" + ev.CertID,
					Cooldown:     12 * time.Hour,
				})
			case "renew_ok":
				alertMonitor.ResolveByKey("cert.renew_failed:" + ev.CertID)
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryCert,
					EventType:    "cert.renew_ok",
					RuleName:     "证书自动续期成功",
					Severity:     alert.SeverityInfo,
					CertID:       ev.CertID,
					Hostname:     domains,
					ResourceType: "cert",
					ResourceID:   ev.CertID,
					ResourceName: domains,
					TargetRoute:  "/certs",
					Message:      fmt.Sprintf("证书 %s 自动续期成功", domains),
				})
			case "issue_failed":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryCert,
					EventType:    "cert.issue_failed",
					RuleName:     "证书签发失败",
					Severity:     alert.SeverityWarning,
					CertID:       ev.CertID,
					Hostname:     domains,
					ResourceType: "cert",
					ResourceID:   ev.CertID,
					ResourceName: domains,
					TargetRoute:  "/certs",
					Message:      fmt.Sprintf("证书 %s 签发失败：%s", domains, ev.Error),
				})
			case "issue_ok":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryCert,
					EventType:    "cert.issue_ok",
					RuleName:     "证书签发成功",
					Severity:     alert.SeverityInfo,
					CertID:       ev.CertID,
					Hostname:     domains,
					ResourceType: "cert",
					ResourceID:   ev.CertID,
					ResourceName: domains,
					TargetRoute:  "/certs",
					Message:      fmt.Sprintf("证书 %s 签发成功", domains),
				})
			}
		})
	}

	if backupStore != nil {
		backupStore.SetOnEvent(func(ev backup.BackupNotifyEvent) {
			switch ev.Kind {
			case "scheduled_failed":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryBackup,
					EventType:    "backup.scheduled_failed",
					RuleName:     "定时控制端备份失败",
					Severity:     alert.SeverityCritical,
					ResourceType: "backup",
					ResourceName: "控制端备份",
					TargetRoute:  "/settings?s=backup",
					Message:      fmt.Sprintf("控制端定时备份失败：%s", ev.Error),
				})
			case "scheduled_ok":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryBackup,
					EventType:    "backup.scheduled_ok",
					RuleName:     "定时控制端备份成功",
					Severity:     alert.SeverityInfo,
					ResourceType: "backup",
					ResourceName: "控制端备份",
					TargetRoute:  "/settings?s=backup",
					Message:      fmt.Sprintf("控制端定时备份完成：%s", ev.Detail),
				})
			case "restore_failed":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryBackup,
					EventType:    "backup.restore_result",
					RuleName:     "控制端数据恢复失败",
					Severity:     alert.SeverityCritical,
					ResourceType: "backup",
					ResourceName: "控制端恢复",
					TargetRoute:  "/settings?s=backup",
					Message:      fmt.Sprintf("控制端数据恢复失败：%s", ev.Error),
				})
			case "restore_ok":
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryBackup,
					EventType:    "backup.restore_result",
					RuleName:     "控制端数据恢复完成",
					Severity:     alert.SeverityInfo,
					ResourceType: "backup",
					ResourceName: "控制端恢复",
					TargetRoute:  "/settings?s=backup",
					Message:      fmt.Sprintf("控制端数据恢复完成：%s", ev.Detail),
				})
			}
		})
	}

	if snapshotEngine != nil {
		snapshotEngine.SetOnJobResult(func(job *snapshots.Job, err error) {
			if job == nil {
				return
			}
			jobLabel := job.Name
			if jobLabel == "" {
				jobLabel = job.ID
			}
			hostLabel := hostNameOf(job.HostID)
			if err != nil {
				alertMonitor.Emit(alert.EmitRequest{
					Category:     alert.CategoryBackup,
					EventType:    "backup.snapshot_failed",
					RuleName:     "定时快照任务失败",
					Severity:     alert.SeverityCritical,
					HostID:       job.HostID,
					Hostname:     hostLabel,
					ResourceType: "snapshot",
					ResourceID:   job.ID,
					ResourceName: jobLabel,
					TargetRoute:  "/snapshots",
					Message:      fmt.Sprintf("定时快照任务 %s 执行失败：%v", jobLabel, err),
				})
				return
			}
			alertMonitor.Emit(alert.EmitRequest{
				Category:     alert.CategoryBackup,
				EventType:    "backup.snapshot_ok",
				RuleName:     "定时快照任务成功",
				Severity:     alert.SeverityInfo,
				HostID:       job.HostID,
				Hostname:     hostLabel,
				ResourceType: "snapshot",
				ResourceID:   job.ID,
				ResourceName: jobLabel,
				TargetRoute:  "/snapshots",
				Message:      fmt.Sprintf("定时快照任务 %s 已完成", jobLabel),
			})
		})
	}

	if reg != nil {
		reg.SetOnUpgradeFailed(func(agentID, hostname, targetVersion, errMsg string) {
			hostLabel := hostname
			if hostLabel == "" {
				hostLabel = agentID
			}
			alertMonitor.Emit(alert.EmitRequest{
				Category:     alert.CategorySystem,
				EventType:    "system.agent_upgrade_failed",
				RuleName:     "Agent 升级失败",
				Severity:     alert.SeverityWarning,
				HostID:       agentID,
				Hostname:     hostLabel,
				ResourceType: "host",
				ResourceID:   agentID,
				ResourceName: hostLabel,
				TargetRoute:  "/hosts/" + agentID,
				Message:      fmt.Sprintf("主机 %s 升级 Agent 至 %s 失败：%s", hostLabel, targetVersion, errMsg),
				DedupKey:     "agent-upgrade-fail:" + agentID + ":" + targetVersion,
				Cooldown:     30 * time.Minute,
			})
		})
	}

	if settingsStore != nil {
		go func() {
			check := func() {
				reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				info, err := release.CheckUpdate(reqCtx, version.Get(), settingsStore.JoinBetaProgram(), false)
				if err != nil {
					log.Debug("periodic release check failed", "err", err)
					return
				}
				if info != nil && info.HasUpdate && info.LatestVersion != "" {
					alertMonitor.Emit(alert.EmitRequest{
						Category:     alert.CategorySystem,
						EventType:    "system.update_available",
						RuleName:     "发现控制端新版本",
						Severity:     alert.SeverityInfo,
						ResourceType: "system",
						ResourceID:   info.LatestVersion,
						ResourceName: "Watchman " + info.LatestVersion,
						TargetRoute:  "/settings?s=upgrade",
						Message:      fmt.Sprintf("发现控制端新版本 %s（当前版本 %s），可前往「系统设置 → 系统升级」更新", info.LatestVersion, info.CurrentVersion),
						DedupKey:     "system.update_available:" + info.LatestVersion,
						Stateful:     true,
					})
				}
			}

			initial := time.NewTimer(2 * time.Minute)
			defer initial.Stop()
			select {
			case <-ctx.Done():
				return
			case <-initial.C:
				check()
			}
			ticker := time.NewTicker(12 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					check()
				}
			}
		}()
	}
}
