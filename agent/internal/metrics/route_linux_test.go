//go:build linux

package metrics

import (
	"strings"
	"testing"
)

// TestParseDefaultRouteIfaces exercises the Linux /proc/net/route parser;
// the function itself only exists in route_linux.go, so the test is Linux-only.
func TestParseDefaultRouteIfaces(t *testing.T) {
	routes := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" +
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n" +
		"tailscale0\t00000000\t00000000\t0001\t0\t0\t0\t00000000\t0\t0\t0\n" +
		"docker0\t00000000\t00000000\t0000\t0\t0\t0\t00000000\t0\t0\t0\n"
	got := parseDefaultRouteIfaces(strings.NewReader(routes))
	// eth0 (up, gateway) and tailscale0 (up, no gateway) carry a default
	// route; docker0's default route is down (flags 0) and is ignored.
	if len(got) != 2 || !got["eth0"] || !got["tailscale0"] {
		t.Fatalf("expected eth0+tailscale0, got %v", got)
	}
	if got := parseDefaultRouteIfaces(strings.NewReader("Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n")); len(got) != 0 {
		t.Fatalf("header-only table must yield no default route, got %v", got)
	}
	if got := parseDefaultRouteIfaces(strings.NewReader("")); got != nil {
		t.Fatalf("empty table must yield nil, got %v", got)
	}
}
