package rpc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"watchman/proto/agentpb"
)

const heartbeatGraceFactor = 3

// persistedAgent is the on-disk shape of an Agent (without live fields like
// status, lastSeen — those are runtime-only and reset on reload).
type persistedAgent struct {
	Hostname   string    `json:"hostname"`
	OS         string    `json:"os"`
	Arch       string    `json:"arch"`
	Distro     string    `json:"distro"`
	Version    string    `json:"version"`
	Registered time.Time `json:"registered"`
	// Groups is the list of group names this host belongs to. Group is the
	// legacy single-group field: old agents.json files only have it, and it
	// is migrated into Groups on load. New saves only write Groups.
	Groups     []string `json:"groups,omitempty"`
	Group      string   `json:"group,omitempty"`
	Tags       []string `json:"tags"`
	Uptime     int64    `json:"uptime"`
	CPUCores   int32    `json:"cpu_cores"`
	MemTotal   int64    `json:"mem_total"`
	InternalIP string   `json:"internal_ip"`
	PublicIP   string   `json:"public_ip"`
	IPv6Addrs  []string `json:"ipv6_addrs,omitempty"`
	Location   string   `json:"location"`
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
	ProbeEnabled    bool              `json:"probe_enabled,omitempty"`
	ProbeTargets    map[string]string `json:"probe_targets,omitempty"`
	Notes           string            `json:"notes,omitempty"`
	// AuthToken is the long-lived token issued at registration; kept here
	// (NOT in r.tokens) so a server restart doesn't invalidate it.
	AuthToken string `json:"auth_token"`
	// ServerAddr is the control-plane address the agent last reported
	// dialing; RedirectFailedTarget is the redirect target it last
	// reported failing to reach. Both survive a server restart so the
	// panel keeps showing the migration state.
	ServerAddr           string `json:"server_addr,omitempty"`
	RedirectFailedTarget string `json:"redirect_failed_target,omitempty"`
}

// Registry holds all known agents (online and recently offline) and the live
// stream hubs for connected agents. The agents map + auth tokens are
// persisted to disk (dataDir/agents.json) so a server restart does not
// invalidate already-installed agents.
type Registry struct {
	mu       sync.RWMutex
	agents   map[string]*Agent        // by agent_id (persisted)
	tokens   map[string]string        // auth_token -> agent_id (persisted; mirror of Agent.AuthToken for fast lookup)
	hubs     map[string]*Hub          // by agent_id (only when connected; runtime-only)
	enroll   map[string]*enrollTicket // enroll_token -> ticket (in-memory MVP)
	upgrades map[string]*UpgradeState // agent_id -> active upgrade state
	tunnel   *Coordinator             // reverse TCP tunnels (nil = disabled)
	dataDir  string
	log      *slog.Logger
	// DialTarget, when set, returns the admin-configured address
	// (agent.grpc_host) agents should dial. Supplied by the
	// settings store at startup; nil means follow the panel address.
	// A provider func (not a plain string) so the registry always
	// reads the live setting instead of a stale copy.
	DialTarget func() string
	// onConnected callbacks are fired asynchronously each time an agent stream binds.
	onConnected     []func(agentID string)
	onUpgradeFailed func(agentID, hostname, targetVersion, errMsg string)
}

// SetOnUpgradeFailed registers a callback invoked asynchronously when an agent
// reports stage="error" during self-upgrade.
func (r *Registry) SetOnUpgradeFailed(fn func(agentID, hostname, targetVersion, errMsg string)) {
	r.mu.Lock()
	r.onUpgradeFailed = fn
	r.mu.Unlock()
}

// OnAgentConnected registers a callback invoked asynchronously whenever an agent
// establishes a live gRPC stream. Nil callbacks are ignored.
func (r *Registry) OnAgentConnected(fn func(agentID string)) {
	if fn == nil {
		return
	}
	r.mu.Lock()
	r.onConnected = append(r.onConnected, fn)
	r.mu.Unlock()
}

func (r *Registry) notifyConnected(agentID string) {
	r.mu.RLock()
	cbs := make([]func(string), len(r.onConnected))
	copy(cbs, r.onConnected)
	r.mu.RUnlock()
	for _, fn := range cbs {
		go func(cb func(string)) {
			defer func() {
				if rec := recover(); rec != nil && r.log != nil {
					r.log.Warn("agent connected callback panic", "agent_id", agentID, "panic", rec)
				}
			}()
			cb(agentID)
		}(fn)
	}
}

type UpgradeState struct {
	TargetVersion string    `json:"target_version"`
	Stage         string    `json:"stage"` // "dispatched", "downloading", "verifying", "replacing", "restarting", "error"
	StartedAt     time.Time `json:"started_at"`
	Error         string    `json:"error,omitempty"`
}

type enrollTicket struct {
	AgentIDHint string    `json:"agent_id_hint,omitempty"`
	Created     time.Time `json:"created"`
	Expires     time.Time `json:"expires"`
	Used        bool      `json:"used"`
}

// Agent is the server-side view of a managed host.
type Agent struct {
	ID         string
	Hostname   string
	OS         string
	Arch       string
	Distro     string
	Version    string
	Status     string // online / offline
	LastSeen   time.Time
	Registered time.Time
	Groups     []string
	Tags       []string
	Uptime     int64 // real OS uptime in seconds (since boot), from registration/metrics
	CPUCores   int32
	MemTotal   int64
	InternalIP string
	PublicIP   string
	// IPv6Addrs lists every usable IPv6 address the host reported (global
	// unicast first, then ULAs). Kept as a list because multi-prefix and
	// privacy-extension hosts legitimately carry several; empty for hosts
	// without IPv6 and for agents older than the field.
	IPv6Addrs []string
	Location  string
	// Optional billing & traffic quota configurations
	Price           float64
	Currency        string
	BillingCycle    string
	ExpiresAt       string
	AutoRenewal     bool
	TrafficLimitGB  float64
	TrafficCalcType string
	TrafficResetDay int
	RenewalURL      string
	ProbeEnabled    bool
	ProbeTargets    map[string]string
	Notes           string
	// ReconnectReason is the reason sent by the agent on its most recent registration.
	ReconnectReason string
	// ServerAddr is the control-plane address this agent last reported
	// dialing (host:port, after any redirect). Empty for agents that
	// have never reported it (old agent versions).
	ServerAddr string
	// RedirectFailedTarget is the redirect target the agent last
	// reported failing to reach ("" = no outstanding failure).
	RedirectFailedTarget string
	// AuthToken is the long-lived token; persisted with the agent so the
	// server can validate reconnects after a restart.
	AuthToken string
}

// HasGroup reports whether the agent belongs to the named group.
func (a *Agent) HasGroup(name string) bool {
	for _, g := range a.Groups {
		if g == name {
			return true
		}
	}
	return false
}

