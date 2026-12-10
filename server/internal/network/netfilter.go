package network

import (
	"fmt"
	"net/netip"
	"strings"

	"watchman/proto/agentpb"
)

const (
	NetfilterAuto     = "auto"
	NetfilterOn       = "on"
	NetfilterNodivert = "nodivert"
	NetfilterOff      = "off"
)

const cgnatProbeCmd = `printf "===RESOLV===\n"; cat /etc/resolv.conf 2>/dev/null || true; printf "\n"; cat /run/systemd/resolve/resolv.conf 2>/dev/null || true; printf "\n===ROUTES===\n"; (ip -4 route show table main 2>/dev/null || ip route show 2>/dev/null || /sbin/ip -4 route show table main 2>/dev/null || /sbin/ip route show 2>/dev/null)`

// cgnatProbeFailedWarning is returned on the join task when the auto-mode
// CGNAT probe could not run (exec error, timeout, nil result, non-zero exit).
const cgnatProbeFailedWarning = "CGNAT 探测失败，未调整 netfilter 模式（本次未传 --netfilter-mode）。若主机内网 DNS/路由位于 100.64.0.0/10，请在组网配置中显式指定 netfilter_mode=off"

var (
	cgnatPrefix       = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleMagicDNS = netip.MustParseAddr("100.100.100.100")
)

// normalizeNetfilterMode normalizes a netfilter_mode value. Empty input defaults
// to "auto" for backward compatibility with older configs and API callers.
func normalizeNetfilterMode(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", NetfilterAuto:
		return NetfilterAuto, true
	case NetfilterOn, NetfilterNodivert, NetfilterOff:
		return v, true
	default:
		return "", false
	}
}

// isCGNATUnderlay reports whether addr is an IPv4 address inside 100.64.0.0/10
// other than Tailscale's own MagicDNS.
func isCGNATUnderlay(addr netip.Addr) bool {
	return addr.Is4() && cgnatPrefix.Contains(addr) && addr != tailscaleMagicDNS
}

// detectCGNATConflict inspects Linux DNS resolver files and main routing table
// output to determine whether the host underlay uses any IPv4 address inside
// 100.64.0.0/10 (RFC 6598 CGNAT, e.g. Alibaba Cloud internal DNS 100.100.2.136).
// Both route destinations and gateways (`via`, including `default via 100.x`)
// are checked. Tailscale's own MagicDNS (100.100.100.100), tailscale*
// interfaces, and lo are excluded to prevent false positives on re-join.
func detectCGNATConflict(probeOutput string) (bool, []string) {
	var reasons []string
	seen := make(map[string]struct{})
	addReason := func(r string) {
		if _, ok := seen[r]; ok {
			return
		}
		seen[r] = struct{}{}
		reasons = append(reasons, r)
	}

	section := ""
	for _, rawLine := range strings.Split(probeOutput, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "===RESOLV===" {
			section = "resolv"
			continue
		}
		if line == "===ROUTES===" {
			section = "routes"
			continue
		}
		if line == "" {
			continue
		}

		switch section {
		case "resolv":
			if idx := strings.IndexAny(line, "#;"); idx >= 0 {
				line = strings.TrimSpace(line[:idx])
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "nameserver" {
				if addr, err := netip.ParseAddr(fields[1]); err == nil && isCGNATUnderlay(addr) {
					addReason("DNS " + addr.String())
				}
			}

		case "routes":
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "unreachable", "blackhole", "prohibit", "throw", "local", "broadcast", "multicast":
				continue
			}
			dst := fields[0]
			if dst == "unicast" {
				if len(fields) < 2 {
					continue
				}
				dst = fields[1]
			}

			iface, via := "", ""
			for i := 0; i+1 < len(fields); i++ {
				switch fields[i] {
				case "dev":
					if iface == "" {
						iface = fields[i+1]
					}
				case "via":
					if via == "" {
						via = fields[i+1]
					}
				}
			}
			if strings.HasPrefix(iface, "tailscale") || iface == "lo" {
				continue
			}
			suffix := ""
			if iface != "" {
				suffix = " (" + iface + ")"
			}

			// Gateway inside CGNAT (e.g. `default via 100.64.0.1 dev eth0`):
			// replies from the gateway arrive on the physical NIC with a
			// 100.64.0.0/10 source and are dropped by ts-input.
			if via != "" {
				if gw, err := netip.ParseAddr(via); err == nil && isCGNATUnderlay(gw) {
					addReason("网关 " + gw.String() + suffix)
				}
			}

			if dst == "default" {
				continue
			}

			var pfx netip.Prefix
			if strings.Contains(dst, "/") {
				p, err := netip.ParsePrefix(dst)
				if err != nil {
					continue
				}
				pfx = p
			} else {
				addr, err := netip.ParseAddr(dst)
				if err != nil {
					continue
				}
				pfx = netip.PrefixFrom(addr, 32)
			}

			if !pfx.Addr().Is4() || pfx.Bits() < cgnatPrefix.Bits() {
				continue
			}
			if !cgnatPrefix.Contains(pfx.Addr()) {
				continue
			}
			if pfx == netip.PrefixFrom(tailscaleMagicDNS, 32) {
				continue
			}

			addReason("路由 " + dst + suffix)
		}
	}

	return len(reasons) > 0, reasons
}

