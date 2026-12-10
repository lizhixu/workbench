// Package main is the watchman-agent entrypoint.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"watchman/agent/internal/cleanup"
	"watchman/agent/internal/config"
	"watchman/agent/internal/conn"
	"watchman/agent/internal/docker"
	"watchman/agent/internal/exec"
	"watchman/agent/internal/files"
	"watchman/agent/internal/metrics"
	"watchman/agent/internal/scan"
	"watchman/agent/internal/shell"
	"watchman/agent/internal/sysinfo"
	"watchman/agent/internal/tunnel"
	"watchman/agent/internal/uninstall"
	"watchman/agent/internal/upgrade"
	"watchman/internal/version"
)

func main() {
	server := flag.String("server", "localhost:9090", "control server address (host:port)")
	enroll := flag.String("enroll", "", "one-time enroll token (first registration only)")
	state := flag.String("state", config.DefaultStatePath(), "path to agent state file")
	useTLS := flag.Bool("tls", false, "use TLS to dial the control server")
	tlsName := flag.String("tls-server-name", "", "override TLS server name check")
	upPubKey := flag.String("upgrade-pubkey", "", "hex Ed25519 public key to verify self-upgrades")
	trafficResetDay := flag.Int("traffic-reset-day", 1, "billing cycle reset day-of-month (1-28) for monthly traffic stats")
	trafficIfaces := flag.String("traffic-ifaces", "", "comma-separated NIC allowlist for traffic accounting (default: interfaces carrying the default route; falls back to all non-loopback interfaces)")
	showVersion := flag.Bool("version", false, "print watchman-agent version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("watchman-agent %s (commit %s, built %s)\n", version.Get(), version.Commit, version.BuildTime)
		os.Exit(0)
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slog.SetDefault(log)

	cfg, err := config.Load(*state)
	if err != nil {
		log.Error("load config", "err", err)
		os.Exit(1)
	}
	// A server-pushed redirect outranks the -server flag, but an explicit
	// local change of the flag wins over a stale redirect: if the operator
	// edited the unit file (or reinstalled with a new address), the
	// redirect is dropped so the new flag takes effect. The persisted
	// ServerAddr is the flag value from the previous start.
	if *server != cfg.ServerAddr && cfg.ServerAddr != "" && cfg.RedirectTarget != "" {
		log.Info("server flag changed, dropping stale redirect",
			"old", cfg.ServerAddr, "new", *server, "redirect", cfg.RedirectTarget)
		if err := cfg.ClearRedirect(); err != nil {
			log.Warn("clear stale redirect", "err", err)
		}
	}
	cfg.ServerAddr = *server
	cfg.EnrollToken = *enroll
	cfg.StateFile = *state
	if *useTLS {
		cfg.TLS = true
	}
	if *tlsName != "" {
		cfg.TLSServerName = *tlsName
	}
	if *upPubKey != "" {
		cfg.UpgradePubKey = *upPubKey
	}

	log.Info("watchman-agent starting",
		"server", cfg.EffectiveAddr(),
		"server_flag", cfg.ServerAddr,
		"redirect", cfg.RedirectTarget,
		"state", cfg.StateFile,
		"has_token", cfg.State.AuthToken != "",
		"has_enroll", cfg.EnrollToken != "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := conn.NewDialer(cfg, log)

	// Wire all subsystems.
	d.SetShellManager(shell.NewManager(log))
	d.SetFileManager(files.NewManager(log))
	d.SetExecManager(exec.NewManager(log))
	mm := metrics.NewManager(log)
	var ifaceAllowlist []string
	if v := strings.TrimSpace(*trafficIfaces); v != "" {
		ifaceAllowlist = strings.Split(v, ",")
	}
	mm.SetStateFile(*state, *trafficResetDay, ifaceAllowlist)
	d.SetMetricsManager(mm)
	d.SetSysInfoManager(sysinfo.NewManager(log))
	d.SetDockerManager(docker.NewManager(log))
	d.SetCleanupManager(cleanup.NewManager(log))
	upMgr := upgrade.NewManager(log)
	if err := upMgr.SetPublicKeyHEX(cfg.UpgradePubKey); err != nil {
		log.Error("invalid upgrade public key", "err", err)
		os.Exit(1)
	}
	upMgr.SetOnSuccess(func() {
		// Record the planned restart before exiting so the control plane can
		// suppress the reconnect alert (AGENTS.md 8.6.3).
		if err := cfg.SetReconnectReason("upgrade"); err != nil {
			log.Warn("save state with upgrade reason", "err", err)
		}
	})
	d.SetUpgradeManager(upMgr)
	d.SetScanManager(scan.NewManager(log))
	d.SetTunnelManager(tunnel.NewManager(log))
	ue := uninstall.New(log, filepath.Dir(*state))
	ue.SetStateFile(*state)
	ue.SetOnStart(d.StopReconnect)
	d.SetUninstallExecutor(ue)

	go d.Run(ctx)

	// Wait for shutdown.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Info("shutting down")
	cancel()
}