// migratePersistedGroups resolves a stored agent's groups: the current
// Groups list wins, an old file with only the legacy single Group migrates
// to a one-element list, and a host with neither is ungrouped.
func migratePersistedGroups(p persistedAgent) []string {
	if len(p.Groups) > 0 {
		return NormalizeGroups(p.Groups)
	}
	if g := strings.TrimSpace(p.Group); g != "" {
		return []string{g}
	}
	return []string{}
}

// NormalizeGroups trims, drops empties and dedupes group names, preserving
// first-seen order. It always returns a non-nil slice.
func NormalizeGroups(groups []string) []string {
	out := make([]string, 0, len(groups))
	seen := make(map[string]bool, len(groups))
	for _, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		out = append(out, g)
	}
	return out
}

// Hub is the live connection state for a connected agent.
type Hub struct {
	AgentID   string
	heartbeat int32
	lastSeen  time.Time
	sendCh    chan *agentpb.ServerMessage
	// doneCh is closed by unbind to broadcast "hub is gone". Send selects on
	// it so a blocked send wakes up immediately; sendCh itself is NEVER
	// closed, which rules out the send-on-closed-channel panic (and the data
	// race the detector reports for concurrent send vs close) by construction.
	doneCh chan struct{}
	// closed is set under mu in unbind before doneCh is closed, so Send can
	// fail fast once the hub is unbound.
	closed       bool
	stream       agentpb.AgentService_ConnectServer
	tunnel       *Coordinator // reverse TCP tunnels (nil = disabled)
	mu           sync.RWMutex
	termHandlers map[string]func(*agentpb.TerminalOutput)
	// Generic response handlers keyed by op_id / exec_id / session_id.
	respHandlers map[string]func(*agentpb.AgentMessage)
	// Latest metrics sample (for REST polling).
	lastMetrics *agentpb.MetricsSample
	// Back-reference to registry so metrics can update the persisted Agent.
	registry *Registry
}

// NewRegistry creates a registry, loading any persisted agents from
// dataDir/agents.json. dataDir may be empty (tests / in-memory mode), in
// which case no persistence is attempted.
func NewRegistry(dataDir string, log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	r := &Registry{
		agents:   make(map[string]*Agent),
		hubs:     make(map[string]*Hub),
		tokens:   make(map[string]string),
		enroll:   make(map[string]*enrollTicket),
		upgrades: make(map[string]*UpgradeState),
		dataDir:  dataDir,
		log:      log,
	}
	if dataDir != "" {
		if err := r.loadAgents(); err != nil {
			log.Warn("load persisted agents", "err", err)
		} else {
			log.Info("loaded persisted agents", "count", len(r.agents))
		}
		if err := r.loadEnroll(); err != nil {
			log.Warn("load persisted enroll tokens", "err", err)
		} else {
			log.Info("loaded persisted enroll tokens", "count", len(r.enroll))
		}
	}
	return r
}

// agentsFile is the path to the persisted registry file.
func (r *Registry) agentsFile() string {
	if r.dataDir == "" {
		return ""
	}
	return filepath.Join(r.dataDir, "agents.json")
}

// loadAgents reads dataDir/agents.json and rebuilds the agents + tokens maps.
// Status is reset to "offline" (no live hub until the agent reconnects).
func (r *Registry) loadAgents() error {
	path := r.agentsFile()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var raw map[string]persistedAgent
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, p := range raw {
		a := &Agent{
			ID:                   id,
			Hostname:             p.Hostname,
			OS:                   p.OS,
			Arch:                 p.Arch,
			Distro:               p.Distro,
			Version:              p.Version,
			Status:               "offline",
			Registered:           p.Registered,
			Groups:               migratePersistedGroups(p),
			Tags:                 p.Tags,
			Uptime:               p.Uptime,
			CPUCores:             p.CPUCores,
			MemTotal:             p.MemTotal,
			InternalIP:           p.InternalIP,
			PublicIP:             p.PublicIP,
			IPv6Addrs:            p.IPv6Addrs,
			Location:             p.Location,
			Price:                p.Price,
			Currency:             p.Currency,
			BillingCycle:         p.BillingCycle,
			ExpiresAt:            p.ExpiresAt,
			AutoRenewal:          p.AutoRenewal,
			TrafficLimitGB:       p.TrafficLimitGB,
			TrafficCalcType:      p.TrafficCalcType,
			TrafficResetDay:      p.TrafficResetDay,
			RenewalURL:           p.RenewalURL,
			ProbeEnabled:         p.ProbeEnabled,
			ProbeTargets:         p.ProbeTargets,
			Notes:                p.Notes,
			AuthToken:            p.AuthToken,
			ServerAddr:           p.ServerAddr,
			RedirectFailedTarget: p.RedirectFailedTarget,
		}
		if a.Tags == nil {
			a.Tags = []string{}
		}
		r.agents[id] = a
		if p.AuthToken != "" {
			r.tokens[p.AuthToken] = id
		}
	}
	return nil
}

