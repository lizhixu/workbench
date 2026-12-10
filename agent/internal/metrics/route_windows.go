//go:build windows

package metrics

import (
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modIPHlpAPI          = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetBestInterface = modIPHlpAPI.NewProc("GetBestInterface")
)

// defaultRouteIfaces resolves the primary external NIC on Windows via
// GetBestInterface(1.1.1.1) so Hyper-V/Docker/Tailscale virtual adapters do not
// double-count monthly traffic. Returns nil when the lookup fails, falling
// back to all non-loopback interfaces.
func defaultRouteIfaces() map[string]bool {
	if err := procGetBestInterface.Find(); err != nil {
		return nil
	}
	var ifIndex uint32
	// 1.1.1.1 in network byte order (0x01010101).
	const destAddr = uintptr(0x01010101)
	r1, _, _ := procGetBestInterface.Call(destAddr, uintptr(unsafe.Pointer(&ifIndex)))
	if r1 != 0 || ifIndex == 0 {
		return nil
	}
	ifi, err := net.InterfaceByIndex(int(ifIndex))
	if err != nil || ifi == nil || ifi.Name == "" || ifi.Flags&net.FlagLoopback != 0 || isLoopbackIface(ifi.Name) {
		return nil
	}
	return map[string]bool{ifi.Name: true}
}
