package network

import (
	"fmt"
	"net/netip"
	"strings"
)

const (
	NetfilterAuto     = "auto"
	NetfilterOn       = "on"
	NetfilterNodivert = "nodivert"
	NetfilterOff      = "off"
)

const cgnatProbeCmd = `printf "===RESOLV===\n"; cat /etc/resolv.conf 2>/dev/null || true; printf "\n"; cat /run/systemd/resolve/resolv.conf 2>/dev/null || true; printf "\n===ROUTES===\n"; (ip -4 route show table main 2>/dev/null || ip route show 2>/dev/null || true)`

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

// detectCGNATConflict inspects Linux DNS resolver files and main routing table
// output to determine whether the host underlay uses any IPv4 address inside
// 100.64.0.0/10 (RFC 6598 CGNAT, e.g. Alibaba Cloud internal DNS 100.100.2.136).
// Tailscale's own MagicDNS (100.100.100.100), tailscale* interfaces, and lo are
// excluded to prevent false positives on re-join.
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
				if addr, err := netip.ParseAddr(fields[1]); err == nil && addr.Is4() {
					if cgnatPrefix.Contains(addr) && addr != tailscaleMagicDNS {
						addReason("DNS " + addr.String())
					}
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
			if dst == "default" {
				continue
			}

			iface := ""
			for i := 0; i+1 < len(fields); i++ {
				if fields[i] == "dev" {
					iface = fields[i+1]
					break
				}
			}
			if strings.HasPrefix(iface, "tailscale") || iface == "lo" {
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

			label := "路由 " + dst
			if iface != "" {
				label += " (" + iface + ")"
			}
			addReason(label)
		}
	}

	return len(reasons) > 0, reasons
}

type netfilterResolution struct {
	EffectiveMode string // "", "on", "nodivert", "off" ("" on Windows)
	AutoMitigated bool
	Notice        string
	Warning       string
}

// resolveNetfilterMode decides the effective --netfilter-mode flag and any
// informational notice or warning to return on the join task.
func resolveNetfilterMode(shell, requested string, hasRouterRole, conflict bool, reasons []string) netfilterResolution {
	if shell == "powershell" {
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

	if !conflict {
		return netfilterResolution{EffectiveMode: NetfilterOn}
	}

	joined := strings.Join(reasons, "、")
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