// persistAgentsLocked writes the agent registry to disk. Caller must hold r.mu.
func (r *Registry) persistAgentsLocked() error {
	path := r.agentsFile()
	if path == "" {
		return nil
	}
	raw := make(map[string]persistedAgent, len(r.agents))
	for id, a := range r.agents {
		raw[id] = persistedAgent{
			Hostname:             a.Hostname,
			OS:                   a.OS,
			Arch:                 a.Arch,
			Distro:               a.Distro,
			Version:              a.Version,
			Registered:           a.Registered,
			Groups:               a.Groups,
			Tags:                 a.Tags,
			Uptime:               a.Uptime,
			CPUCores:             a.CPUCores,
			MemTotal:             a.MemTotal,
			InternalIP:           a.InternalIP,
			PublicIP:             a.PublicIP,
			IPv6Addrs:            a.IPv6Addrs,
			Location:             a.Location,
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
			ProbeTargets:         a.ProbeTargets,
			Notes:                a.Notes,
			AuthToken:            a.AuthToken,
			ServerAddr:           a.ServerAddr,
			RedirectFailedTarget: a.RedirectFailedTarget,
		}
	}
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func (r *Registry) IssueEnrollToken() string {
	tok := randomToken(24)
	r.mu.Lock()
	r.enroll[tok] = &enrollTicket{
		Created: time.Now(),
		Expires: time.Now().Add(24 * time.Hour),
	}
	_ = r.persistEnrollLocked()
	r.mu.Unlock()
	return tok
}

// enrollFile is the path to the persisted enroll-ticket file.
func (r *Registry) enrollFile() string {
	if r.dataDir == "" {
		return ""
	}
	return filepath.Join(r.dataDir, "enroll.json")
}

// persistEnrollLocked writes enroll tickets to disk (0600: tokens are
// secrets). Caller must hold r.mu.
func (r *Registry) persistEnrollLocked() error {
	path := r.enrollFile()
	if path == "" {
		return nil
	}
	data, err := json.MarshalIndent(r.enroll, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// loadEnroll reads persisted enroll tickets, dropping expired ones.
func (r *Registry) loadEnroll() error {
	path := r.enrollFile()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var raw map[string]*enrollTicket
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for tok, t := range raw {
		if t == nil || t.Used || now.After(t.Expires) {
			continue
		}
		r.enroll[tok] = t
	}
	return nil
}

func (r *Registry) Register(ctx context.Context, req *agentpb.RegisterRequest, authToken string) (*Hub, *agentpb.RegisterResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	const (
		heartbeatSec = 30
		sessionKeep  = 60
	)

	if authToken != "" || req.GetEnrollToken() == "" {
		agentID := req.GetAgentId()
		if agentID == "" {
			return nil, nil, errors.New("missing agent_id on reconnect")
		}
		if authToken != "" {
			if id, ok := r.tokens[stripBearer(authToken)]; !ok || id != agentID {
				return nil, nil, errors.New("invalid auth token")
			}
		}
		a := r.agents[agentID]
		if a == nil {
			return nil, nil, fmt.Errorf("unknown agent %q", agentID)
		}
		applyReg(a, req)
		a.Status = "online"
		a.LastSeen = time.Now()
		if upg, ok := r.upgrades[agentID]; ok {
			if req.GetAgentVersion() == upg.TargetVersion || req.GetReconnectReason() == "upgrade" || upg.TargetVersion == "" {
				delete(r.upgrades, agentID)
			}
		}
		_ = r.persistAgentsLocked() // persist updated hostname/os/etc.

		hub := newHub(agentID, heartbeatSec, r)
		hub.tunnel = r.tunnel
		// The agent reconnected: drop tunnels bound to the old stream's hub.
		if r.tunnel != nil {
			r.tunnel.CloseByAgent(agentID)
		}
		r.hubs[agentID] = hub
		return hub, &agentpb.RegisterResponse{
			Ok:                   true,
			AgentId:              agentID,
			HeartbeatIntervalSec: heartbeatSec,
			SessionKeepSec:       sessionKeep,
			TrafficResetDay:      int32(normTrafficResetDay(a.TrafficResetDay)),
			ProbeTargets:         EffectiveProbeTargets(a),
			ServerAddr:           r.dialTarget(),
		}, nil
	}

	ticket := r.enroll[req.GetEnrollToken()]
	if ticket == nil {
		return nil, nil, errors.New("invalid enroll token")
	}
	if ticket.Used {
		return nil, nil, errors.New("enroll token already used")
	}
	if time.Now().After(ticket.Expires) {
		delete(r.enroll, req.GetEnrollToken())
		_ = r.persistEnrollLocked()
		return nil, nil, errors.New("enroll token expired")
	}
	ticket.Used = true
	delete(r.enroll, req.GetEnrollToken())
	_ = r.persistEnrollLocked()

	agentID := req.GetAgentId()
	if agentID == "" {
		agentID = randomToken(12)
	}
	authTokenNew := randomToken(32)
	a := &Agent{
		ID:         agentID,
		Registered: time.Now(),
		Status:     "online",
		LastSeen:   time.Now(),
		Tags:       []string{},
		AuthToken:  authTokenNew,
	}
	applyReg(a, req)
	delete(r.upgrades, agentID)
	r.agents[agentID] = a
	r.tokens[authTokenNew] = agentID
	_ = r.persistAgentsLocked() // safe: caller holds r.mu

	hub := newHub(agentID, heartbeatSec, r)
	hub.tunnel = r.tunnel
	// Fresh enroll for a known agent id: drop stale tunnels as above.
	if r.tunnel != nil {
		r.tunnel.CloseByAgent(agentID)
	}
	r.hubs[agentID] = hub
	r.log.Info("agent registered", "agent_id", agentID, "hostname", req.GetHostname())
	return hub, &agentpb.RegisterResponse{
		Ok:                   true,
		AgentId:              agentID,
		AuthToken:            authTokenNew,
		HeartbeatIntervalSec: heartbeatSec,
		SessionKeepSec:       sessionKeep,
		TrafficResetDay:      int32(normTrafficResetDay(a.TrafficResetDay)),
		ProbeTargets:         EffectiveProbeTargets(a),
		ServerAddr:           r.dialTarget(),
	}, nil
}

func applyReg(a *Agent, req *agentpb.RegisterRequest) {
	if h := req.GetHostname(); h != "" {
		a.Hostname = h
	}
	if v := req.GetOs(); v != "" {
		a.OS = v
	}
	if v := req.GetArch(); v != "" {
		a.Arch = v
	}
	if v := req.GetDistro(); v != "" {
		a.Distro = v
	}
	if v := req.GetAgentVersion(); v != "" {
		a.Version = v
	}
	if v := req.GetUptime(); v > 0 {
		a.Uptime = v
	}
	if v := req.GetCpuCores(); v > 0 {
		a.CPUCores = v
	}
	if v := req.GetMemTotal(); v > 0 {
		a.MemTotal = v
	}
	if v := req.GetInternalIp(); v != "" {
		a.InternalIP = v
	}
	if v := req.GetPublicIp(); v != "" {
		a.PublicIP = v
	}
	// Only overwrite when reported: old agents never send ipv6_addrs and must
	// not wipe the list a newer agent stored before.
	if v := req.GetIpv6Addrs(); len(v) > 0 {
		a.IPv6Addrs = append([]string(nil), v...)
	}
	if v := req.GetLocation(); v != "" {
		a.Location = v
	}
	a.ReconnectReason = req.GetReconnectReason()
	// The dial address and redirect failure are only overwritten when
	// the agent reports an address at all: old agents send neither
	// field, and must not clear a value a newer agent stored.
	if v := req.GetServerAddr(); v != "" {
		a.ServerAddr = v
		a.RedirectFailedTarget = req.GetRedirectFailedTarget()
	}
}

func (r *Registry) ListAgents() []*Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Agent, 0, len(r.agents))
	for _, a := range r.agents {
		cp := *a
		out = append(out, &cp)
	}
	// Map iteration order is randomized in Go, so return a stable order or the
	// host list reshuffles on every refresh. Registration time keeps a host in
	// the same slot across calls; ID is a deterministic tiebreaker for agents
	// registered in the same instant (or with a zero timestamp).
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Registered.Equal(out[j].Registered) {
			return out[i].Registered.Before(out[j].Registered)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (r *Registry) GetAgent(id string) *Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if a, ok := r.agents[id]; ok {
		cp := *a
		return &cp
	}
	return nil
}

func (r *Registry) Hub(id string) *Hub {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hubs[id]
}

// SetAgentGroups replaces the group list for an agent. Names are trimmed,
// emptied and deduped; an empty list means the host is ungrouped.
func (r *Registry) SetAgentGroups(id string, groups []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[id]
	if !ok {
		return fmt.Errorf("agent not found")
	}
	a.Groups = NormalizeGroups(groups)
	_ = r.persistAgentsLocked()
	return nil
}

// SetAgentTags sets tags for an agent.
func (r *Registry) SetAgentTags(id string, tags []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[id]
	if !ok {
		return fmt.Errorf("agent not found")
	}
	a.Tags = tags
	_ = r.persistAgentsLocked()
	return nil
}

// ClearReconnectReason clears the one-shot reconnect reason for an agent after
// it has been consumed by the alert engine, ensuring subsequent checks behave normally.
func (r *Registry) ClearReconnectReason(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.agents[id]; ok {
		a.ReconnectReason = ""
	}
}

// SetAgentUpgrading marks an agent as actively undergoing an upgrade.
func (r *Registry) SetAgentUpgrading(agentID, targetVersion string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upgrades[agentID] = &UpgradeState{
		TargetVersion: targetVersion,
		Stage:         "dispatched",
		StartedAt:     time.Now(),
	}
}

// SetAgentUpgradeProgress updates the current progress stage of an agent upgrade.
func (r *Registry) SetAgentUpgradeProgress(agentID, stage, errStr string) {
	r.mu.Lock()
	st, ok := r.upgrades[agentID]
	if !ok {
		st = &UpgradeState{
			StartedAt: time.Now(),
		}
		r.upgrades[agentID] = st
	}
	// Only the first transition into "error" notifies; repeated error
	// progress frames for the same upgrade must not re-alert.
	becameError := stage == "error" && st.Stage != "error"
	if stage != "" {
		st.Stage = stage
	}
	if errStr != "" {
		st.Error = errStr
	}
	var (
		fn            func(string, string, string, string)
		hostname      string
		targetVersion string
	)
	if becameError && r.onUpgradeFailed != nil {
		fn = r.onUpgradeFailed
		targetVersion = st.TargetVersion
		if ag, ok := r.agents[agentID]; ok && ag != nil {
			hostname = ag.Hostname
		}
	}
	r.mu.Unlock()

	if fn != nil {
		go fn(agentID, hostname, targetVersion, errStr)
	}
}

// GetAgentUpgrade returns the active upgrade state for an agent, if any.
// States older than 180 seconds are automatically expired.
func (r *Registry) GetAgentUpgrade(agentID string) *UpgradeState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.upgrades[agentID]
	if !ok {
		return nil
	}
	if time.Since(st.StartedAt) > 180*time.Second {
		delete(r.upgrades, agentID)
		return nil
	}
	cp := *st
	return &cp
}

// ClearAgentUpgrade removes the upgrade state for an agent.
func (r *Registry) ClearAgentUpgrade(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.upgrades, agentID)
}

