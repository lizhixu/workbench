package settings

import (
	"encoding/json"
	"errors"
	"strconv"
)

// Panel listen port. The port is a settings key (not only a -http flag) so an
// operator can move the console to another port without editing the systemd
// unit or restarting: saving security.panel_http_port binds the new socket and
// swaps the live listener in place.
//
// Value 0 means "follow the -http startup flag", which stays the bootstrap and
// the recovery path (a port that cannot be bound at boot falls back to it).
// 80/443 are rejected outright: per the 宝塔 deployment model those two belong
// to the application reverse proxy container, never to the panel.
const (
	panelPortKeyFollowFlag = 0
	panelPortMin           = 0
	panelPortMax           = 65535
)

// PanelPortHook binds a new panel listen port while the settings write that
// requested it is still uncommitted. It must return a bound-but-not-yet-serving
// socket's commit/abort pair: commit swaps the live listener after the write
// succeeds, abort releases the socket when the write fails. An error means the
// port cannot be bound (already in use, privileged but unavailable, ...) and
// aborts the whole write, so a port the panel cannot actually serve is never
// persisted — otherwise the next restart would try to come up on a dead port.
type PanelPortHook func(port int) (commit func(), abort func(), err error)

// SetPanelPortHook registers the listener owner's bind/swap hook. It is wired
// once at startup by the process that owns the HTTP listener; settings stays
// decoupled from the panel security package (import cycle).
func (s *Store) SetPanelPortHook(fn PanelPortHook) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onPanelPortChange = fn
	s.mu.Unlock()
}

// PanelHTTPPort reports the configured port (0 = follow the -http flag).
func (s *Store) PanelHTTPPort() int {
	if s == nil {
		return panelPortKeyFollowFlag
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panelHTTPPortLocked()
}

// panelHTTPPortLocked reads the stored port. Caller holds s.mu.
func (s *Store) panelHTTPPortLocked() int {
	raw, ok := s.system["security.panel_http_port"]
	if !ok {
		return panelPortKeyFollowFlag
	}
	var port int
	if err := json.Unmarshal(raw, &port); err != nil {
		return panelPortKeyFollowFlag
	}
	return port
}

// effectivePanelPortLocked is the port the panel currently serves on: the live
// listener's port when the serving-state provider is wired (the truth, covering
// a boot fallback), else the stored setting. Caller holds s.mu.
func (s *Store) effectivePanelPortLocked() int {
	if s.servingProvider != nil {
		if st := s.servingProvider(); st.PrimaryPort != "" {
			if port, err := strconv.Atoi(st.PrimaryPort); err == nil {
				return port
			}
		}
	}
	return s.panelHTTPPortLocked()
}

// validatePanelHTTPPort keeps the value inside the TCP port range and refuses
// the two ports the application reverse proxy owns. 0 is the "follow -http"
// sentinel and is always accepted.
func validatePanelHTTPPort(v any) error {
	port, _ := v.(int)
	if port == 80 || port == 443 {
		return errors.New("面板不能监听 80/443：这两个端口归应用反代容器独占，请使用其他端口")
	}
	return nil
}