// cgnatProbe is the outcome of the auto-mode CGNAT probe.
type cgnatProbe struct {
	Failed   bool // probe could not run: exec error, timeout, nil result or non-zero exit
	Conflict bool
	Reasons  []string
}

// evalCGNATProbe turns the raw exec result of cgnatProbeCmd into a cgnatProbe.
// Both section markers must be present: a shell that failed before printing
// them cannot be mistaken for a healthy host with no CGNAT conflict.
func evalCGNATProbe(res *agentpb.ExecResult, err error) cgnatProbe {
	if err != nil || res == nil || res.ExitCode != 0 {
		return cgnatProbe{Failed: true}
	}
	out := string(res.Stdout)
	if !strings.Contains(out, "===RESOLV===") || !strings.Contains(out, "===ROUTES===") {
		return cgnatProbe{Failed: true}
	}
	conflict, reasons := detectCGNATConflict(out)
	return cgnatProbe{Conflict: conflict, Reasons: reasons}
}

type netfilterResolution struct {
	EffectiveMode string // "" = do not pass --netfilter-mode (Windows, or auto probe failed)
	AutoMitigated bool
	Notice        string
	Warning       string
}

// resolveNetfilterMode decides the effective --netfilter-mode flag and any
// informational notice or warning to return on the join task. isWindows is
// derived from the host OS (Windows tailscale has no --netfilter-mode flag).
// probe is only consulted in auto mode.
func resolveNetfilterMode(isWindows bool, requested string, hasRouterRole bool, probe cgnatProbe) netfilterResolution {
	if isWindows {
		return netfilterResolution{}
	}

	mode, ok := normalizeNetfilterMode(requested)
	if !ok {
		mode = NetfilterAuto
	}

	if mode != NetfilterAuto {
		res := netfilterResolution{EffectiveMode: mode}
		if mode == NetfilterOff && hasRouterRole {
			res.Warning = "已强制使用 --netfilter-mode=off，但当前节点启用了子网广播或出口节点，Tailscale 将不会自动配置转发与 NAT 规则，请确保宿主机防火墙已手动放行转发"
		}
		return res
	}

	// Probe failed: we know nothing about the underlay, so do not touch the
	// netfilter mode at all (omit the flag) and tell the operator.
	if probe.Failed {
		return netfilterResolution{Warning: cgnatProbeFailedWarning}
	}

	// No conflict: keep the explicit "on" (tailscaled's Linux default). It is
	// required to undo an earlier auto-mitigated "off": `tailscale up` refuses
	// to run when a previously non-default flag is omitted.
	if !probe.Conflict {
		return netfilterResolution{EffectiveMode: NetfilterOn}
	}

	joined := strings.Join(probe.Reasons, "、")
	if !hasRouterRole {
		return netfilterResolution{
			EffectiveMode: NetfilterOff,
			AutoMitigated: true,
			Notice:        fmt.Sprintf("检测到本机内网使用 100.64.0.0/10（%s），已自动启用 --netfilter-mode=off，避免 Tailscale 防火墙拦截云厂商内网 DNS/元数据流量", joined),
		}
	}

	return netfilterResolution{
		EffectiveMode: NetfilterOn,
		Warning:       fmt.Sprintf("检测到本机内网使用 100.64.0.0/10（%s），但因本节点启用了子网广播或出口节点，已保持 --netfilter-mode=on。若出现域名解析失败，请将 /etc/resolv.conf 更换为公共 DNS（如 223.5.5.5）或手动放行内网网段", joined),
	}
}