// HostBillingConfig carries optional user-managed finance, traffic quota and note configs for a host.
type HostBillingConfig struct {
	Price           float64           `json:"price"`
	Currency        string            `json:"currency"`
	BillingCycle    string            `json:"billing_cycle"`
	ExpiresAt       string            `json:"expires_at"`
	AutoRenewal     bool              `json:"auto_renewal"`
	TrafficLimitGB  float64           `json:"traffic_limit_gb"`
	TrafficCalcType string            `json:"traffic_calc_type"`
	TrafficResetDay int               `json:"traffic_reset_day"`
	RenewalURL      string            `json:"renewal_url"`
	ProbeEnabled    bool              `json:"probe_enabled"`
	ProbeTargets    map[string]string `json:"probe_targets"`
	Notes           string            `json:"notes"`
}

// normTrafficResetDay clamps the panel-configured billing reset day to the
// range the agent supports (1..28); 0/unset means the 1st of the month.
func normTrafficResetDay(d int) int {
	if d < 1 || d > 28 {
		return 1
	}
	return d
}

// Carrier keys of the three-carrier network quality monitoring (三网监控).
// They key Agent.ProbeTargets, RegisterResponse.probe_targets and
// MetricsSample.probe_results. The map-based design leaves room for a fourth
// carrier (e.g. "bytedance") later without touching the protocol.
const (
	carrierTelecom = "telecom" // 电信
	carrierUnicom  = "unicom"  // 联通
	carrierMobile  = "mobile"  // 移动
)

// zstaticCarrierCodes maps carrier keys to the carrier code embedded in
// Zstatic CDN node hostnames.
var zstaticCarrierCodes = map[string]string{
	carrierTelecom: "ct",
	carrierUnicom:  "cu",
	carrierMobile:  "cm",
}

// zstaticProvinceCodes maps Chinese province/municipality/autonomous-region
// names (with the 省/市/自治区 suffixes already stripped) to Zstatic node
// province codes.
var zstaticProvinceCodes = map[string]string{
	"北京": "bj", "天津": "tj", "上海": "sh", "重庆": "cq",
	"河北": "he", "山西": "sx", "辽宁": "ln", "吉林": "jl", "黑龙江": "hl",
	"江苏": "js", "浙江": "zj", "安徽": "ah", "福建": "fj", "江西": "jx",
	"山东": "sd", "河南": "ha", "湖北": "hb", "湖南": "hn",
	"广东": "gd", "海南": "hi", "四川": "sc", "贵州": "gz", "云南": "yn",
	"陕西": "sn", "甘肃": "gs", "青海": "qh",
	"内蒙古": "nm", "广西": "gx", "西藏": "xz", "宁夏": "nx", "新疆": "xj",
}

// zstaticProvinceSuffixes are trimmed (longest first) from the leading
// segment of a host location string.
var zstaticProvinceSuffixes = []string{
	"特别行政区", "壮族自治区", "回族自治区", "维吾尔自治区", "自治区", "省", "市",
}

// mainlandProvinceAliases maps the English/pinyin province names ip-api
// returns when the translation has no entry for the region ("Zhejiang",
// "Inner Mongolia") to the same Zstatic codes. The country name is already
// localized ("中国"), but regionName is not, so a mainland host commonly
// reports "Zhejiang-杭州" and must still count as domestic.
var mainlandProvinceAliases = map[string]string{
	"beijing": "bj", "tianjin": "tj", "shanghai": "sh", "chongqing": "cq",
	"hebei": "he", "shanxi": "sx", "shaanxi": "sn", "liaoning": "ln",
	"jilin": "jl", "heilongjiang": "hl", "jiangsu": "js", "zhejiang": "zj",
	"anhui": "ah", "fujian": "fj", "jiangxi": "jx", "shandong": "sd",
	"henan": "ha", "hubei": "hb", "hunan": "hn", "guangdong": "gd",
	"hainan": "hi", "sichuan": "sc", "guizhou": "gz", "yunnan": "yn",
	"gansu": "gs", "qinghai": "qh", "inner mongolia": "nm", "nei mongol": "nm",
	"guangxi": "gx", "guangxi zhuang": "gx", "tibet": "xz", "xizang": "xz",
	"ningxia": "nx", "ningxia hui": "nx", "xinjiang": "xj", "xinjiang uygur": "xj",
}

// mainlandProvinceSuffixesEN are trimmed from an English region name before
// the alias lookup ("Inner Mongolia Autonomous Region").
var mainlandProvinceSuffixesEN = []string{
	" autonomous region", " province", " municipality", " sheng", " shi", " sar",
}

// mainlandRegionAlias resolves an English/pinyin region name to a Zstatic
// province code, tolerating case and administrative suffixes.
func mainlandRegionAlias(region string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(region))
	if code, ok := mainlandProvinceAliases[s]; ok {
		return code, true
	}
	for _, suffix := range mainlandProvinceSuffixesEN {
		s = strings.TrimSuffix(s, suffix)
	}
	if code, ok := mainlandProvinceAliases[s]; ok {
		return code, true
	}
	return "", false
}

// probeHostRe matches a DNS hostname label sequence (IPv6 literals are
// accepted separately via net.ParseIP).
var probeHostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// mainlandProvinceCode resolves the Zstatic province code from a host location
// string such as "浙江省-杭州市", "浙江 杭州" or "黑龙江省". ok is false when the
// string does not denote a mainland-China province — a foreign region ("Tokyo"),
// a special administrative region ("香港") or text that is not a place at all.
func mainlandProvinceCode(location string) (code string, ok bool) {
	s := strings.TrimSpace(location)
	if s == "" {
		return "", false
	}
	// Multi-word English names ("Inner Mongolia") must be matched before the
	// separator split below cuts them at the first space.
	if code, ok := mainlandRegionAlias(s); ok {
		return code, true
	}
	// Keep the leading province segment before any city separator.
	for _, sep := range []string{"-", "–", " ", ",", "，", "/"} {
		if i := strings.Index(s, sep); i > 0 {
			s = s[:i]
			break
		}
	}
	if code, ok := zstaticProvinceCodes[s]; ok {
		return code, true
	}
	// Strip administrative suffixes ("内蒙古自治区" → "内蒙古"), re-checking
	// after each strip ("广西壮族自治区" keeps "广西").
	for {
		trimmed := false
		for _, suffix := range zstaticProvinceSuffixes {
			if strings.HasSuffix(s, suffix) {
				s = strings.TrimSuffix(s, suffix)
				trimmed = true
				break
			}
		}
		if code, ok := zstaticProvinceCodes[s]; ok {
			return code, true
		}
		if !trimmed {
			break
		}
	}
	// Concatenated forms ("广东深圳", "浙江杭州"): match the leading name.
	for name, code := range zstaticProvinceCodes {
		if strings.HasPrefix(s, name) {
			return code, true
		}
	}
	// English/pinyin forms ("Zhejiang", "Inner Mongolia"): ip-api localizes the
	// country name but not the region name, so a mainland host usually arrives
	// here as "Zhejiang-杭州" rather than "浙江省-杭州市".
	if code, ok := mainlandRegionAlias(s); ok {
		return code, true
	}
	return "", false
}

// IsMainlandLocation reports whether the registration location string denotes a
// mainland-China host. The agent stores the ip-api region/city ("浙江省-杭州市")
// and falls back to the localized country name ("中国") when the region is
// empty, so both shapes are accepted. Hong Kong/Macao/Taiwan are deliberately
// treated as non-mainland: they reach get.docker.com fine, so the domestic
// mirror set is not the right first choice there.
func IsMainlandLocation(location string) bool {
	if _, ok := mainlandProvinceCode(location); ok {
		return true
	}
	s := strings.TrimSpace(location)
	for _, prefix := range []string{"中国大陆", "中国内地", "中国", "China", "Mainland China"} {
		if !strings.HasPrefix(s, prefix) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(s, prefix))
		for _, region := range []string{"香港", "澳门", "澳門", "台湾", "臺灣", "Hong Kong", "Macau", "Macao", "Taiwan"} {
			if strings.HasPrefix(rest, region) {
				return false
			}
		}
		return true
	}
	return false
}

// zstaticProvinceCode resolves the Zstatic province code from a host location
// string such as "浙江省-杭州市", "浙江 杭州" or "黑龙江省". Unrecognized
// (or empty) locations fall back to Beijing ("bj"), whose nodes are reachable
// from every carrier.
func zstaticProvinceCode(location string) string {
	if code, ok := mainlandProvinceCode(location); ok {
		return code
	}
	return "bj"
}

// DefaultProbeTargets builds the built-in three-carrier probe targets from
// the host location: one Zstatic CDN node per carrier in the host's province
// (bj fallback). These are TCP-ping endpoints, so the port is always 80.
func DefaultProbeTargets(location string) map[string]string {
	province := zstaticProvinceCode(location)
	targets := make(map[string]string, len(zstaticCarrierCodes))
	for carrier, code := range zstaticCarrierCodes {
		targets[carrier] = fmt.Sprintf("%s-%s-v4.ip.zstaticcdn.com:80", province, code)
	}
	return targets
}

// EffectiveProbeTargets resolves the per-carrier probe targets of an agent:
// nil when the host has network quality monitoring switched off; the stored
// per-host targets when at least one carrier has one; otherwise the built-in
// Zstatic CDN nodes for the host location. Carriers mapped to an empty value
// are never probed.
func EffectiveProbeTargets(a *Agent) map[string]string {
	if a == nil || !a.ProbeEnabled {
		return nil
	}
	targets := make(map[string]string, len(a.ProbeTargets))
	for carrier, target := range a.ProbeTargets {
		if s := strings.TrimSpace(target); s != "" {
			targets[carrier] = s
		}
	}
	if len(targets) > 0 {
		return targets
	}
	return DefaultProbeTargets(a.Location)
}

// normalizeProbeTargets validates user-supplied per-carrier probe targets:
// keys are limited to the three carriers; an empty value disables that
// carrier. Each non-empty value must be a "host[:port]" TCP endpoint (no URL
// scheme, no spaces); the port defaults to 80 and must be 1..65535.
func normalizeProbeTargets(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for key, value := range raw {
		carrier := strings.ToLower(strings.TrimSpace(key))
		if _, ok := zstaticCarrierCodes[carrier]; !ok {
			return nil, fmt.Errorf("未知运营商 %q（仅支持 telecom / unicom / mobile）", key)
		}
		s := strings.TrimSpace(value)
		if s == "" {
			continue // empty value = that carrier is not probed
		}
		if len(s) > 512 {
			return nil, fmt.Errorf("探测目标过长（上限 512 字符）：%q", s)
		}
		if strings.Contains(s, "://") {
			return nil, fmt.Errorf("探测目标必须是 host[:port] 形式的 TCP 端点，不能带协议 scheme：%q", s)
		}
		if strings.ContainsAny(s, " \t\r\n") {
			return nil, fmt.Errorf("探测目标不能包含空格：%q", s)
		}
		host, port := s, "80"
		if h, p, err := net.SplitHostPort(s); err == nil {
			host, port = h, p
		}
		if port == "" {
			// "host:" — an explicit but empty port takes the default too.
			port = "80"
		}
		if host == "" {
			return nil, fmt.Errorf("探测目标缺少主机名：%q", s)
		}
		if strings.Contains(host, ":") {
			if net.ParseIP(host) == nil {
				return nil, fmt.Errorf("探测目标主机名非法：%q", host)
			}
		} else if !probeHostRe.MatchString(host) {
			return nil, fmt.Errorf("探测目标主机名非法：%q", host)
		}
		if len(host) > 253 {
			return nil, fmt.Errorf("探测目标主机名过长（上限 253 字符）：%q", host)
		}
		if port != "" {
			p, err := strconv.Atoi(port)
			if err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("探测目标端口必须在 1~65535：%q", s)
			}
		}
		out[carrier] = net.JoinHostPort(host, port)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// SetAgentBilling updates optional billing, traffic limits and notes for a host.
// NOTE: a changed TrafficResetDay/probe config reaches a connected agent
// immediately when the caller follows up with PushRuntimeConfig; offline
// agents receive it on their next (re)connect via RegisterResponse.
func (r *Registry) SetAgentBilling(id string, b HostBillingConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[id]
	if !ok {
		return fmt.Errorf("agent not found")
	}
	// Validate every field that can fail BEFORE touching the agent record so
	// a rejected config never leaves a half-mutated agent in memory.
	probeTargets, err := normalizeProbeTargets(b.ProbeTargets)
	if err != nil {
		return err
	}
	a.Price = b.Price
	a.Currency = b.Currency
	a.BillingCycle = b.BillingCycle
	a.ExpiresAt = b.ExpiresAt
	a.AutoRenewal = b.AutoRenewal
	a.TrafficLimitGB = b.TrafficLimitGB
	if b.TrafficCalcType == "" {
		a.TrafficCalcType = "both"
	} else {
		a.TrafficCalcType = b.TrafficCalcType
	}
	if b.TrafficResetDay <= 0 {
		a.TrafficResetDay = 1
	} else if b.TrafficResetDay > 28 {
		// The agent only supports reset days 1..28 (every month has 28
		// days); larger values would silently collapse to 1 there.
		a.TrafficResetDay = 28
	} else {
		a.TrafficResetDay = b.TrafficResetDay
	}
	a.RenewalURL = b.RenewalURL
	a.ProbeEnabled = b.ProbeEnabled
	a.ProbeTargets = probeTargets
	a.Notes = b.Notes
	_ = r.persistAgentsLocked()
	return nil
}

// dialTarget returns the current dial address ("" = follow the panel address).
func (r *Registry) dialTarget() string {
	if r.DialTarget == nil {
		return ""
	}
	return strings.TrimSpace(r.DialTarget())
}

// runtimeConfigFor builds the per-host runtime config the agent applies
// live (probe targets, traffic reset day) plus the current dial address,
// mirroring what RegisterResponse carries on (re)connect.
func (r *Registry) runtimeConfigFor(a *Agent, dialTarget string) *agentpb.ConfigUpdate {
	return &agentpb.ConfigUpdate{
		ProbeTargets:    EffectiveProbeTargets(a),
		TrafficResetDay: int32(normTrafficResetDay(a.TrafficResetDay)),
		ServerAddr:      dialTarget,
	}
}

// PushRuntimeConfig sends the agent's current per-host runtime config
// (probe targets + traffic reset day, same semantics as the RegisterResponse
// fields) to its live hub, so a billing-modal edit applies without waiting
// for a reconnect. Best-effort: returns false for offline/unknown agents —
// they pick the config up from RegisterResponse on their next (re)connect.
func (r *Registry) PushRuntimeConfig(id string) bool {
	target := r.dialTarget()
	r.mu.RLock()
	a, okA := r.agents[id]
	hub, okH := r.hubs[id]
	if !okA || !okH {
		r.mu.RUnlock()
		return false
	}
	cfg := r.runtimeConfigFor(a, target)
	r.mu.RUnlock()
	return hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_ConfigUpdate{ConfigUpdate: cfg},
	})
}

// BroadcastRuntimeConfig pushes the current runtime config (including
// the dial address, if any) to every connected agent. It is fired
// when agent.grpc_host is saved, so a control-plane move takes effect
// immediately instead of waiting for each agent to reconnect; offline
// agents receive the same value from RegisterResponse on their next
// (re)connect. Returns how many agents were pushed to.
func (r *Registry) BroadcastRuntimeConfig() int {
	target := r.dialTarget()
	r.mu.RLock()
	type pending struct {
		hub *Hub
		cfg *agentpb.ConfigUpdate
	}
	pendingList := make([]pending, 0, len(r.hubs))
	for id, hub := range r.hubs {
		if hub == nil {
			continue
		}
		if a, ok := r.agents[id]; ok {
			pendingList = append(pendingList, pending{hub: hub, cfg: r.runtimeConfigFor(a, target)})
		}
	}
	r.mu.RUnlock()

	if len(pendingList) == 0 {
		return 0
	}
	r.log.Info("broadcasting runtime config", "agents", len(pendingList), "grpc_host", target)

	done := make(chan struct{})
	var pushed atomic.Int32
	go func() {
		var wg sync.WaitGroup
		wg.Add(len(pendingList))
		for _, p := range pendingList {
			go func(h *Hub, cfg *agentpb.ConfigUpdate) {
				defer wg.Done()
				if h.Send(&agentpb.ServerMessage{
					Payload: &agentpb.ServerMessage_ConfigUpdate{ConfigUpdate: cfg},
				}) {
					pushed.Add(1)
				}
			}(p.hub, p.cfg)
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(broadcastTimeout):
		r.log.Warn("runtime config broadcast timed out", "agents", len(pendingList))
	}
	return int(pushed.Load())
}

// PushTrafficCorrection sends a one-time manual override of the agent's
// monthly traffic totals (bytes) to its live hub, e.g. to repair a
// corrupted total. The agent sets MonthRx/MonthTx to the supplied values
// and persists them; later samples only add deltas observed after the
// correction. Returns false for offline/unknown agents or when the hub
// cannot accept the message — the correction is then not applied and the
// caller must surface that instead of reporting success. An old agent
// that does not know this message ignores it, so callers should only
// offer the correction for agents new enough to apply it.
func (r *Registry) PushTrafficCorrection(id string, rxBytes, txBytes uint64) bool {
	r.mu.RLock()
	_, okA := r.agents[id]
	hub, okH := r.hubs[id]
	r.mu.RUnlock()
	if !okA || !okH {
		return false
	}
	return hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_TrafficCorrect{
			TrafficCorrect: &agentpb.TrafficCorrect{RxBytes: rxBytes, TxBytes: txBytes},
		},
	})
}

// RenameGroup rewrites oldName to newName inside every agent's group list
// and returns how many records changed. Passing an empty newName removes
// the group from the lists (used when a group is deleted) so hosts are never
// left pointing at a group that no longer exists. Renaming onto a name the
// host already has dedupes instead of doubling the entry.
func (r *Registry) RenameGroup(oldName, newName string) int {
	if oldName == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.agents {
		if !a.HasGroup(oldName) {
			continue
		}
		kept := make([]string, 0, len(a.Groups))
		renamed := false
		for _, g := range a.Groups {
			if g != oldName {
				kept = append(kept, g)
				continue
			}
			// Drop the old name; re-add the new one only if the host
			// doesn't already carry it.
			if newName != "" && !renamed && !a.HasGroup(newName) {
				kept = append(kept, newName)
				renamed = true
			}
		}
		a.Groups = kept
		n++
	}
	if n > 0 {
		_ = r.persistAgentsLocked()
	}
	return n
}

// broadcastTimeout bounds a maintenance broadcast so a shutdown is never
// blocked by a slow or wedged agent connection.
const broadcastTimeout = 3 * time.Second

// BroadcastMaintenance sends a maintenance notice to all currently connected agents.
// Called prior to graceful server shutdown or restart so agents persist a
// "maintenance" reconnect reason and the alert engine stays quiet (see AGENTS.md 8.6).
//
// The hub list is snapshotted under the read lock but frames are sent outside
// it: Hub.Send may block up to 5s per agent when the outbound channel is full,
// and holding r.mu across that would stall ListAgents/Hub — and therefore every
// HTTP request that resolves a host — for the whole broadcast.
func (r *Registry) BroadcastMaintenance(reason string, durationSec int) {
	r.mu.RLock()
	hubs := make([]*Hub, 0, len(r.hubs))
	for _, hub := range r.hubs {
		if hub != nil {
			hubs = append(hubs, hub)
		}
	}
	r.mu.RUnlock()

	if len(hubs) == 0 {
		return
	}
	r.log.Info("broadcasting maintenance notice", "reason", reason, "agents", len(hubs))

	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(len(hubs))
		for _, hub := range hubs {
			go func(h *Hub) {
				defer wg.Done()
				// Build a fresh message per hub; protobuf messages must not be
				// shared across goroutines that may lazily populate caches.
				h.Send(&agentpb.ServerMessage{
					Payload: &agentpb.ServerMessage_Maintenance{
						Maintenance: &agentpb.MaintenanceNotice{
							Reason:              reason,
							ExpectedDurationSec: int32(durationSec),
						},
					},
				})
			}(hub)
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(broadcastTimeout):
		r.log.Warn("maintenance broadcast timed out", "reason", reason, "agents", len(hubs))
	}
}

// CountOnline returns how many agents are currently connected.
func (r *Registry) CountOnline() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, a := range r.agents {
		if a.Status == "online" {
			n++
		}
	}
	return n
}

// CountByGroup returns how many agents belong to the given group name.
func (r *Registry) CountByGroup(name string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, a := range r.agents {
		if a.HasGroup(name) {
			n++
		}
	}
	return n
}

// DeleteAgent removes an agent from the registry, closes its active stream
// (if any), and tears down any reverse tunnels bound to it.
func (r *Registry) DeleteAgent(id string) error {
	r.mu.Lock()
	if _, ok := r.agents[id]; !ok {
		r.mu.Unlock()
		return fmt.Errorf("agent not found")
	}
	hub := r.hubs[id]
	tun := r.tunnel
	delete(r.agents, id)
	delete(r.hubs, id)
	delete(r.upgrades, id)
	// Clean up auth tokens pointing to this agent.
	for tok, aid := range r.tokens {
		if aid == id {
			delete(r.tokens, tok)
		}
	}
	_ = r.persistAgentsLocked()
	r.mu.Unlock()

	if hub != nil {
		hub.unbind()
	}
	if tun != nil {
		tun.CloseByAgent(id)
	}
	return nil
}

func (r *Registry) ReapStale() {
	r.mu.Lock()
	now := time.Now()
	// Snapshot the stale IDs under r.mu, then read hub.lastSeen under hub.mu:
	// lastSeen is also written by handleAgentMessage under hub.mu, and an
	// unsynchronized read here is a data race (torn time.Time on 32-bit).
	type staleHub struct {
		id        string
		heartbeat int32
	}
	var stale []staleHub
	for id, hub := range r.hubs {
		hub.mu.Lock()
		idle := now.Sub(hub.lastSeen)
		hb := hub.heartbeat
		hub.mu.Unlock()
		if idle > time.Duration(hb)*heartbeatGraceFactor*time.Second {
			stale = append(stale, staleHub{id: id, heartbeat: hb})
		}
	}
	for _, s := range stale {
		delete(r.hubs, s.id)
		if a, ok := r.agents[s.id]; ok {
			a.Status = "offline"
		}
		r.log.Info("agent reaped (stale)", "agent_id", s.id)
	}
	r.mu.Unlock()
}

// updateAgentMetrics writes the latest uptime and hardware info from a
// metrics sample back into the persisted Agent struct so the host list
// API always returns fresh values even without a live hub lookup.
func (r *Registry) updateAgentMetrics(agentID string, m *agentpb.MetricsSample) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[agentID]
	if !ok {
		return
	}
	if m.GetUptime() > 0 {
		a.Uptime = m.GetUptime()
	}
	if m.GetMemTotal() > 0 {
		a.MemTotal = m.GetMemTotal()
	}
	a.LastSeen = time.Now()
}

func newHub(agentID string, heartbeatSec int32, reg *Registry) *Hub {
	return &Hub{
		AgentID:      agentID,
		heartbeat:    heartbeatSec,
		lastSeen:     time.Now(),
		sendCh:       make(chan *agentpb.ServerMessage, 128),
		doneCh:       make(chan struct{}),
		termHandlers: make(map[string]func(*agentpb.TerminalOutput)),
		respHandlers: make(map[string]func(*agentpb.AgentMessage)),
		registry:     reg,
	}
}

// Done returns a channel that is closed when the hub's stream is unbound.
func (h *Hub) Done() <-chan struct{} {
	return h.doneCh
}

// IsClosed reports whether the hub's stream has been unbound or closed.
func (h *Hub) IsClosed() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.stream == nil || h.closed
}

func (h *Hub) bind(stream agentpb.AgentService_ConnectServer) bool {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return false
	}
	h.stream = stream
	h.mu.Unlock()
	go h.sendPump(stream)
	return true
}

func (h *Hub) unbind() {
	h.mu.Lock()
	h.stream = nil
	if !h.closed {
		h.closed = true
		// Wake blocked Senders via doneCh; sendCh itself is never closed so
		// a concurrent Send can neither panic nor race the detector (§8.10).
		// The closed-guard also makes a second unbind a safe no-op.
		close(h.doneCh)
	}
	// Snapshot all handlers and clear the maps BEFORE invoking callbacks: the
	// handlers (e.g. metrics-poll in metrics.Store) re-enter SetRespHandler to
	// deregister themselves, which would self-deadlock on this non-reentrant
	// mutex if we called them while still holding it. That deadlock pinned
	// hub.mu forever and froze every reader (LastMetrics, alert monitor).
	handlers := make(map[string]func(*agentpb.AgentMessage), len(h.respHandlers))
	for id, fn := range h.respHandlers {
		handlers[id] = fn
		delete(h.respHandlers, id)
	}
	for id := range h.termHandlers {
		delete(h.termHandlers, id)
	}
	h.mu.Unlock()
	for _, fn := range handlers {
		if fn != nil {
			fn(nil) // signal disconnection
		}
	}
}

func (h *Hub) sendPump(stream agentpb.AgentService_ConnectServer) {
	for {
		select {
		case msg := <-h.sendCh:
			if err := stream.Send(msg); err != nil {
				return
			}
		case <-h.doneCh:
			// Hub unbound: the stream is dead, drop the rest and exit.
			return
		}
	}
}

func (h *Hub) Send(msg *agentpb.ServerMessage) bool {
	// Check stream availability and closed state under read lock, then release
	// immediately before attempting the channel send. Holding RLock across a
	// blocking channel send causes write starvation on Go's write-preferring
	// sync.RWMutex: a pending unbind() Lock() would stall every subsequent
	// RLock reader (LastMetrics, ReapStale), freezing the alert monitor.
	//
	// sendCh is never closed (unbind closes doneCh instead), so the send below
	// cannot race a channel close: no panic, no recover, race-detector clean.
	// A concurrent unbind wakes the select via doneCh and Send returns false.
	h.mu.RLock()
	if h.stream == nil || h.closed {
		h.mu.RUnlock()
		slog.Default().Warn("hub.Send: stream is nil or hub closed", "agent_id", h.AgentID)
		return false
	}
	ch := h.sendCh
	done := h.doneCh
	h.mu.RUnlock()

	select {
	case ch <- msg:
		return true
	case <-done:
		return false
	case <-time.After(5 * time.Second):
		slog.Default().Warn("hub.Send: sendCh full after 5s", "agent_id", h.AgentID)
		return false
	}
}

// handleAgentMessage processes agent->server messages.
func (h *Hub) handleAgentMessage(msg *agentpb.AgentMessage) error {
	switch p := msg.Payload.(type) {
	case *agentpb.AgentMessage_Heartbeat:
		h.mu.Lock()
		h.lastSeen = time.Unix(p.Heartbeat.GetTs(), 0)
		h.mu.Unlock()
		h.Send(&agentpb.ServerMessage{Payload: &agentpb.ServerMessage_Heartbeat{
			Heartbeat: &agentpb.HeartbeatAck{Ts: p.Heartbeat.GetTs()},
		}})
		return nil
	case *agentpb.AgentMessage_Ack:
		h.dispatchResp(p.Ack.GetRef(), msg)
		return nil
	case *agentpb.AgentMessage_TermOut:
		h.mu.Lock()
		fn := h.termHandlers[p.TermOut.GetSessionId()]
		h.mu.Unlock()
		if fn != nil {
			fn(p.TermOut)
		}
		return nil
	case *agentpb.AgentMessage_FileChunk:
		h.dispatchResp(p.FileChunk.GetOpId(), msg)
		return nil
	case *agentpb.AgentMessage_ExecResult:
		h.dispatchResp(p.ExecResult.GetExecId(), msg)
		return nil
	case *agentpb.AgentMessage_ExecOutput:
		// Streaming exec output: routed to the same handler as the final
		// result, keyed by exec_id. dispatchResp never deletes the
		// handler, so chunks keep flowing until the ExecResult arrives.
		h.dispatchResp(p.ExecOutput.GetExecId(), msg)
		return nil
	case *agentpb.AgentMessage_Metrics:
		h.mu.Lock()
		h.lastMetrics = p.Metrics
		h.mu.Unlock()
		if h.registry != nil && p.Metrics.GetUptime() > 0 {
			h.registry.updateAgentMetrics(h.AgentID, p.Metrics)
		}
		h.dispatchResp("metrics-live", msg)
		h.dispatchResp("metrics-poll", msg)
		return nil
	case *agentpb.AgentMessage_Sysinfo:
		// SysInfo responses are keyed by kind in the query; we use the kind as ref.
		h.dispatchResp("sysinfo:"+p.Sysinfo.GetKind(), msg)
		return nil
	case *agentpb.AgentMessage_Docker:
		h.dispatchResp(p.Docker.GetOpId(), msg)
		return nil
	case *agentpb.AgentMessage_ScanProgress:
		h.dispatchResp(p.ScanProgress.GetScanId(), msg)
		return nil
	case *agentpb.AgentMessage_UpgradeProgress:
		h.dispatchResp("upgrade", msg)
		if h.registry != nil && p.UpgradeProgress != nil {
			h.registry.SetAgentUpgradeProgress(h.AgentID, p.UpgradeProgress.GetStage(), p.UpgradeProgress.GetError())
		}
		return nil
	case *agentpb.AgentMessage_TunnelData:
		if h.tunnel != nil {
			h.tunnel.handleData(p.TunnelData)
		}
		return nil
	case *agentpb.AgentMessage_TunnelClose:
		if h.tunnel != nil {
			h.tunnel.handleClose(p.TunnelClose)
		}
		return nil
	default:
		return nil
	}
}

// dispatchResp calls the registered response handler for the given ref, if any.
// The handler is NOT auto-deleted — streaming responses (FileChunk) need the
// handler to remain registered across multiple chunks. Callers remove the
// handler by calling SetRespHandler(ref, nil) when done (e.g. on EOF, Ack,
// or timeout).
func (h *Hub) dispatchResp(ref string, msg *agentpb.AgentMessage) {
	h.mu.Lock()
	fn := h.respHandlers[ref]
	h.mu.Unlock()
	if fn != nil {
		fn(msg)
	}
}

// SetRespHandler registers a one-shot handler for a response with the given ref.
func (h *Hub) SetRespHandler(ref string, fn func(*agentpb.AgentMessage)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if fn == nil {
		delete(h.respHandlers, ref)
	} else {
		h.respHandlers[ref] = fn
	}
}

// SetTermHandler registers a handler for terminal output of a session.
func (h *Hub) SetTermHandler(sessionID string, fn func(*agentpb.TerminalOutput)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if fn == nil {
		delete(h.termHandlers, sessionID)
	} else {
		h.termHandlers[sessionID] = fn
	}
}

// LastMetrics returns the most recent metrics sample.
func (h *Hub) LastMetrics() *agentpb.MetricsSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastMetrics
}

func stripBearer(t string) string {
	if len(t) > 7 && t[:7] == "Bearer " {
		return t[7:]
	}
	return t
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MockConnectForTest marks the hub as connected for unit tests without a real gRPC stream.
func (h *Hub) MockConnectForTest() {
	h.mu.Lock()
	h.stream = &mockConnectServer{}
	h.mu.Unlock()
}

type mockConnectServer struct {
	agentpb.AgentService_ConnectServer
}

// RecvForTest reads the next message sent to the agent's outbound channel.
func (h *Hub) RecvForTest(timeout time.Duration) (*agentpb.ServerMessage, bool) {
	select {
	case msg := <-h.sendCh:
		return msg, true
	case <-time.After(timeout):
		return nil, false
	}
}

// DispatchRespForTest dispatches a mock agent response to registered handlers.
func (h *Hub) DispatchRespForTest(ref string, msg *agentpb.AgentMessage) {
	h.dispatchResp(ref, msg)
}
