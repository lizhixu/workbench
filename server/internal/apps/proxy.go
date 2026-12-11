package apps

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/auth"
	"watchman/server/internal/cert"
	"watchman/server/internal/network"
	"watchman/server/internal/rpc"
)

// proxyConfigDir / proxyCertDir are host-side directories bind-mounted into
// the system-managed reverse-proxy container: vhosts land in conf.d as
// watchman-<app>.conf, certs in certs/<domain>.{crt,key}. Both are created by
// ensureProxyNginx — nothing assumes the operator prepared them by hand.
const (
	proxyConfigDir = "/opt/apps/nginx/conf.d"
	proxyCertDir   = "/opt/apps/nginx/certs"
	// nginxContainer names the system-managed reverse proxy — deliberately
	// OUTSIDE the user app namespace (watchman-app-*) so a user-deployed
	// nginx application can never shadow or collide with it, the same
	// reserved-name philosophy as dokploy-traefik. The container is created
	// and kept healthy by ensureProxyNginx (1Panel OpenResty model), never
	// expected to pre-exist.
	nginxContainer   = "watchman-proxy-nginx"
	writeChunkSize   = 64 * 1024
	fileWriteTimeout = 60 * time.Second
	// defaultProxyUpstreamPort is the loopback port used when an app
	// publishes no port at all. It marks "no port information", not a
	// real choice — see syncUpstream's sentinel repair.
	defaultProxyUpstreamPort = 8080
)

// ProxyHandler wires application domain bindings to the certificate hub and
// distributes generated Nginx vhost config + certs to the right host:
//
//   - local mode: the app's own host runs nginx, upstream is 127.0.0.1.
//   - gateway mode: a dedicated gateway host runs nginx for (possibly
//     offline/NAT-hidden) app hosts; upstream points at the app host's mesh
//     IP when available, falling back to its internal IP.
type ProxyHandler struct {
	reg          *rpc.Registry
	store        *Store
	hub          *cert.Hub
	networkStore *network.Store
	log          *slog.Logger
	// pushMu serializes cert/conf file pushes + nginx reloads across the
	// bind flow and the renewal re-push. The agent-side write session is
	// tracked per op id, so two concurrent writes to the same path could
	// interleave chunks; every push sequence takes this lock (binds are
	// rare user actions, re-pushes rarer still — contention is negligible).
	pushMu sync.Mutex
	// pendingMu serializes the check-then-start step of an async bind: two
	// concurrent 「保存」 clicks must not kick off two ACME orders for the
	// same domain set. It never covers the issuance itself (which runs in
	// the background) nor the host push of a completed bind.
	pendingMu sync.Mutex
	// bindMu serializes whole bind applies (validate → resolve → host push →
	// persist). pushMu only guards the agent write sessions, so two applies
	// could otherwise interleave: the reconciler completing an intent and a
	// user save racing it both render a vhost and then persist; the loser's
	// older snapshot could win, leaving nginx and apps.json describing
	// different bindings. Acquired before pendingMu, never after it.
	bindMu sync.Mutex
	// pendingWake nudges the pending-bind reconciler so a completed issuance
	// lands its vhost within a tick instead of waiting for the 30s scan.
	pendingWake chan struct{}
	// panelBaseURL resolves the panel's externally reachable base address
	// (see settings.BaseURL) for the http-01 serving-host forward. Nil keeps
	// forwarded http-01 disabled, matching the certificate hub's default.
	panelBaseURL func() string
	// requestBaseURL resolves the panel address from an inbound HTTP request
	// (fallback when no panel domain is bound) for bind-triggered background issuance.
	requestBaseURL func(*gin.Context) string
	// primaryPort resolves the panel's primary listen port so a forward vhost
	// running on the panel host itself can dial 127.0.0.1:<port> directly
	// instead of hairpinning through the public IP / security group.
	primaryPort func() string
	// panelDomain / panelDomains resolve the panel's bound domains (primary +
	// optional extra/alias domains). The panel answers ACME http-01 for them
	// itself, so merge expansion / renewal keeps them as live identifiers.
	panelDomain  func() string
	panelDomains func() []string
	// reconciledMu / reconciledHosts track hosts whose reverse proxy has been
	// reconciled at least once since startup (used by ReconcileHostOnce).
	reconciledMu    sync.Mutex
	reconciledHosts map[string]bool
}

// NewProxyHandler creates the reverse-proxy binding handlers.
func NewProxyHandler(reg *rpc.Registry, store *Store, hub *cert.Hub) *ProxyHandler {
	return &ProxyHandler{
		reg:             reg,
		store:           store,
		hub:             hub,
		log:             slog.Default(),
		pendingWake:     make(chan struct{}, 1),
		reconciledHosts: make(map[string]bool),
	}
}

// SetPrimaryPortProvider injects the panel's primary listen port provider.
func (h *ProxyHandler) SetPrimaryPortProvider(fn func() string) {
	h.primaryPort = fn
}

// SetPanelBaseURLProvider injects the panel address used as the http-01
// forward vhost's proxy target. Background issuance has no HTTP request to
// derive it from, so the wiring layer passes the same settings-based
// resolver the certificate hub's renewal path uses.
func (h *ProxyHandler) SetPanelBaseURLProvider(fn func() string) {
	h.panelBaseURL = fn
}

// SetRequestBaseURLProvider injects the per-request panel base URL resolver
// used by bindProxy when launching background certificate issuance.
func (h *ProxyHandler) SetRequestBaseURLProvider(fn func(*gin.Context) string) {
	h.requestBaseURL = fn
}

// SetPanelDomainProvider injects the panel's bound domain ("" when none), so
// merge expansion keeps the identifier the panel itself serves.
func (h *ProxyHandler) SetPanelDomainProvider(fn func() string) {
	h.panelDomain = fn
}

// SetPanelDomainsProvider injects all bound panel domains (primary + extras),
// taking precedence over SetPanelDomainProvider when set.
func (h *ProxyHandler) SetPanelDomainsProvider(fn func() []string) {
	h.panelDomains = fn
}

func (h *ProxyHandler) panelDomainSet() map[string]bool {
	set := make(map[string]bool)
	if h.panelDomains != nil {
		for _, d := range h.panelDomains() {
			if k := strings.ToLower(strings.TrimSpace(d)); k != "" {
				set[k] = true
			}
		}
		return set
	}
	if h.panelDomain != nil {
		if k := strings.ToLower(strings.TrimSpace(h.panelDomain())); k != "" {
			set[k] = true
		}
	}
	return set
}

// SetLogger overrides the structured logger (defaults to slog.Default()).
func (h *ProxyHandler) SetLogger(log *slog.Logger) {
	if log != nil {
		h.log = log
	}
}

// SetNetworkStore injects the overlay network store to resolve Tailscale mesh IPs.
func (h *ProxyHandler) SetNetworkStore(ns *network.Store) {
	h.networkStore = ns
}

// Register mounts the proxy binding routes (mutations audited by caller).
func (h *ProxyHandler) Register(writeRG *gin.RouterGroup) {
	writeRG.PUT("/apps/:id/proxy", h.bindProxy)
	writeRG.DELETE("/apps/:id/proxy", h.unbindProxy)
}

// proxyDomainReq is one domain of a bind request: the hostname plus an
// optional certificate override. Empty CertID means auto: the bind resolves
// the best usable covering certificate at save time (宝塔-style) and
// materializes its concrete ID into the stored binding.
type proxyDomainReq struct {
	Domain string `json:"domain"`
	CertID string `json:"cert_id"`
	// HTTPS opts this domain into TLS. Absent keeps the default (use a
	// certificate when one is available; plain HTTP otherwise), false means
	// plain HTTP only (no certificate matched or issued), true asks for HTTPS
	// (missing certificates are issued in the background).
	HTTPS *bool `json:"https,omitempty"`
	// ForceHTTPS opts this domain into the port-80 → HTTPS 301. Absent
	// or false means :80 serves the app directly over plain HTTP.
	ForceHTTPS bool `json:"force_https,omitempty"`
}

type proxyBindReq struct {
	// Domains is the complete binding set (full-replace semantics: what is
	// submitted is what the app serves afterwards).
	Domains []proxyDomainReq `json:"domains"`
	// Legacy single-domain fields for pre multi-domain clients; parsed into a
	// one-element Domains list. CertID is required here too.
	Domain string `json:"domain"`
	CertID string `json:"cert_id"`
	// Mode: "local" (nginx runs on the app host) | "gateway".
	Mode string `json:"mode"`
	// GatewayHostID names the nginx gateway host (required for mode=gateway).
	GatewayHostID string `json:"gateway_host_id"`
	// Upstream overrides the computed target, e.g. "127.0.0.1:8080" or a mesh IP.
	Upstream string `json:"upstream"`
	// WebSocket support adds the Upgrade/Connection proxy headers.
	// Pointer on purpose: absent means "no choice recorded" (see
	// Application.ProxyWebSocket) and renders exactly like the pre-change
	// behavior — Upgrade headers on. Only an explicit false turns them off.
	WebSocket *bool `json:"websocket,omitempty"`
	// AutoIssue (admin only) turns missing certificates into a background
	// issuance: the request is already applied over plain HTTP and the intent
	// is kept for the reconciler to upgrade it to HTTPS, so callers never block
	// on a multi-minute ACME flow. AccountID / Challenge select how that
	// issuance runs.
	AutoIssue     bool   `json:"auto_issue,omitempty"`
	AccountID     string `json:"account_id,omitempty"`
	Challenge     string `json:"challenge,omitempty"`
	MergeCertID   string `json:"merge_cert_id,omitempty"`
	SeparateCerts bool   `json:"separate_certs,omitempty"`
}

// websocketEnabled resolves the effective WebSocket choice: nil (legacy
// records, binds that did not send the field) means on, matching the
// pre-change behavior where Upgrade headers were always rendered.
func websocketEnabled(p *bool) bool { return p == nil || *p }

// domainCertPair is one resolved (binding, certificate) pair, normalized to
// the lowercase hostname that lands in the vhost.
type domainCertPair struct {
	binding DomainBinding
	crt     *cert.Certificate
}

// proxyCertError carries the HTTP status an explicit-certificate validation
// failure maps to (404-ish bad request vs. a cert-material conflict).
type proxyCertError struct {
	status int
	msg    string
}

func (e *proxyCertError) Error() string { return e.msg }

// resolveProxyCerts resolves one certificate per domain. A domain with
// https=false is served over plain HTTP only: its CertID is cleared so the
// vhost renders a single :80 server block and no certificate is required.
// Empty CertID (with https unset/true) means auto: the best usable covering
// certificate is picked and its concrete ID is written back into the binding.
// When none exists the domain is reported in missing and returned as an
// HTTP-only pair — binding must never be blocked on certificate issuance; the
// caller either upgrades later (async issuance) or tells the user to issue one.
// Explicit IDs keep the old strict checks (existence, SAN coverage, key
// material) — an expired explicit certificate is still allowed so operators
// can bind legacy material deliberately; the UI labels it, and the next
// renewal re-pushes by identity.
func resolveProxyCerts(hub *cert.Hub, domains []DomainBinding) (pairs []domainCertPair, missing []string, rerr *proxyCertError) {
	return resolveProxyCertsWithPreferred(hub, domains, "")
}

func resolveProxyCertsWithPreferred(hub *cert.Hub, domains []DomainBinding, preferredCertID string) (pairs []domainCertPair, missing []string, rerr *proxyCertError) {
	pairs = make([]domainCertPair, 0, len(domains))
	var prefCert *cert.Certificate
	if preferredCertID != "" {
		if c, ok := hub.Get(preferredCertID); ok && c.Status != cert.CertStatusPending && c.Status != cert.CertStatusFailed &&
			c.CertPEM != "" && c.KeyPEM != "" && cert.CertUnusableReason(c, time.Now()) == "" {
			prefCert = c
		}
	}
	for _, d := range domains {
		if d.HTTPS != nil && !*d.HTTPS {
			d.CertID = ""
			d.Auto = false
			pairs = append(pairs, domainCertPair{binding: d})
			continue
		}
		if d.CertID == "" {
			if prefCert != nil && certCoversDomain(prefCert, d.Domain) {
				d.CertID = prefCert.ID
				d.Auto = true
				pairs = append(pairs, domainCertPair{binding: d, crt: prefCert})
				continue
			}
			crt, ok := hub.FindUsableByDomain(d.Domain)
			if !ok {
				missing = append(missing, d.Domain)
				pairs = append(pairs, domainCertPair{binding: d})
				continue
			}
			d.CertID = crt.ID
			d.Auto = true
			pairs = append(pairs, domainCertPair{binding: d, crt: crt})
			continue
		}
		d.Auto = false
		crt, ok := hub.Get(d.CertID)
		if !ok {
			return nil, nil, &proxyCertError{status: http.StatusBadRequest, msg: fmt.Sprintf("域名 %s 指定的证书不存在", d.Domain)}
		}
		if !certCoversDomain(crt, d.Domain) {
			return nil, nil, &proxyCertError{status: http.StatusBadRequest, msg: fmt.Sprintf("所选证书不覆盖域名 %s（证书 SAN：%s），请选择其他证书或先签发覆盖该域名的证书", d.Domain, strings.Join(crt.Domains, ", "))}
		}
		if crt.KeyPEM == "" {
			return nil, nil, &proxyCertError{status: http.StatusConflict, msg: fmt.Sprintf("域名 %s 所选证书材料缺失，请先重新签发该证书", d.Domain)}
		}
		pairs = append(pairs, domainCertPair{binding: d, crt: crt})
	}
	return pairs, missing, nil
}

// LiveCertDomains keeps the identifiers that still have a serving host: a
// domain bound to any application, the panel's own bound domain, wildcards
// (their subdomains cannot be enumerated against bindings) and IP identifiers
// (reachability is not binding-based). The cert hub uses it so a renewal stops
// covering names the operator removed.
func (h *ProxyHandler) LiveCertDomains(domains []string) []string {
	if h.store == nil {
		return domains
	}
	panelSet := h.panelDomainSet()
	live := make(map[string]bool)
	for _, ds := range h.ServingHostsForDomains(domains) {
		for _, d := range ds {
			live[strings.ToLower(strings.TrimSpace(d))] = true
		}
	}
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		key := strings.ToLower(strings.TrimSpace(d))
		if key == "" {
			continue
		}
		// The panel answers http-01 for its own bound domains locally (no
		// nginx:alpine needed), so they count as served even unattached.
		if net.ParseIP(key) != nil || strings.HasPrefix(key, "*.") || panelSet[key] || live[key] {
			out = append(out, d)
		}
	}
	return out
}

// mergeExpansionDomains computes the identifier set an in-place expansion of
// crt must request: the certificate's current identifiers that still have a
// serving host (an app binding or the panel's own domain), plus the newly
// bound domains. Identifiers whose bindings are gone (deleted app, unbound
// domain) are dropped rather than re-validated — nobody answers ACME for them
// any more, and carrying them keeps the certificate covering names the system
// no longer uses. Wildcards are always kept: they cannot be matched against
// bindings without enumerating every possible subdomain.
func (h *ProxyHandler) mergeExpansionDomains(crt *cert.Certificate, missing []string) (merged, dropped []string, perr *proxyBindError) {
	if crt == nil {
		return nil, nil, &proxyBindError{status: http.StatusBadRequest, msg: "合并目标证书不存在"}
	}
	kept := h.LiveCertDomains(crt.Domains)
	keptSet := make(map[string]bool, len(kept))
	for _, d := range kept {
		keptSet[strings.ToLower(strings.TrimSpace(d))] = true
	}
	for _, d := range crt.Domains {
		key := strings.ToLower(strings.TrimSpace(d))
		if key != "" && !keptSet[key] {
			dropped = append(dropped, key)
		}
	}
	if len(kept) == 0 {
		return nil, dropped, &proxyBindError{status: http.StatusBadRequest, msg: "目标证书中的域名都已不再绑定任何应用，无法原地扩签；请直接签发新证书"}
	}
	return cert.MergeIdentifiers(kept, missing), dropped, nil
}

// validateMergeCert ensures mergeCertID is an ACME auto-renewable certificate
// owned/used by this application and can be expanded to include missing domains.
func (h *ProxyHandler) validateMergeCert(app *Application, pairs []domainCertPair, missing []string, mergeCertID, challenge string) *proxyBindError {
	mergeCertID = strings.TrimSpace(mergeCertID)
	if mergeCertID == "" || len(missing) == 0 {
		return nil
	}
	crt, ok := h.hub.Get(mergeCertID)
	if !ok {
		return &proxyBindError{status: http.StatusBadRequest, msg: "指定的合并目标证书不存在"}
	}
	if crt.Status == cert.CertStatusPending || crt.Renewing {
		return &proxyBindError{status: http.StatusConflict, msg: "目标证书正在签发或续期中，请等待完成后再并入"}
	}
	if crt.Status == cert.CertStatusFailed {
		return &proxyBindError{status: http.StatusBadRequest, msg: "目标证书当前为签发失败状态，不能作为扩签合并目标"}
	}
	if crt.IsIPOnly() {
		return &proxyBindError{status: http.StatusBadRequest, msg: "IP 证书不支持与域名合并扩签"}
	}
	if crt.AccountID == "" || !crt.AutoRenew {
		return &proxyBindError{status: http.StatusBadRequest, msg: "所选目标证书不是可自动续签的 ACME 证书（手动上传或手动 DNS-01 证书不支持自动扩签）"}
	}

	appOwned := make(map[string]bool)
	if app != nil {
		for _, b := range app.ProxyDomains {
			if b.CertID != "" {
				appOwned[b.CertID] = true
			}
		}
	}
	for _, p := range pairs {
		if p.binding.CertID != "" {
			appOwned[p.binding.CertID] = true
		}
	}
	if !appOwned[mergeCertID] {
		return &proxyBindError{status: http.StatusBadRequest, msg: "只能并入当前应用已绑定的可续签 ACME 证书"}
	}

	merged, _, merr := h.mergeExpansionDomains(crt, missing)
	if merr != nil {
		return merr
	}
	if len(merged) > cert.MaxSANsPerCert {
		return &proxyBindError{status: http.StatusBadRequest, msg: fmt.Sprintf("合并后域名数（%d）超过单张证书上限（%d）", len(merged), cert.MaxSANsPerCert)}
	}
	if cert.ChallengePreference(strings.TrimSpace(challenge)) == cert.ChallengeHTTP01 {
		// mergeExpansionDomains already dropped identifiers nobody serves, so a
		// plain name left here always has a host that can answer the challenge.
		for _, d := range merged {
			if strings.HasPrefix(d, "*.") {
				return &proxyBindError{status: http.StatusBadRequest, msg: fmt.Sprintf("合并后包含泛域名 %q，只能使用自动推荐或 DNS-01 验证，不能选择 HTTP-01", d)}
			}
		}
	}
	return nil
}

func (h *ProxyHandler) bindProxy(c *gin.Context) {
	var req proxyBindReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Legacy single-domain requests become a one-element list.
	if len(req.Domains) == 0 && req.Domain != "" {
		req.Domains = []proxyDomainReq{{Domain: req.Domain, CertID: req.CertID}}
	}
	if len(req.Domains) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "至少绑定一个域名"})
		return
	}

	// Validate the auto-issue parameters before anything is written: an unknown
	// challenge or a stale account id used to surface only after the binding had
	// already landed, as a warning on a successful response — the operator saw
	// "saved" plus "issuance did not start" and had no cue that the request
	// itself was malformed. A missing ACME account is deliberately NOT rejected
	// here: the binding still lands over HTTP and the warning explains why.
	if req.AutoIssue && auth.RoleOf(c) == auth.RoleAdmin {
		if verr := h.validatePendingIssue(req); verr != nil {
			c.JSON(verr.status, verr.payload())
			return
		}
	}

	h.bindMu.Lock()
	defer h.bindMu.Unlock()

	plan, perr := h.planProxyBind(c.Param("id"), req)
	if perr != nil {
		c.JSON(perr.status, perr.payload())
		return
	}

	pairs, missing, rerr := resolveProxyCerts(h.hub, plan.domains)
	if rerr != nil {
		c.JSON(rerr.status, gin.H{"error": rerr.msg})
		return
	}
	mergeCertID := strings.TrimSpace(req.MergeCertID)
	if len(missing) > 0 && req.AutoIssue && auth.RoleOf(c) == auth.RoleAdmin && mergeCertID != "" {
		if merr := h.validateMergeCert(plan.app, pairs, missing, mergeCertID, req.Challenge); merr != nil {
			c.JSON(merr.status, merr.payload())
			return
		}
	}
	// Domains without a certificate are bound over plain HTTP right away —
	// HTTPS is opt-in per domain (https=false means no certificate at all),
	// and a requested HTTPS whose certificate is missing must never block the
	// binding. The pending issuance upgrades them to :443 when it lands.
	intent := pendingBindings(plan.domains)
	// Saving an identical binding while its background issuance is still running
	// must neither cancel nor duplicate that ACME order. applyProxyBind keeps
	// the matching intent (see keepPending), so startPendingBind can reuse the
	// running task instead of persisting — and issuing — a second one. The
	// comparison runs against the pre-apply intent: after apply the plan carries
	// resolved cert ids, which would never equal the stored intent.
	var inflight *ProxyPending
	effectiveSeparate := req.SeparateCerts && mergeCertID == "" && len(missing) > 1
	if len(missing) > 0 {
		if cur := h.currentPending(plan.app.ID); cur != nil && cur.Status == ProxyPendingIssuing &&
			samePendingBinding(cur, intent, plan.mode, plan.gatewayHostID, plan.upstreamOverride, plan.websocket, mergeCertID, effectiveSeparate) {
			inflight = cur
		}
	}
	warnings, aerr := h.applyProxyBind(plan, pairs, proxyIssueWish{mergeCertID: mergeCertID, separateCerts: effectiveSeparate})
	if aerr != nil {
		c.JSON(aerr.status, aerr.payload())
		return
	}
	var pending *ProxyPending
	missingNote := ""
	if len(missing) > 0 {
		if req.AutoIssue && auth.RoleOf(c) == auth.RoleAdmin {
			reqBase := ""
			if h.requestBaseURL != nil {
				reqBase = strings.TrimSpace(h.requestBaseURL(c))
			}
			pp, serr := h.startPendingBind(plan, req, missing, intent, reqBase)
			if serr != nil {
				warnings = append(warnings, "证书自动签发未能启动："+serr.msg)
			} else {
				pending = pp
			}
		} else {
			if inflight != nil {
				pending = inflight
			} else {
				missingNote = fmt.Sprintf("以下域名暂无可用证书，已按 HTTP 方式提供访问：%s；签发证书后重新保存即可启用 HTTPS", strings.Join(missing, "、"))
				warnings = append(warnings, missingNote)
			}
		}
	}
	resp := gin.H{
		"ok":       true,
		"domains":  plan.bindings(),
		"mode":     plan.mode,
		"upstream": plan.resolvedUpstream,
	}
	if len(missing) > 0 {
		resp["missing_domains"] = missing
	}
	if pending != nil {
		resp["pending"] = pending
		if pending.MergeCertID != "" {
			resp["message"] = fmt.Sprintf("绑定已生效（HTTP）；以下域名正在后台并入已有证书（扩签），成功后自动启用 HTTPS：%s", strings.Join(missing, "、"))
		} else if pending.SeparateCerts && len(missing) > 1 {
			resp["message"] = fmt.Sprintf("绑定已生效（HTTP）；以下域名正在后台各自独立签发证书（共 %d 张），成功后自动启用 HTTPS：%s", len(missing), strings.Join(missing, "、"))
		} else {
			resp["message"] = fmt.Sprintf("绑定已生效（HTTP）；以下域名的证书正在后台签发，成功后自动启用 HTTPS：%s", strings.Join(missing, "、"))
		}
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	c.JSON(http.StatusOK, resp)
}

// proxyBindError carries the HTTP status, message and (for the auto-issue
// fallback) the unresolved domain list of a bind failure.
type proxyBindError struct {
	status  int
	msg     string
	missing []string
}

func (e *proxyBindError) payload() gin.H {
	out := gin.H{"error": e.msg}
	if len(e.missing) > 0 {
		out["missing_domains"] = e.missing
	}
	return out
}

// proxyBindPlan is a validated bind request, before any host write. It stores
// the complete binding set so completion of a pending (async) bind applies the
// exact request the user submitted as one full-replace operation.
type proxyBindPlan struct {
	app              *Application
	domains          []DomainBinding
	mode             string
	gatewayHostID    string
	upstreamOverride string
	websocket        *bool
	targetHost       string
	resolvedUpstream string
	// pendingEpoch, when non-zero, marks this apply as the completion of that
	// pending intent: only that intent is consumed afterwards, so a retry that
	// replaced the intent mid-flight is not silently dropped. A plain save
	// leaves it zero and lets keepPending decide (identical intent → preserved).
	pendingEpoch time.Time
}

func (p *proxyBindPlan) bindings() []DomainBinding { return p.domains }

// planProxyBind validates a bind request without touching any host: domain
// shape / duplicates / cross-app ownership, mode, gateway selection and the
// Windows guard. Certificate resolution and host preparation come later so the
// async path can record the intent without a multi-minute nginx ensure.
func (h *ProxyHandler) planProxyBind(appID string, req proxyBindReq) (*proxyBindPlan, *proxyBindError) {
	app, ok := h.store.GetApp(appID)
	if !ok {
		return nil, &proxyBindError{status: http.StatusNotFound, msg: "app not found"}
	}
	if h.hub == nil {
		return nil, &proxyBindError{status: http.StatusInternalServerError, msg: "证书中心未初始化"}
	}

	domains := make([]DomainBinding, 0, len(req.Domains))
	seen := make(map[string]bool, len(req.Domains))
	for i := range req.Domains {
		domain := strings.TrimSpace(strings.ToLower(req.Domains[i].Domain))
		if domain == "" {
			return nil, &proxyBindError{status: http.StatusBadRequest, msg: "域名不能为空"}
		}
		// The domain is interpolated verbatim into an nginx server block that
		// is written as root on the gateway host. A strict hostname check keeps
		// metacharacters (`;{}#$\n` …) from breaking out of the server_name
		// directive — `nginx -t` only validates syntax, not intent.
		if !validProxyDomain(domain) {
			return nil, &proxyBindError{status: http.StatusBadRequest, msg: fmt.Sprintf("域名 %s 格式非法：仅允许小写字母、数字、连字符与点分隔", domain)}
		}
		if seen[domain] {
			return nil, &proxyBindError{status: http.StatusBadRequest, msg: fmt.Sprintf("域名 %s 在请求中重复", domain)}
		}
		seen[domain] = true
		domains = append(domains, DomainBinding{
			Domain:     domain,
			CertID:     strings.TrimSpace(req.Domains[i].CertID),
			HTTPS:      req.Domains[i].HTTPS,
			ForceHTTPS: req.Domains[i].ForceHTTPS,
		})
	}

	// One domain maps to exactly one app: two vhosts with the same
	// server_name would both pass `nginx -t` and route unpredictably.
	for _, a := range h.store.ListApps() {
		if a.ID == app.ID {
			continue
		}
		for _, b := range a.ProxyDomains {
			for _, d := range domains {
				if b.Domain != "" && strings.EqualFold(b.Domain, d.Domain) {
					return nil, &proxyBindError{status: http.StatusConflict, msg: fmt.Sprintf("域名 %s 已被应用 %q 绑定，请先解绑", d.Domain, a.Name)}
				}
			}
		}
	}

	mode := req.Mode
	if mode == "" {
		mode = "local"
	}
	if mode != "local" && mode != "gateway" {
		return nil, &proxyBindError{status: http.StatusBadRequest, msg: "反代模式必须是 local 或 gateway"}
	}
	targetHost := app.HostID
	if mode == "gateway" {
		if req.GatewayHostID == "" {
			return nil, &proxyBindError{status: http.StatusBadRequest, msg: "网关模式必须指定网关主机"}
		}
		if req.GatewayHostID == app.HostID {
			return nil, &proxyBindError{status: http.StatusBadRequest, msg: "网关主机不能与应用主机相同（相同场景请改用 local 模式）"}
		}
		targetHost = req.GatewayHostID
	}

	// A manual upstream is interpolated verbatim into a root-written nginx
	// config, so it must pass the strict host:port whitelist — an upstream
	// carrying `;`, `}` or a newline would break out of the proxy_pass
	// directive and poison the shared gateway host.
	upstream := strings.TrimSpace(req.Upstream)
	if upstream != "" && !validProxyUpstream(upstream) {
		return nil, &proxyBindError{status: http.StatusBadRequest, msg: "Upstream 格式非法：仅允许 IP/主机名:端口（如 127.0.0.1:8080），端口 1~65535"}
	}

	// The reverse proxy is a system-managed nginx companion container whose
	// lifecycle scripts (docker run --network host, /opt/apps/nginx bind
	// mounts) assume a Linux host. Reject Windows up front instead of
	// letting it fail deep inside a docker exec with a cryptic message.
	if ag := h.reg.GetAgent(targetHost); ag != nil && strings.EqualFold(ag.OS, "windows") {
		return nil, &proxyBindError{status: http.StatusBadRequest, msg: "反代绑定暂仅支持 Linux 主机（系统托管的反代 Nginx 容器依赖 Linux 宿主）"}
	}

	return &proxyBindPlan{
		app:              app,
		domains:          domains,
		mode:             mode,
		gatewayHostID:    req.GatewayHostID,
		upstreamOverride: upstream,
		websocket:        req.WebSocket,
		targetHost:       targetHost,
	}, nil
}

// applyProxyBind performs the host-side work of a fully resolved bind:
// ensure the proxy container, compute the upstream, push certs + vhost,
// reload, persist the binding and clean up stale targets. Both the
// synchronous path and the async completion of a pending bind go through
// here, so they can never diverge.
// applyProxyBind writes the resolved bindings and, unless the in-flight intent
// is exactly what this request asked for (wish), drops it.
func (h *ProxyHandler) applyProxyBind(plan *proxyBindPlan, pairs []domainCertPair, wish proxyIssueWish) ([]string, *proxyBindError) {
	app := plan.app
	gatewayHub := h.reg.Hub(plan.targetHost)
	if gatewayHub == nil {
		return nil, &proxyBindError{status: http.StatusServiceUnavailable, msg: "目标网关主机 Agent 不在线"}
	}

	// Guarantee the proxy container BEFORE pushing anything: a broken host
	// (no docker, 80/443 occupied) must fail fast here instead of after half
	// the cert files landed. Serialized against the push/re-push flow (rebuild
	// never races an in-flight reload), but released before the push loop.
	h.pushMu.Lock()
	ensureErr := h.ensureProxyNginx(gatewayHub)
	h.pushMu.Unlock()
	if ensureErr != nil {
		status := http.StatusInternalServerError
		if errors.Is(ensureErr, errProxyDockerUnavailable) ||
			errors.Is(ensureErr, errProxyPortConflict) ||
			errors.Is(ensureErr, errProxyImagePull) {
			status = http.StatusConflict
		}
		return nil, &proxyBindError{status: status, msg: ensureErr.Error()}
	}

	// Compute the upstream unless overridden: local mode always proxies to
	// the loopback app port; gateway mode prefers the overlay (100.x) path
	// when both hosts are in the mesh, else 直连 the app host directly.
	upstream := plan.upstreamOverride
	if upstream == "" {
		var err error
		upstream, err = h.defaultUpstream(app, plan.mode, plan.gatewayHostID)
		if err != nil {
			return nil, &proxyBindError{status: http.StatusConflict, msg: err.Error()}
		}
	}
	plan.resolvedUpstream = upstream

	// 1. Push every cert + key to the nginx host, 2. push the vhost config,
	// 3. validate + hot-reload nginx. Serialized against the renewal
	// re-push (pushMu) so two write sessions never interleave chunks on the
	// same file path. pushVhost compensates a failed push (removes the
	// half-written conf) so a broken file never lingers in conf.d to fail
	// every later nginx -t on this host.
	bindings := make([]DomainBinding, 0, len(pairs))
	for _, p := range pairs {
		bindings = append(bindings, p.binding)
	}
	// Snapshot the request as submitted (CertID empty = auto) before the plan
	// is rewritten with the resolved ids: keepPending compares the pending
	// intent against what the user asked for, not against what was resolved.
	intent := plan.domains
	// Reflect the resolved state (cert IDs, HTTPS-only domains) in the plan so
	// the caller's response describes what was actually persisted.
	plan.domains = bindings
	h.pushMu.Lock()
	pushErr := h.pushVhost(gatewayHub, app.ID, pairs, upstream, websocketEnabled(plan.websocket), h.hostHasIPv6(plan.targetHost))
	h.pushMu.Unlock()
	if pushErr != nil {
		status := http.StatusInternalServerError
		if errors.Is(pushErr, errReloadTimeout) {
			status = http.StatusGatewayTimeout
		}
		return nil, &proxyBindError{status: status, msg: pushErr.Error()}
	}

	// 4. Persist the binding on the application. `app` still holds the
	// pre-bind snapshot (GetApp returns a deep copy) — it is needed below
	// to clean up the previous binding's hosts.
	if err := h.store.UpdateApp(app.ID, func(a *Application) error {
		a.ProxyDomains = bindings
		a.ProxyMode = plan.mode
		a.ProxyUpstream = upstream
		// Only an operator-supplied upstream counts as manual: a computed
		// upstream must stay recomputable on the next migration, so a
		// rebind without an explicit upstream clears the flag.
		a.ProxyUpstreamManual = plan.upstreamOverride != ""
		a.ProxyWebSocket = plan.websocket
		if plan.mode == "gateway" {
			a.ProxyGatewayHostID = plan.gatewayHostID
		} else {
			a.ProxyGatewayHostID = ""
		}
		// The pending intent is consumed only when this apply is its completion
		// (the epoch ties the two together); an identical save keeps it alive so
		// the upgrade still lands, and anything else (domains/topology changed,
		// HTTPS switched off) supersedes it and drops it — see keepPending.
		if a.ProxyPending != nil && !keepPending(a.ProxyPending, plan, intent, wish) {
			a.ProxyPending = nil
		}
		return nil
	}); err != nil {
		return nil, &proxyBindError{status: http.StatusInternalServerError, msg: err.Error()}
	}

	// 5. A full-replace bind can orphan the previous binding: rebinds across
	// local/gateway (or a gateway change) leave the old host's vhost serving
	// the domain, and removed domains leave their cert/key files behind.
	// Clean both up now that the new binding is live; anything that cannot
	// be cleaned (old host offline) surfaces as a warning instead of
	// vanishing silently.
	warnings := h.cleanupStaleProxyTargets(app, plan.targetHost, bindings)
	return warnings, nil
}

// certCoversDomain reports whether any SAN of the certificate covers the
// domain (cert.DomainCovers — the same rule FindByDomain applies).
func certCoversDomain(crt *cert.Certificate, domain string) bool {
	for _, san := range crt.Domains {
		if cert.DomainCovers(san, domain) {
			return true
		}
	}
	return false
}

func (h *ProxyHandler) unbindProxy(c *gin.Context) {
	// Serialize against binds/reconcile applies: otherwise a bind landing while
	// the unbind removes the vhost leaves a live binding in apps.json whose
	// config was just deleted from the host.
	h.bindMu.Lock()
	defer h.bindMu.Unlock()
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if len(app.ProxyDomains) == 0 {
		if app.ProxyPending != nil {
			// 只有待生效的后台签发意图：解绑就是放弃它，无需触碰任何主机。
			if err := h.store.UpdateApp(app.ID, func(a *Application) error {
				a.ProxyPending = nil
				return nil
			}); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "message": "该应用没有绑定域名"})
		return
	}

	// Remove the vhost config plus every domain's cert files from wherever
	// they were deployed (certs would otherwise linger as stale key material).
	// Both hosts are cleaned: the gateway host holds the live vhost, and the
	// app host may hold residue from an earlier local-mode binding.
	// Cleanup failures are warnings, not silent skips — once the record is
	// cleared there is no other pointer to the stale files, so "ok: true"
	// with a dead host would otherwise pretend the unbind fully happened.
	// The reload result matters: a failed reload leaves the old vhost live
	// in nginx's memory even though its file is gone.
	targets := []string{app.HostID}
	if app.ProxyMode == "gateway" && app.ProxyGatewayHostID != "" {
		targets = append(targets, app.ProxyGatewayHostID)
	}
	var warnings []string
	for _, hostID := range dedupe(targets) {
		hub := h.reg.Hub(hostID)
		if hub == nil {
			warnings = append(warnings, fmt.Sprintf("主机 %s 离线：该主机上的反代配置（vhost 与证书）未能清理，主机恢复后请重新解绑或手动清理", hostID))
			continue
		}
		h.pushMu.Lock()
		res, err := execOnAgent(nil, hub, "proxy-unbind-"+randomToken(4),
			proxyUnbindScript(app, fmt.Sprintf("%s/watchman-%s.conf", proxyConfigDir, app.ID)), 30, 0, nil)
		h.pushMu.Unlock()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("主机 %s 反代配置清理失败：%v", hostID, err))
		} else if res.GetExitCode() != 0 {
			warnings = append(warnings, fmt.Sprintf("主机 %s 反代配置清理失败：nginx reload 未成功，旧配置在重载前仍会继续生效", hostID))
		}
	}

	if err := h.store.UpdateApp(app.ID, func(a *Application) error {
		a.ProxyDomains = nil
		a.ProxyMode = ""
		a.ProxyUpstream = ""
		a.ProxyUpstreamManual = false
		a.ProxyWebSocket = nil
		// The gateway host must go too, or a later rebind would leave the
		// stale gateway id behind (and the app detail would keep showing a
		// gateway binding that no longer exists).
		a.ProxyGatewayHostID = ""
		// 解绑同时丢弃未生效的后台签发意图：域名已明确不需要了，页面不该再
		// 挂着一个「签发中」。注意 ACME 订单本身无法从中途取消，正在跑的
		// 签发仍会结束并在证书中心留下（或更新）那条按域名集合派生的记录，
		// 只是不会再被任何绑定使用；操作员可在证书中心直接删掉。
		a.ProxyPending = nil
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	resp := gin.H{"ok": true}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	c.JSON(http.StatusOK, resp)
}

// proxyUnbindScript removes one app's vhost conf plus its domains' cert/key
// files, then reloads nginx. Every path is shell-quoted: stored domains
// predate the strict bind-time validation, so a legacy dirty domain must
// never break out of the rm command. The reload is deliberately NOT masked
// with `|| true` — its exit code is the only signal that the old vhost is
// actually gone from the running nginx.
func proxyUnbindScript(app *Application, confPath string) string {
	args := []string{shellQuote(confPath)}
	for _, b := range app.ProxyDomains {
		if b.Domain == "" {
			continue
		}
		args = append(args,
			shellQuote(fmt.Sprintf("%s/%s.crt", proxyCertDir, b.Domain)),
			shellQuote(fmt.Sprintf("%s/%s.key", proxyCertDir, b.Domain)))
	}
	return fmt.Sprintf("rm -f %s && docker exec %s nginx -s reload 2>&1",
		strings.Join(args, " "), nginxContainer)
}

// proxyCleanupCertGlob renders the per-domain cert/key paths for an app's
// bound domains as one shell argument list, used by unbind/purge cleanup.
func proxyCleanupCertGlob(app *Application) string {
	parts := make([]string, 0, len(app.ProxyDomains)*2)
	for _, b := range app.ProxyDomains {
		if b.Domain == "" {
			continue
		}
		parts = append(parts,
			fmt.Sprintf("%s/%s.crt", proxyCertDir, b.Domain),
			fmt.Sprintf("%s/%s.key", proxyCertDir, b.Domain))
	}
	if len(parts) == 0 {
		// Always keep at least one (harmless) path so the rm command shape
		// stays constant.
		return fmt.Sprintf("%s/watchman-%s.conf", proxyConfigDir, app.ID)
	}
	return strings.Join(parts, " ")
}

// SyncProxyForHost updates the Nginx reverse-proxy configuration when an
// application moves to a new host (or rolls back).
// If oldHostID is non-empty and mode == "local", the old host's vhost is cleaned up.
// Both modes now share the same guarantees: the companion container is
// ensured, every domain's certs are pushed (a vhost referencing a missing
// crt/key fails nginx -t), the target is rejected when Windows, and a failed
// push is compensated instead of leaving a broken conf behind. The upstream
// and websocket flag come from the stored binding (see syncUpstream), not
// recomputed defaults — a migration must not silently rewrite a manual
// upstream or flip websocket support off.
func (h *ProxyHandler) SyncProxyForHost(app *Application, oldHostID string) error {
	if len(app.ProxyDomains) == 0 {
		return nil
	}
	// Deployment-time migrations rewrite the same vhost/persisted upstream a
	// concurrent bind writes; serialize them so the two renders cannot interleave
	// and leave nginx serving a binding the store no longer holds.
	h.bindMu.Lock()
	defer h.bindMu.Unlock()
	mode := app.ProxyMode
	if mode == "" {
		mode = "local"
	}
	if mode == "local" {
		targetHub := h.reg.Hub(app.HostID)
		if targetHub == nil {
			return fmt.Errorf("目标主机 Agent 不在线")
		}
		if ag := h.reg.GetAgent(app.HostID); ag != nil && strings.EqualFold(ag.OS, "windows") {
			return fmt.Errorf("反代暂不支持 Windows 主机")
		}
		h.pushMu.Lock()
		ensureErr := h.ensureProxyNginx(targetHub)
		h.pushMu.Unlock()
		if ensureErr != nil {
			return ensureErr
		}
		// Resolve every binding up front: no partial cert set may land on the
		// target host when one of them fails.
		pairs, err := h.resolveBindingCerts(app)
		if err != nil {
			return err
		}
		upstream, err := h.syncUpstream(app, "local", "", oldHostID)
		if err != nil {
			return err
		}
		h.pushMu.Lock()
		pushErr := h.pushVhost(targetHub, app.ID, pairs, upstream, websocketEnabled(app.ProxyWebSocket), h.hostHasIPv6(app.HostID))
		h.pushMu.Unlock()
		if pushErr != nil {
			return pushErr
		}
		if oldHostID != "" && oldHostID != app.HostID {
			// A stale vhost on the old host used to be cleaned with a void,
			// result-discarding exec; log failures so a migration that
			// "succeeded" doesn't hide a still-serving stale vhost.
			if err := h.cleanupProxyHost(oldHostID, app.ID, app.ProxyDomains); err != nil {
				h.log.Warn("旧主机反代配置清理失败", "app", app.Name, "host_id", oldHostID, "error", err.Error())
			}
		}
		if err := h.store.UpdateApp(app.ID, func(a *Application) error {
			a.ProxyUpstream = upstream
			return nil
		}); err != nil {
			return err
		}
		return nil
	}
	// Gateway mode: symmetric with local. The gateway host keeps serving the
	// app after a migration (only the upstream moves), so it needs the same
	// ensure + cert push + Windows gate the local branch already had —
	// without them a deleted companion container or a missing cert file
	// fails the sync deep inside a docker exec / nginx -t.
	if app.ProxyGatewayHostID == "" {
		return fmt.Errorf("网关模式未记录网关主机 ID")
	}
	gatewayHub := h.reg.Hub(app.ProxyGatewayHostID)
	if gatewayHub == nil {
		return fmt.Errorf("网关主机 Agent 不在线")
	}
	if ag := h.reg.GetAgent(app.ProxyGatewayHostID); ag != nil && strings.EqualFold(ag.OS, "windows") {
		return fmt.Errorf("反代暂不支持 Windows 主机")
	}
	h.pushMu.Lock()
	ensureErr := h.ensureProxyNginx(gatewayHub)
	h.pushMu.Unlock()
	if ensureErr != nil {
		return ensureErr
	}
	pairs, err := h.resolveBindingCerts(app)
	if err != nil {
		return err
	}
	upstream, err := h.syncUpstream(app, "gateway", app.ProxyGatewayHostID, oldHostID)
	if err != nil {
		return err
	}
	h.pushMu.Lock()
	pushErr := h.pushVhost(gatewayHub, app.ID, pairs, upstream, websocketEnabled(app.ProxyWebSocket), h.hostHasIPv6(app.ProxyGatewayHostID))
	h.pushMu.Unlock()
	if pushErr != nil {
		return pushErr
	}
	if err := h.store.UpdateApp(app.ID, func(a *Application) error {
		a.ProxyUpstream = upstream
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// syncUpstream picks the upstream a SyncProxyForHost render uses. A stored
// upstream wins over recomputation: a manual override (e.g. a non-default
// port) must survive a migration, and recomputing would silently rewrite it
// to the first published port. The one exception is a gateway upstream that
// still names the previous app host — that value was computed, not chosen,
// and keeping it would point the gateway at the host the app just left —
// unless ProxyUpstreamManual says the operator chose it, in which case the
// collision is intentional and the value is kept verbatim. Legacy records
// (manual flag false) keep the heuristic. A second exception is the
// local-mode 8080 sentinel: a stored 127.0.0.1:8080 on a non-manual record
// only ever meant "no port was known", and is recomputed once a real port
// can be resolved. Empty or malformed stored values fall back to
// defaultUpstream.
func (h *ProxyHandler) syncUpstream(app *Application, mode, gatewayHostID, oldHostID string) (string, error) {
	stored := strings.TrimSpace(app.ProxyUpstream)
	if stored == "" || !validProxyUpstream(stored) {
		return h.defaultUpstream(app, mode, gatewayHostID)
	}
	if mode == "local" {
		// Loopback upstreams are host-independent: the stored value stays
		// valid on the new host, manual or computed — except the 8080
		// sentinel. A stored 127.0.0.1:8080 on a non-manual record only
		// ever meant "no port was known when this was computed" (compose
		// apps publish no Ports list); once a real port is known, keeping
		// the sentinel would proxy into the void. A manual 8080 is never
		// repaired, and an app that genuinely publishes 8080 recomputes
		// to the same value, so neither case changes.
		if !app.ProxyUpstreamManual && stored == fmt.Sprintf("127.0.0.1:%d", defaultProxyUpstreamPort) {
			if def, err := h.defaultUpstream(app, mode, gatewayHostID); err == nil && def != stored {
				return def, nil
			}
		}
		return stored, nil
	}
	if app.ProxyUpstreamManual {
		// Operator-chosen: never recompute, even if it happens to name the
		// old host on the first published port.
		return stored, nil
	}
	if oldHostID != "" && oldHostID != app.HostID {
		// Gather the previous host's known addresses (mesh IP from the
		// network store, public/internal IP from the agent record). An
		// offline host yields none, so an unresolvable stored upstream is
		// treated as manual — preserving it is safer than recomputing
		// away a manual value.
		oldMesh, oldPublic, oldInternal := "", "", ""
		if h.networkStore != nil {
			if st, ok := h.networkStore.GetNodeStatus(oldHostID); ok {
				oldMesh = st.IP
			}
		}
		if h.reg != nil {
			if ag := h.reg.GetAgent(oldHostID); ag != nil {
				oldPublic, oldInternal = ag.PublicIP, ag.InternalIP
			}
		}
		if gatewayStoredUpstreamWasComputed(stored, oldMesh, oldPublic, oldInternal, syncFirstPort(app)) {
			return h.defaultUpstream(app, mode, gatewayHostID)
		}
	}
	return stored, nil
}

// gatewayStoredUpstreamWasComputed reports whether a stored gateway upstream
// still names the previous app host (mesh, public or internal IP) on the
// app's published port — i.e. it was computed for the old host, not manually
// set. Pure helper so the rule is table-testable without a registry.
func gatewayStoredUpstreamWasComputed(stored, oldMesh, oldPublic, oldInternal string, firstPort int) bool {
	host, port := splitUpstreamHostPort(stored)
	if host == "" || port != firstPort {
		return false
	}
	return host == oldMesh || host == oldPublic || host == oldInternal
}

// syncFirstPort mirrors defaultUpstream's port choice: the first published
// host port, or 8080 when the app publishes nothing.
func syncFirstPort(app *Application) int {
	if port := firstPublishedPort(app); port != 0 {
		return port
	}
	return defaultProxyUpstreamPort
}

// firstPublishedPort resolves the port defaultUpstream and syncFirstPort
// use: the form/template port list first, then the first published port
// parsed from a raw_compose file, else 0 (callers fall back to
// defaultProxyUpstreamPort). Compose files are authoritative for compose
// apps, whose Ports list is normally empty.
func firstPublishedPort(app *Application) int {
	if app == nil {
		return 0
	}
	if len(app.Ports) > 0 && app.Ports[0].Host != 0 {
		return app.Ports[0].Host
	}
	return firstComposePublishedPort(app)
}

// pushVhost pushes every binding's cert + key, writes the vhost conf and
// reloads nginx on the proxy host. On any failure it compensates: the conf
// is removed again (when it was written) plus the certs pushed in this
// attempt, and nginx is reloaded once more so a broken file never lingers
// in conf.d to fail every later nginx -t on this host. The original error
// is what the caller reports — compensation failures must not mask it.
// Two guard rails keep compensation from destroying a working binding:
//   - confWritten is set only AFTER the conf write succeeds. A failure
//     before that point (agent open failure, ack timeout) leaves the old
//     conf live and still referencing the old cert paths, so pushed certs
//     are left alone in that case (the new certs were validated to cover
//     their domains, and the divergence heals on the next successful bind).
//     Setting the flag before the write used to delete the intact old conf
//     plus the new certs on exactly this path.
//   - a reload (-t) failure is compensated only when the -t output actually
//     implicates this app (its conf file or one of its pushed cert files,
//     see reloadFailureImplicatesApp). Another app's broken conf failing
//     -t must not delete this app's good conf + certs: compensation would
//     turn someone else's breakage into an outage for this binding, and the
//     follow-up reload would fail again on the same foreign conf anyway.
//     The skipped compensation is logged; the original error still surfaces.
func (h *ProxyHandler) pushVhost(agentHub *rpc.Hub, appID string, pairs []domainCertPair, upstream string, websocket bool, ipv6 bool) error {
	pushed := make([]string, 0, len(pairs))
	confPath := fmt.Sprintf("%s/watchman-%s.conf", proxyConfigDir, appID)
	confWritten := false
	pushErr := func() error {
		for _, p := range pairs {
			if p.crt == nil {
				// HTTP-only binding: nothing to push, and no cert file must be
				// touched (it may not exist at all).
				continue
			}
			if err := h.pushCertFiles(agentHub, p.binding.Domain, p.crt); err != nil {
				return err
			}
			pushed = append(pushed, p.binding.Domain)
		}
		conf := renderVhosts(bindingList(pairs), upstream, websocket, ipv6)
		if err := writeFileOnAgent(agentHub, confPath, []byte(conf)); err != nil {
			return fmt.Errorf("推送反代配置失败: %w", err)
		}
		confWritten = true
		return h.reloadNginx(agentHub)
	}()
	if pushErr != nil && confWritten {
		var nerr *nginxReloadError
		if errors.As(pushErr, &nerr) && !reloadFailureImplicatesApp(nerr.output, confPath, pushed) {
			h.log.Warn("nginx 校验失败未归因到本次应用，跳过反代补偿删除（保留本次写入的 conf 与证书）",
				"app_id", appID, "error", pushErr.Error())
		} else {
			h.removeProxyFiles(agentHub, confPath, pushed)
			// Best-effort: restore nginx to a config that passes -t. Ignored
			// on purpose — the original push error is the one that matters.
			_ = h.reloadNginx(agentHub)
		}
	}
	return pushErr
}

// reloadFailureImplicatesApp reports whether an nginx -t failure output
// names this app's own files: its vhost conf, or any cert/key pushed in
// this attempt (a conf failing -t because its cert is missing names the
// cert path, not the conf). Anything else — another app's broken conf, a
// generic emerg line naming no file — is not this app's fault, and
// compensating would delete a good binding to no effect.
func reloadFailureImplicatesApp(output, confPath string, pushedDomains []string) bool {
	if strings.Contains(output, confPath) {
		return true
	}
	// nginx -t usually prints the conf basename, not the full path.
	if base := confPath[strings.LastIndex(confPath, "/")+1:]; base != "" && strings.Contains(output, base) {
		return true
	}
	for _, d := range pushedDomains {
		if d == "" {
			continue
		}
		if strings.Contains(output, d+".crt") || strings.Contains(output, d+".key") {
			return true
		}
	}
	return false
}

// removeProxyFiles deletes one vhost conf plus the given domains' cert/key
// files on the nginx host. Best-effort by design (callers already hold the
// error that matters); paths are shell-quoted like everywhere else in this
// file, since stored domains predate strict bind-time validation.
func (h *ProxyHandler) removeProxyFiles(agentHub *rpc.Hub, confPath string, domains []string) {
	args := []string{shellQuote(confPath)}
	for _, d := range domains {
		if d == "" {
			continue
		}
		args = append(args,
			shellQuote(fmt.Sprintf("%s/%s.crt", proxyCertDir, d)),
			shellQuote(fmt.Sprintf("%s/%s.key", proxyCertDir, d)))
	}
	_, _ = execOnAgent(nil, agentHub, "proxy-rollback-"+randomToken(4), "rm -f "+strings.Join(args, " "), 30, 0, nil)
}

// removeProxyCertFiles deletes only cert/key files for the given bindings
// (conf untouched). Returns an error when the removal itself fails.
func (h *ProxyHandler) removeProxyCertFiles(agentHub *rpc.Hub, bindings []DomainBinding) error {
	args := make([]string, 0, len(bindings)*2)
	for _, b := range bindings {
		if b.Domain == "" {
			continue
		}
		args = append(args,
			shellQuote(fmt.Sprintf("%s/%s.crt", proxyCertDir, b.Domain)),
			shellQuote(fmt.Sprintf("%s/%s.key", proxyCertDir, b.Domain)))
	}
	if len(args) == 0 {
		return nil
	}
	res, err := execOnAgent(nil, agentHub, "proxy-cert-clean-"+randomToken(4), "rm -f "+strings.Join(args, " "), 30, 0, nil)
	if err != nil {
		return err
	}
	if res.GetExitCode() != 0 {
		return fmt.Errorf("证书文件删除失败（exit %d）", res.GetExitCode())
	}
	return nil
}

// proxyTargetHosts returns the hosts a binding actually serves from: the
// gateway host for gateway mode, the app host otherwise (including legacy
// records with an empty mode).
func proxyTargetHosts(app *Application) []string {
	if app.ProxyMode == "gateway" && app.ProxyGatewayHostID != "" {
		return []string{app.ProxyGatewayHostID}
	}
	return []string{app.HostID}
}

// cleanupProxyHost removes one app's vhost conf + cert files from a host
// that no longer serves it, then reloads that host's nginx. The rm and the
// reload are separate steps on purpose: a failed reload must not report the
// files as still present (they are gone), nor may it pass silently (the old
// vhost stays live in nginx's memory until a reload succeeds).
func (h *ProxyHandler) cleanupProxyHost(hostID, appID string, bindings []DomainBinding) error {
	hub := h.reg.Hub(hostID)
	if hub == nil {
		return fmt.Errorf("主机 %s 离线：该主机上的旧反代配置（vhost 与证书）未能清理，主机恢复后请重新解绑或手动清理", hostID)
	}
	confPath := fmt.Sprintf("%s/watchman-%s.conf", proxyConfigDir, appID)
	args := []string{shellQuote(confPath)}
	for _, b := range bindings {
		if b.Domain == "" {
			continue
		}
		args = append(args,
			shellQuote(fmt.Sprintf("%s/%s.crt", proxyCertDir, b.Domain)),
			shellQuote(fmt.Sprintf("%s/%s.key", proxyCertDir, b.Domain)))
	}
	h.pushMu.Lock()
	defer h.pushMu.Unlock()
	res, err := execOnAgent(nil, hub, "proxy-clean-"+randomToken(4), "rm -f "+strings.Join(args, " "), 30, 0, nil)
	if err != nil {
		return fmt.Errorf("主机 %s 旧反代文件删除失败：%v", hostID, err)
	}
	if res.GetExitCode() != 0 {
		return fmt.Errorf("主机 %s 旧反代文件删除失败（exit %d）", hostID, res.GetExitCode())
	}
	res, err = execOnAgent(nil, hub, "proxy-clean-reload-"+randomToken(4),
		fmt.Sprintf("docker exec %s nginx -s reload 2>&1", nginxContainer), 30, 0, nil)
	if err != nil {
		return fmt.Errorf("主机 %s 旧 vhost 文件已删除，但 nginx reload 未成功，旧配置在重载前仍会继续生效：%v", hostID, err)
	}
	if res.GetExitCode() != 0 {
		return fmt.Errorf("主机 %s 旧 vhost 文件已删除，但 nginx reload 未成功，旧配置在重载前仍会继续生效", hostID)
	}
	return nil
}

// cleanupStaleProxyTargets removes what a full-replace bind leaves behind:
// the previous binding's vhost + certs on hosts that no longer serve the app
// (local↔gateway switch, gateway change), and cert files of domains dropped
// from the new set on the current target. Failures come back as warnings —
// the new binding is already live, so there is nothing to roll back, but
// the operator must know residue survived.
func (h *ProxyHandler) cleanupStaleProxyTargets(oldApp *Application, newTargetHost string, newBindings []DomainBinding) []string {
	// First bind: there is no previous vhost anywhere, so there is nothing
	// to clean — without this guard a first gateway bind would pointlessly
	// rm + reload on the app host and warn about it.
	if len(oldApp.ProxyDomains) == 0 {
		return nil
	}
	var warnings []string
	newSet := make(map[string]bool, len(newBindings))
	for _, b := range newBindings {
		newSet[b.Domain] = true
	}
	for _, hostID := range dedupe(proxyTargetHosts(oldApp)) {
		if hostID == newTargetHost {
			continue
		}
		if err := h.cleanupProxyHost(hostID, oldApp.ID, oldApp.ProxyDomains); err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	var removed []DomainBinding
	for _, b := range oldApp.ProxyDomains {
		if b.Domain != "" && !newSet[b.Domain] {
			removed = append(removed, b)
		}
	}
	// Domains switched to HTTP-only (https=false, or HTTPS waiting for a
	// background issuance) no longer reference their certificate files; remove
	// them so a stale cert cannot linger on the host after the enclosing vhost
	// stopped serving :443. rm -f is idempotent, so adding a domain whose files
	// never existed is harmless.
	for _, b := range newBindings {
		if b.Domain != "" && b.CertID == "" {
			removed = append(removed, b)
		}
	}
	if len(removed) > 0 {
		hub := h.reg.Hub(newTargetHost)
		if hub == nil {
			warnings = append(warnings, "目标主机离线，已剔除域名的证书文件未能清理")
		} else if err := h.removeProxyCertFiles(hub, removed); err != nil {
			warnings = append(warnings, fmt.Sprintf("已剔除域名的证书文件清理失败：%v", err))
		}
	}
	return warnings
}

// validProxyUpstream validates a manually supplied upstream (host:port) for
// interpolation into a root-written nginx config. Only an IP literal or a
// strict hostname plus a 1-65535 port is accepted — anything else (spaces,
// `;{}#$` and friends, a missing port) is rejected before it can break out
// of the proxy_pass directive and poison the shared gateway host.
func validProxyUpstream(u string) bool {
	if u == "" || strings.ContainsAny(u, " \t\r\n;{}#$/?@") {
		return false
	}
	host, portStr, err := net.SplitHostPort(u)
	if err != nil || host == "" {
		return false
	}
	// strconv.Atoi accepts a leading sign ("+8080"), which nginx rejects —
	// the port must be all digits before the range check.
	if portStr == "" {
		return false
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	return validProxyDomain(strings.ToLower(host))
}

// splitUpstreamHostPort splits a validated upstream into host and port; it
// returns port 0 for anything unparseable.
func splitUpstreamHostPort(u string) (string, int) {
	host, portStr, err := net.SplitHostPort(u)
	if err != nil {
		return "", 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0
	}
	return host, port
}

// bindingList extracts the domain bindings from resolved pairs.
func bindingList(pairs []domainCertPair) []DomainBinding {
	out := make([]DomainBinding, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, p.binding)
	}
	return out
}

// domainList extracts just the hostnames, for logs.
func domainList(bindings []DomainBinding) []string {
	out := make([]string, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, b.Domain)
	}
	return out
}

// resolveBindingCerts resolves every domain binding of an app to its
// certificate. Explicit CertIDs are honored as-is; a binding with https=false
// is served over plain HTTP and paired with a nil certificate. Entries with an
// empty CertID (legacy single-domain era, or HTTPS requested before the
// certificate landed) fall back to the deterministic best match, which is then
// frozen back onto the record — the once-implicit choice becomes an explicit,
// durable fact the next caller can rely on. With no covering certificate at all
// such a binding simply stays HTTP-only instead of failing the whole sync: a
// domain without HTTPS is a valid state, not a broken record.
func (h *ProxyHandler) resolveBindingCerts(app *Application) ([]domainCertPair, error) {
	pairs := make([]domainCertPair, 0, len(app.ProxyDomains))
	freeze := map[string]string{} // domain → cert id, for legacy entries
	for _, b := range app.ProxyDomains {
		domain := strings.ToLower(strings.TrimSpace(b.Domain))
		if domain == "" {
			continue
		}
		b.Domain = domain
		if b.HTTPS != nil && !*b.HTTPS {
			b.CertID = ""
			pairs = append(pairs, domainCertPair{binding: b})
			continue
		}
		if b.CertID != "" {
			crt, ok := h.hub.Get(b.CertID)
			if !ok || crt == nil {
				return nil, fmt.Errorf("域名 %s 绑定的证书已不存在，请重新绑定证书或改为仅 HTTP", domain)
			}
			pairs = append(pairs, domainCertPair{binding: b, crt: crt})
			continue
		}
		crt, ok := h.hub.FindByDomain(domain)
		if !ok || crt == nil {
			pairs = append(pairs, domainCertPair{binding: b})
			continue
		}
		freeze[domain] = crt.ID
		pairs = append(pairs, domainCertPair{binding: DomainBinding{Domain: domain, CertID: crt.ID, Auto: true, ForceHTTPS: b.ForceHTTPS, HTTPS: b.HTTPS}, crt: crt})
	}
	if len(freeze) > 0 {
		if err := h.store.UpdateApp(app.ID, func(a *Application) error {
			for i := range a.ProxyDomains {
				if id, ok := freeze[strings.ToLower(strings.TrimSpace(a.ProxyDomains[i].Domain))]; ok {
					a.ProxyDomains[i].CertID = id
					a.ProxyDomains[i].Auto = true
				}
			}
			return nil
		}); err == nil {
			h.log.Info("存量域名绑定已按确定性匹配冻结证书", "app", app.Name, "frozen", freeze)
		}
	}
	return pairs, nil
}

// pushCertFiles writes the certificate chain and key for one domain onto the
// nginx host. Shared by the bind flow and the renewal re-push.
func (h *ProxyHandler) pushCertFiles(agentHub *rpc.Hub, domain string, crt *cert.Certificate) error {
	certBase := fmt.Sprintf("%s/%s", proxyCertDir, domain)
	if err := writeFileOnAgent(agentHub, certBase+".crt", []byte(crt.CertPEM)); err != nil {
		return fmt.Errorf("推送证书失败: %w", err)
	}
	if err := writeFileOnAgent(agentHub, certBase+".key", []byte(crt.KeyPEM)); err != nil {
		return fmt.Errorf("推送私钥失败: %w", err)
	}
	return nil
}

// errReloadTimeout marks an nginx reload that never answered within the
// deadline, so bind can answer 504 for it while config validation failures
// stay a plain 500.
var errReloadTimeout = errors.New("nginx reload 超时")

// Actionable ensure failures — host conditions the user can fix themselves.
// They answer 409 so the message reads as a host problem, not a server bug;
// everything else stays a generic 500 with a log excerpt.
var (
	errProxyDockerUnavailable = errors.New("目标主机 Docker 不可用：请先在主机详情 Docker 页一键安装或启动 Docker 后重试")
	errProxyPortConflict      = errors.New("目标主机 80/443 端口已被占用，反代 Nginx 无法监听：请检查主机上已有 Web 服务，或改用其他主机作为反代节点")
	errProxyImagePull         = errors.New("nginx:alpine 镜像拉取失败：请检查主机网络，或为主机配置 Docker 镜像加速后重试")
)

// Exit codes of the ensure scripts, checked by classifyEnsureError. The check
// script emits 0 (inspect line), 3 (container missing) or 4/5/6 (docker /
// daemon / mkdir broken); the run script emits 10 (docker run failed) or 11
// (container not running after start).
const (
	proxyEnsureExitNoContainer = 3
	proxyEnsureExitNoDocker    = 4
	proxyEnsureExitDaemonDown  = 5
	proxyEnsureExitMkdirFailed = 6
	proxyEnsureExitRunFailed   = 10
	proxyEnsureExitNotRunning  = 11
)

// proxyEnsureCheckScript probes whether the system proxy container is present
// and healthy. Exit 0 prints "status|mounts" for proxyContainerHealthy; the
// other exits map to classifyEnsureError. The mkdir is not incidental: the
// bind mounts need both host dirs to exist before docker run.
func proxyEnsureCheckScript() string {
	return fmt.Sprintf(`mkdir -p %s %s || exit %d
command -v docker >/dev/null 2>&1 || exit %d
docker info >/dev/null 2>&1 || exit %d
docker inspect %s >/dev/null 2>&1 || exit %d
echo "$(docker inspect --format '{{.State.Status}}' %s)|$(docker inspect --format '{{range .Mounts}}{{.Source}}:{{.Destination}};{{end}}' %s)"`,
		proxyConfigDir, proxyCertDir, proxyEnsureExitMkdirFailed,
		proxyEnsureExitNoDocker,
		proxyEnsureExitDaemonDown,
		nginxContainer, proxyEnsureExitNoContainer,
		nginxContainer, nginxContainer)
}

// proxyEnsureRunScript rebuilds the proxy container from scratch — same
// idempotent rm -f + run replacement pattern as the socat mesh forwarder.
// --network host is load-bearing: local-mode upstreams are 127.0.0.1:<port>,
// which under bridge networking would point at the container itself and
// blackhole traffic; host networking makes it the host's loopback and lets
// nginx bind 80/443 directly (no -p mappings to keep in sync). Both mounts
// are :ro — nginx only reads conf and certs, writes go through file pushes.
// The 2s settle + status check turns "started but immediately dying" (port
// conflict, bad config) into a classified error instead of a silent success.
func proxyEnsureRunScript() string {
	return fmt.Sprintf(`docker rm -f %s 2>/dev/null
docker run -d --name %s --restart unless-stopped --network host --label watchman.managed=proxy -v %s:/etc/nginx/conf.d:ro -v %s:/opt/apps/nginx/certs:ro nginx:alpine || exit %d
sleep 2
st=$(docker inspect --format '{{.State.Status}}' %s 2>/dev/null || echo missing)
if [ "$st" != "running" ]; then
  echo "STATUS=$st"
  docker logs --tail 30 %s 2>&1 || true
  exit %d
fi`,
		nginxContainer,
		nginxContainer, proxyConfigDir, proxyCertDir, proxyEnsureExitRunFailed,
		nginxContainer,
		nginxContainer, proxyEnsureExitNotRunning)
}

// proxyContainerHealthy parses the check script's "status|mounts" line: the
// container must be running with both host dirs mounted where the system
// expects them. Anything else (stopped, recreated by hand without the mounts,
// a user container squatting on the name) triggers a rebuild.
func proxyContainerHealthy(out string) bool {
	status, mounts, ok := strings.Cut(out, "|")
	if !ok || strings.TrimSpace(status) != "running" {
		return false
	}
	return strings.Contains(mounts, proxyConfigDir+":/etc/nginx/conf.d") &&
		strings.Contains(mounts, proxyCertDir+":/opt/apps/nginx/certs")
}

// ensureProxyNginx idempotently guarantees the system-managed reverse-proxy
// container on the nginx host — the 1Panel OpenResty / dokploy-traefik hosting
// model, minus their dependencies: no host-level nginx install, no docker.sock
// exposure, config still flows through audited file pushes + agent reloads.
// The check is a sub-second exec that leaves a healthy container untouched;
// missing/broken containers are rebuilt. Callers hold pushMu so a rebuild
// never races an in-flight cert/conf push or reload.
func (h *ProxyHandler) ensureProxyNginx(agentHub *rpc.Hub) error {
	res, err := execOnAgent(nil, agentHub, "proxy-ensure-check-"+randomToken(4), proxyEnsureCheckScript(), 30, 0, nil)
	if err != nil {
		return fmt.Errorf("反代容器检查失败: %w", err)
	}
	switch res.GetExitCode() {
	case 0:
		if proxyContainerHealthy(string(res.GetStdout())) {
			return nil
		}
		h.log.Info("反代容器状态异常（停止或挂载缺失），正在重建")
	case proxyEnsureExitNoContainer:
		h.log.Info("反代容器不存在，正在初始化")
	default:
		// docker / daemon / mkdir broken — classified as-is, no rebuild
		// attempt that would fail the same way.
		return classifyEnsureError(res.GetExitCode(), string(res.GetStdout()), string(res.GetStderr()))
	}
	res, err = execOnAgent(nil, agentHub, "proxy-ensure-run-"+randomToken(4), proxyEnsureRunScript(), 300, 0, nil)
	if err != nil {
		return fmt.Errorf("反代容器重建失败: %w", err)
	}
	if res.GetExitCode() != 0 {
		return classifyEnsureError(res.GetExitCode(), string(res.GetStdout()), string(res.GetStderr()))
	}
	return nil
}

// classifyEnsureError turns a failed ensure exec into the error the user
// sees. Pure string classification over the exec's exit code and captured
// output, so it is table-driven testable. Order matters: docker availability
// first (nothing else can succeed without it), then pull vs runtime vs
// port-conflict by output sniffing, generic + log excerpt last so no failure
// is ever silently swallowed.
func classifyEnsureError(exit int32, stdout, stderr string) error {
	switch {
	case exit == proxyEnsureExitNoDocker || exit == proxyEnsureExitDaemonDown:
		return errProxyDockerUnavailable
	case exit == proxyEnsureExitRunFailed && proxyPullFailure(stderr):
		return errProxyImagePull
	case strings.Contains(strings.ToLower(stdout+"\n"+stderr), "address already in use"):
		return errProxyPortConflict
	}
	excerpt := strings.TrimSpace(stderr)
	if excerpt == "" {
		excerpt = strings.TrimSpace(stdout)
	}
	if len(excerpt) > 200 {
		excerpt = excerpt[:200] + "…"
	}
	if excerpt != "" {
		return fmt.Errorf("反代 Nginx 容器保障失败: %s", excerpt)
	}
	return fmt.Errorf("反代 Nginx 容器保障失败（exit %d）", exit)
}

// proxyPullFailure reports whether a `docker run` failure was the image pull
// (registry unreachable / rate-limited / image gone) rather than a runtime
// error — the user-facing fix differs: 配置镜像加速 vs 查看日志.
func proxyPullFailure(stderr string) bool {
	s := strings.ToLower(stderr)
	for _, kw := range []string{
		"unable to find image", "pull access denied", "manifest",
		"i/o timeout", "client.timeout exceeded", "tls handshake timeout",
		"dial tcp", "proxyconnect", "connection reset by peer", "unexpected eof",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// nginxReloadError carries an nginx -t/reload failure together with the
// raw -t output, so pushVhost can attribute the failure (errors.As) before
// deciding whether compensation is safe. A plain wrapped string would lose
// the output to the caller-visible message alone.
type nginxReloadError struct {
	output string
}

func (e *nginxReloadError) Error() string {
	return fmt.Sprintf("nginx 配置校验失败: %s", e.output)
}

// reloadNginx validates the pushed config (nginx -t) and hot-reloads nginx in
// the proxy container. Shared by the bind flow and the renewal re-push.
func (h *ProxyHandler) reloadNginx(agentHub *rpc.Hub) error {
	script := fmt.Sprintf(
		`docker exec %[1]s nginx -t 2>&1 && docker exec %[1]s nginx -s reload 2>&1`,
		nginxContainer)
	res, err := execOnAgent(nil, agentHub, "proxy-reload-"+randomToken(4), script, 30, 0, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errReloadTimeout, err)
	}
	if res.GetExitCode() != 0 {
		out := string(res.GetStdout())
		if out == "" {
			out = string(res.GetStderr())
		}
		return &nginxReloadError{output: strings.TrimSpace(out)}
	}
	return nil
}

// SwitchCertBindings atomically re-points app domain bindings (and any matching
// pending references) from sourceIDs to newCert for domains covered by newCert.
// Source certificates are left untouched in the hub so admins can delete them
// manually. Called right before notifyRenewed so RepushAppCerts pushes newCert
// to every switched serving host.
func (h *ProxyHandler) SwitchCertBindings(sourceIDs []string, newCert *cert.Certificate) (affectedApps []string, switchedDomains int) {
	if h == nil || h.store == nil || newCert == nil || newCert.ID == "" {
		return nil, 0
	}
	sourceSet := make(map[string]bool, len(sourceIDs))
	for _, id := range sourceIDs {
		id = strings.TrimSpace(id)
		if id != "" && id != newCert.ID {
			sourceSet[id] = true
		}
	}
	if len(sourceSet) == 0 {
		return nil, 0
	}
	h.bindMu.Lock()
	defer h.bindMu.Unlock()

	for _, app := range h.store.ListApps() {
		changedDomains := 0
		pendingUpdated := false
		// UpdateApp rolls the in-memory record back when the disk write fails,
		// so a failed app is neither switched nor counted: reporting it as
		// switched would leave the caller's log claiming a migration that a
		// restart silently undoes.
		if err := h.store.UpdateApp(app.ID, func(a *Application) error {
			for i := range a.ProxyDomains {
				b := &a.ProxyDomains[i]
				if sourceSet[b.CertID] && certCoversDomain(newCert, b.Domain) {
					b.CertID = newCert.ID
					changedDomains++
				}
			}
			if a.ProxyPending != nil {
				if sourceSet[a.ProxyPending.MergeCertID] {
					a.ProxyPending.MergeCertID = newCert.ID
					pendingUpdated = true
				}
				for i := range a.ProxyPending.Domains {
					pd := &a.ProxyPending.Domains[i]
					if sourceSet[pd.CertID] && certCoversDomain(newCert, pd.Domain) {
						pd.CertID = newCert.ID
						pendingUpdated = true
					}
				}
			}
			return nil
		}); err != nil {
			if h.log != nil {
				h.log.Warn("切换应用证书绑定失败，该应用仍指向源证书", "app", app.ID, "cert", newCert.ID, "err", err)
			}
			continue
		}
		if changedDomains > 0 || pendingUpdated {
			affectedApps = append(affectedApps, app.Name)
			switchedDomains += changedDomains
		}
	}
	return affectedApps, switchedDomains
}

// repushTarget names one app whose freshly stored certificate must be
// re-distributed, the domain bindings affected and the host its nginx runs on.
type repushTarget struct {
	app        *Application
	bindings   []DomainBinding
	targetHost string
}

// appsForCertPush selects what a freshly stored certificate must update.
// Identity first: a binding whose CertID equals the certificate is always
// re-pushed — a renewed certificate keeps serving exactly the domains it was
// bound to, and another certificate covering the same domain can never
// silently replace it. Legacy entries (empty CertID, pre-explicit-binding
// records) keep the domain-coverage rule, gated on the deterministic
// FindByDomain so two overlapping certificates don't take turns. nginx runs
// on the app host for local mode and on the gateway host for gateway mode.
func (h *ProxyHandler) appsForCertPush(crt *cert.Certificate, apps []*Application) []repushTarget {
	if crt == nil {
		return nil
	}
	var out []repushTarget
	for _, app := range apps {
		var matched []DomainBinding
		for _, b := range app.ProxyDomains {
			domain := strings.TrimSpace(strings.ToLower(b.Domain))
			if domain == "" {
				continue
			}
			if b.CertID == crt.ID {
				matched = append(matched, DomainBinding{Domain: domain, CertID: b.CertID})
				continue
			}
			if b.CertID == "" {
				if best, ok := h.hub.FindByDomain(domain); ok && best.ID == crt.ID {
					matched = append(matched, DomainBinding{Domain: domain, CertID: crt.ID})
				}
			}
		}
		if len(matched) == 0 {
			continue
		}
		targetHost := app.HostID
		if app.ProxyMode == "gateway" && app.ProxyGatewayHostID != "" {
			targetHost = app.ProxyGatewayHostID
		}
		out = append(out, repushTarget{app: app, bindings: matched, targetHost: targetHost})
	}
	return out
}

// RepushAppCerts re-distributes a freshly stored certificate to every nginx
// host serving a domain explicitly bound to it. Wired as the cert hub's
// OnRenewed callback (see Hub.SetOnRenewed) so renewals — and any new
// issuance or import bound to app domains — reach the serving hosts instead
// of silently going stale at expiry. System-triggered, not a user operation:
// per-app failures are logged and never block the remaining apps or the
// renewal flow itself (per §7 it stays out of the operation audit).
func (h *ProxyHandler) RepushAppCerts(crt *cert.Certificate) {
	if crt == nil || crt.CertPEM == "" || crt.KeyPEM == "" {
		return
	}
	if h.pendingWake != nil {
		h.kickPending()
	}
	// Wired through the router with both deps set; the nil guards keep the
	// hub callback safe in any other wiring (tests, future callers).
	if h.store == nil || h.reg == nil {
		return
	}
	for _, t := range h.appsForCertPush(crt, h.store.ListApps()) {
		agentHub := h.reg.Hub(t.targetHost)
		if agentHub == nil {
			h.log.Warn("证书回推跳过：nginx 主机 Agent 不在线", "app", t.app.Name, "host_id", t.targetHost)
			continue
		}
		h.pushMu.Lock()
		err := error(nil)
		for _, b := range t.bindings {
			if err = h.pushCertFiles(agentHub, b.Domain, crt); err != nil {
				break
			}
		}
		if err == nil {
			err = h.reloadNginx(agentHub)
		}
		h.pushMu.Unlock()
		if err != nil {
			h.log.Warn("证书回推失败", "app", t.app.Name, "domains", domainList(t.bindings), "error", err.Error())
			continue
		}
		h.log.Info("证书回推完成", "app", t.app.Name, "cert", crt.ID, "bindings", len(t.bindings))
	}
}

// defaultUpstream derives the proxy target for the app.
//
// Gateway mode has two paths to the app host and 异地组网 is NOT a
// prerequisite:
//   - 组网路径：app host and gateway host are BOTH in the overlay → use the app
//     host's 100.x address (works even behind NAT);
//   - 直连路径：otherwise proxy straight to the app host's public IP, falling
//     back to its internal IP (same LAN / VPC).
//
// 127.0.0.1 is never used as a gateway upstream: it would point at the gateway
// itself and blackhole traffic.
func (h *ProxyHandler) defaultUpstream(app *Application, mode, gatewayHostID string) (string, error) {
	port := firstPublishedPort(app)
	if port == 0 {
		port = defaultProxyUpstreamPort
	}
	if mode == "local" {
		return fmt.Sprintf("127.0.0.1:%d", port), nil
	}

	appMesh, gwMesh := "", ""
	if h.networkStore != nil {
		if st, ok := h.networkStore.GetNodeStatus(app.HostID); ok {
			appMesh = st.IP
		}
		if gatewayHostID != "" {
			if st, ok := h.networkStore.GetNodeStatus(gatewayHostID); ok {
				gwMesh = st.IP
			}
		}
	}
	appPublicIP, appInternalIP := "", ""
	if ag := h.reg.GetAgent(app.HostID); ag != nil {
		appPublicIP, appInternalIP = ag.PublicIP, ag.InternalIP
	}
	return resolveGatewayUpstream(port, appMesh, gwMesh, appPublicIP, appInternalIP)
}

// resolveGatewayUpstream picks the gateway → app host upstream:
//   - 组网：both ends carry a mesh IP → the app host's 100.x;
//   - 直连：otherwise the app host's public IP, then its internal IP.
//
// The address is built with net.JoinHostPort, so an IPv6 host is bracketed
// ([2001:db8::1]:8080) for nginx proxy_pass; a bare "2a13:...:8080" would be
// an invalid proxy_pass target.
// 127.0.0.1 is deliberately never returned (it would point at the gateway
// itself and blackhole traffic); when nothing resolves the caller must ask the
// user for an explicit Upstream.
func resolveGatewayUpstream(port int, appMesh, gwMesh, appPublicIP, appInternalIP string) (string, error) {
	if appMesh != "" && gwMesh != "" {
		return net.JoinHostPort(appMesh, strconv.Itoa(port)), nil
	}
	if appPublicIP != "" {
		return net.JoinHostPort(appPublicIP, strconv.Itoa(port)), nil
	}
	if appInternalIP != "" {
		return net.JoinHostPort(appInternalIP, strconv.Itoa(port)), nil
	}
	return "", fmt.Errorf("无法确定网关到应用主机的上游地址：应用主机未加入异地组网，且没有可用的公网/内网 IP；请在应用详情「域名与反代」手动填写 Upstream")
}

// validProxyDomain enforces a strict RFC-1035-ish hostname shape.
func validProxyDomain(d string) bool {
	if len(d) == 0 || len(d) > 253 {
		return false
	}
	for _, label := range strings.Split(d, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// hostHasIPv6 reports whether the serving host reported any usable IPv6
// address (RegisterRequest.ipv6_addrs, §3.1). False covers three cases that
// all render IPv4-only: the host genuinely has no IPv6, the agent predates
// the field and never reported, and the registry is unavailable (unit
// tests). Rendering [::] listeners unconditionally would break the second
// class the other way: nginx fails to start on a host whose kernel has
// IPv6 disabled, and the bind compensation would then delete a previously
// working IPv4 vhost. An IPv6-only host such as kite.ai (eth0 carries only
// a global IPv6 address) needs the dual-stack render, or Cloudflare
// origin pulls over IPv6 find nothing listening on :80/:443 and answer 521.
func (h *ProxyHandler) hostHasIPv6(hostID string) bool {
	if h == nil || h.reg == nil {
		return false
	}
	ag := h.reg.GetAgent(hostID)
	return ag != nil && len(ag.IPv6Addrs) > 0
}

// renderVhosts produces the nginx config for one application. A domain with a
// certificate gets an optional 80→443 redirect block plus a 443 server block
// carrying that domain's own certificate (each domain may come from a
// different CA/vendor); a domain without one (https=false, or HTTPS pending a
// background issuance) gets a single :80 block that proxies the request
// directly — binding never requires HTTPS. All blocks proxy to the same
// upstream; nginx SNI picks the right cert per name. When ipv6 is true each
// block also listens on the IPv6 wildcard ([::]:80 / [::]:443 ssl), so a
// host whose public address is IPv6-only still answers Cloudflare and CA
// origin pulls; IPv4-only hosts keep the plain listen lines.
func renderVhosts(bindings []DomainBinding, upstream string, websocket bool, ipv6 bool) string {
	var b strings.Builder
	for _, bd := range bindings {
		domain := bd.Domain
		hasCert := bd.CertID != ""
		fmt.Fprintf(&b, "# Generated by Watchman for %s\n", domain)
		fmt.Fprintf(&b, "server {\n")
		fmt.Fprintf(&b, "    listen 80;\n")
		if ipv6 {
			fmt.Fprintf(&b, "    listen [::]:80;\n")
		}
		fmt.Fprintf(&b, "    server_name %s;\n", domain)
		if hasCert && bd.ForceHTTPS {
			fmt.Fprintf(&b, "    return 301 https://$host$request_uri;\n")
		} else {
			// No forced redirect: :80 serves the app directly over plain
			// HTTP. The 1m nginx default body limit applies here too, same
			// as on :443 — proxied uploads would otherwise be truncated
			// with a confusing 413.
			fmt.Fprintf(&b, "    client_max_body_size 64m;\n\n")
			renderProxyLocation(&b, upstream, websocket, "http")
		}
		fmt.Fprintf(&b, "}\n\n")
		if !hasCert {
			continue
		}
		fmt.Fprintf(&b, "server {\n")
		fmt.Fprintf(&b, "    listen 443 ssl;\n")
		if ipv6 {
			fmt.Fprintf(&b, "    listen [::]:443 ssl;\n")
		}
		fmt.Fprintf(&b, "    http2 on;\n")
		fmt.Fprintf(&b, "    server_name %s;\n", domain)
		fmt.Fprintf(&b, "    ssl_certificate %s/%s.crt;\n", proxyCertDir, domain)
		fmt.Fprintf(&b, "    ssl_certificate_key %s/%s.key;\n", proxyCertDir, domain)
		fmt.Fprintf(&b, "    ssl_protocols TLSv1.2 TLSv1.3;\n")
		// nginx defaults to a 1m body limit; proxied uploads would be silently
		// truncated with a confusing 413 for the app behind the vhost.
		fmt.Fprintf(&b, "    client_max_body_size 64m;\n\n")
		renderProxyLocation(&b, upstream, websocket, "https")
		fmt.Fprintf(&b, "}\n\n")
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// renderProxyLocation writes the shared proxy location block. proto is the
// scheme the client used — https on :443, http on a plain :80 vhost — so the
// app behind the proxy sees the real client-facing scheme.
func renderProxyLocation(b *strings.Builder, upstream string, websocket bool, proto string) {
	fmt.Fprintf(b, "    location / {\n")
	fmt.Fprintf(b, "        proxy_pass http://%s;\n", upstream)
	fmt.Fprintf(b, "        proxy_set_header Host $host;\n")
	fmt.Fprintf(b, "        proxy_set_header X-Real-IP $remote_addr;\n")
	fmt.Fprintf(b, "        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
	fmt.Fprintf(b, "        proxy_set_header X-Forwarded-Proto %s;\n", proto)
	if websocket {
		fmt.Fprintf(b, "        proxy_set_header Upgrade $http_upgrade;\n")
		fmt.Fprintf(b, "        proxy_set_header Connection \"upgrade\";\n")
		fmt.Fprintf(b, "        proxy_read_timeout 300s;\n")
	}
	fmt.Fprintf(b, "    }\n")
}

// writeFileOnAgent streams one small file (cert/conf) through the existing
// FileOp write protocol with sha256 verification.
func writeFileOnAgent(hub *rpc.Hub, path string, data []byte) error {
	opID := "proxy-w-" + randomToken(6)
	sum := sha256.Sum256(data)
	expected := hex.EncodeToString(sum[:])

	ackCh := make(chan *agentpb.Ack, 1)
	hub.SetRespHandler(opID, func(msg *agentpb.AgentMessage) {
		hub.SetRespHandler(opID, nil)
		if msg == nil {
			ackCh <- nil
			return
		}
		ackCh <- msg.GetAck()
	})

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_FileOp{
			FileOp: &agentpb.FileOp{
				OpId:      opID,
				Op:        "write",
				Path:      path,
				Overwrite: true,
				TotalSize: int64(len(data)),
				Sha256:    expected,
			},
		},
	})

	// The agent expects the initial op followed by data chunks; chunk sequence
	// starts at 0.
	seq := uint32(0)
	for offset := 0; offset < len(data); offset += writeChunkSize {
		end := offset + writeChunkSize
		if end > len(data) {
			end = len(data)
		}
		hub.Send(&agentpb.ServerMessage{
			Payload: &agentpb.ServerMessage_FileOp{
				FileOp: &agentpb.FileOp{
					OpId:     opID,
					Op:       "write",
					Path:     path,
					Offset:   int64(offset),
					ChunkSeq: seq,
					Data:     data[offset:end],
					// The agent's write session completes only when a frame
					// carries total_size and the byte count reaches it, so the
					// final chunk must repeat the header's TotalSize.
					TotalSize: int64(len(data)),
					Sha256:    expected,
				},
			},
		})
		seq++
	}

	select {
	case ack := <-ackCh:
		if ack == nil {
			return fmt.Errorf("agent disconnected")
		}
		if !ack.GetOk() {
			return fmt.Errorf("agent rejected write: %s", ack.GetError())
		}
		return nil
	case <-time.After(fileWriteTimeout):
		hub.SetRespHandler(opID, nil)
		return fmt.Errorf("write timeout")
	}
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// ---- ACME HTTP-01 经服务主机转发（解决绑定域名签发的鸡生蛋问题） ----
//
// 绑定契约是「先有可用证书、再写任何主机」；而 http-01 只有 CA 能访问
// http://<域名>/.well-known/acme-challenge/ 时才成立。应用域名的解析
// 指向服务主机（local = 应用主机，gateway = 网关主机），永远不指向控制
// 端——控制端自己的 :80 应答器收不到 CA 的取回请求，http-01 对应用域名
// 结构上不可能成功，只剩 dns-01 可选。
//
// 解法与 1Panel 同思路：签发期间在服务主机（其上的系统托管反代
// watchman-proxy-nginx 正是域名的 :80 拥有者）临时下发一个只含挑战转发的
// vhost，把 /.well-known/acme-challenge/ 反代回控制端；控制端 HTTP 栈经
// ServeSharedHTTP01 从共享注册表应答（cert 包 http01shared.go）。订单结束
// 即删除临时 vhost 并重载。续期/重新签发走同一机制。

// acmeForwardConfName 固定文件名：签发全程在 hub.acmeMu 下串行执行，
// 不存在并发写冲突，且清理时能幂等覆盖。
//
// The "00-" prefix is load-bearing. Binds now land over HTTP first, so the
// app's own vhost (watchman-<appID>.conf) already declares the same
// server_name on :80 while a certificate is being issued. nginx tolerates the
// duplicate but serves the name from whichever block it read first, so the
// temporary forward must sort ahead of the app's file to answer the challenge
// at all.
const acmeForwardConfName = "00-watchman-acme-forward.conf"

// BuildAcmeForwardVhost renders the temporary server block that answers ACME
// http-01 challenge fetches for the given domains by forwarding them to the
// panel base URL. server_name 列表经 validProxyDomain 白名单校验后才允许
// 进入渲染（调用方负责），杜绝 nginx 配置注入。
func BuildAcmeForwardVhost(domains []string, panelBase string) string {
	return buildAcmeForwardVhost(domains, panelBase, "", false, false)
}

// buildAcmeForwardVhost is BuildAcmeForwardVhost plus an optional pass-through
// for non-challenge traffic. Because the temporary vhost owns the name while it
// exists (see acmeForwardConfName), a block with only the challenge location
// would answer every other request with 404 — with HTTP-first binds that means
// the site goes dark for the several minutes an issuance takes. When the serving
// app's upstream is known, the normal proxy location is mirrored here.
func buildAcmeForwardVhost(domains []string, panelBase, upstream string, websocket bool, ipv6 bool) string {
	var b strings.Builder
	b.WriteString("# Temporary ACME http-01 forward vhost generated by Watchman; removed after issuance.\n")
	b.WriteString("server {\n")
	b.WriteString("    listen 80;\n")
	if ipv6 {
		b.WriteString("    listen [::]:80;\n")
	}
	b.WriteString("    server_name " + strings.Join(domains, " ") + ";\n")
	writeAcmeForwardLocation(&b, panelBase)
	if upstream != "" {
		b.WriteString("    client_max_body_size 64m;\n")
		renderProxyLocation(&b, upstream, websocket, "http")
	}
	b.WriteString("}\n")
	return b.String()
}

// writeAcmeForwardLocation emits the challenge location. proxy_pass carries no
// URI part, so nginx forwards the original /.well-known/acme-challenge/<token>
// path unchanged to the panel, whose HTTP stack answers from the shared
// registry on any port it serves.
//
// proxy_ssl_server_name is not optional for an https panel base: without SNI
// the TLS handshake to a name-based virtual host (or a CDN/WAF in front of the
// panel) fails or returns the wrong site, and the CA sees a 502 from the
// serving host's nginx instead of the challenge. Harmless for http upstreams.
func writeAcmeForwardLocation(b *strings.Builder, panelBase string) {
	fmt.Fprintf(b, "    location ^~ /.well-known/acme-challenge/ {\n")
	fmt.Fprintf(b, "        proxy_pass %s;\n", strings.TrimSuffix(strings.TrimSpace(panelBase), "/"))
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(panelBase)), "https://") {
		fmt.Fprintf(b, "        proxy_ssl_server_name on;\n")
	}
	fmt.Fprintf(b, "        proxy_set_header Host $proxy_host;\n")
	fmt.Fprintf(b, "        proxy_set_header X-Real-IP $remote_addr;\n")
	fmt.Fprintf(b, "        proxy_read_timeout 30s;\n")
	fmt.Fprintf(b, "    }\n")
}

// validPanelBase reports whether the forward target looks like a bare
// scheme://host[:port] URL (no path, no userinfo, no metacharacters that could
// break out of the proxy_pass directive).
func validPanelBase(base string) bool {
	base = strings.TrimSpace(base)
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return false
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://")
	if rest == "" || strings.ContainsAny(rest, "/?#@;'\"{} \t\n") {
		return false
	}
	return true
}

// ServingHostForDomains resolves the host that terminates traffic for the given
// domains: gateway host in gateway mode, the app host otherwise. ok=false
// when no bound app matches (or the store is absent) — the caller then keeps
// panel-local http-01 semantics.
func (h *ProxyHandler) ServingHostForDomains(domains []string) (string, bool) {
	hostDomains := h.ServingHostsForDomains(domains)
	if len(hostDomains) == 0 {
		return "", false
	}
	hosts := make([]string, 0, len(hostDomains))
	for hostID := range hostDomains {
		hosts = append(hosts, hostID)
	}
	sort.Strings(hosts)
	return hosts[0], true
}

// ServingHostsForDomains groups non-wildcard identifiers by the host that
// terminates their HTTP traffic (app host in local mode, gateway host in
// gateway mode). Returns an empty map when no domain is bound to an app.
func (h *ProxyHandler) ServingHostsForDomains(domains []string) map[string][]string {
	if h.store == nil {
		return nil
	}
	want := make(map[string]bool, len(domains))
	for _, d := range domains {
		d = strings.TrimSpace(strings.ToLower(d))
		if d == "" || strings.HasPrefix(d, "*.") {
			continue
		}
		want[d] = true
	}
	if len(want) == 0 {
		return nil
	}
	out := make(map[string][]string)
	seenPerHost := make(map[string]map[string]bool)
	for _, a := range h.store.ListApps() {
		hosts := proxyTargetHosts(a)
		if len(hosts) == 0 || hosts[0] == "" {
			continue
		}
		targetHost := hosts[0]
		for _, b := range a.ProxyDomains {
			domain := strings.ToLower(strings.TrimSpace(b.Domain))
			if domain == "" || !want[domain] {
				continue
			}
			if seenPerHost[targetHost] == nil {
				seenPerHost[targetHost] = make(map[string]bool)
			}
			if !seenPerHost[targetHost][domain] {
				seenPerHost[targetHost][domain] = true
				out[targetHost] = append(out[targetHost], domain)
			}
		}
	}
	for _, list := range out {
		sort.Strings(list)
	}
	return out
}

// PanelHost resolves the host this panel itself runs on: the registered
// agent whose hostname matches this process's OS hostname. It returns the
// host id and the agent's public IP (which may be empty if not yet reported).
// ok=false only when the panel host is not enrolled at all. When several
// agents share the hostname, priority is:
//  1. online with public IP
//  2. online without public IP
//  3. offline with public IP
//  4. offline without public IP
func (h *ProxyHandler) PanelHost() (hostID, publicIP string, ok bool) {
	if h.reg == nil {
		return "", "", false
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		return "", "", false
	}
	var bestID, bestIP string
	bestRank := 0
	for _, ag := range h.reg.ListAgents() {
		if ag == nil || ag.Hostname != hostname {
			continue
		}
		ip := strings.TrimSpace(ag.PublicIP)
		rank := 1
		if ag.Status == "online" {
			rank += 2
		}
		if ip != "" {
			rank += 1
		}
		if rank > bestRank {
			bestRank = rank
			bestID = ag.ID
			bestIP = ip
		}
	}
	if bestID != "" {
		return bestID, bestIP, true
	}
	return "", "", false
}

// hostServesProxy reports whether hostID runs a system-managed reverse proxy
// for at least one application with bound domains.
func (h *ProxyHandler) hostServesProxy(hostID string) bool {
	if h.store == nil || hostID == "" {
		return false
	}
	for _, a := range h.store.ListApps() {
		if len(a.ProxyDomains) == 0 {
			continue
		}
		for _, target := range proxyTargetHosts(a) {
			if target == hostID {
				return true
			}
		}
	}
	return false
}

// ServingHostsForDomainsWithPanel is ServingHostsForDomains plus the panel's
// own identifier (bound panelDomain, or public IP when unbound) when the panel
// host itself actually runs an application reverse proxy on :80/:443. When the
// panel host serves no proxied applications, its :80 is free for the temporary
// ACME listener and we must not spin up nginx:alpine unnecessarily.
func (h *ProxyHandler) ServingHostsForDomainsWithPanel(domains []string, panelDomain string) map[string][]string {
	var panelDomains []string
	if d := strings.TrimSpace(panelDomain); d != "" {
		panelDomains = []string{d}
	}
	return h.ServingHostsForDomainsWithPanels(domains, panelDomains)
}

// ServingHostsForDomainsWithPanels generalizes ServingHostsForDomainsWithPanel
// to cover the primary domain and any configured extra/alias panel domains.
func (h *ProxyHandler) ServingHostsForDomainsWithPanels(domains []string, panelDomains []string) map[string][]string {
	out := h.ServingHostsForDomains(domains)
	hostID, publicIP, ok := h.PanelHost()
	if !ok || !h.hostServesProxy(hostID) {
		return out
	}

	panelSet := make(map[string]bool, len(panelDomains))
	for _, d := range panelDomains {
		if k := strings.ToLower(strings.TrimSpace(d)); k != "" {
			panelSet[k] = true
		}
	}
	var panelTargets []string
	for _, d := range domains {
		norm := strings.ToLower(strings.TrimSpace(d))
		if norm == "" || strings.HasPrefix(norm, "*.") {
			continue
		}
		if len(panelSet) > 0 {
			if panelSet[norm] {
				panelTargets = append(panelTargets, norm)
			}
			continue
		}
		if ip := net.ParseIP(norm); ip != nil && (publicIP == "" || ip.Equal(net.ParseIP(publicIP))) {
			panelTargets = append(panelTargets, ip.String())
		}
	}
	if len(panelTargets) == 0 {
		return out
	}
	if out == nil {
		out = make(map[string][]string)
	}
	existing := make(map[string]bool, len(out[hostID]))
	for _, d := range out[hostID] {
		existing[d] = true
	}
	for _, t := range panelTargets {
		if !existing[t] {
			existing[t] = true
			out[hostID] = append(out[hostID], t)
		}
	}
	sort.Strings(out[hostID])
	return out
}

// reconcileHost ensures and reloads the reverse proxy on a single host.
// Returns true when the reload succeeded (or the host is Windows, which has
// nothing to reconcile).
func (h *ProxyHandler) reconcileHost(hostID string) bool {
	if h.reg == nil || hostID == "" {
		return false
	}
	hub := h.reg.Hub(hostID)
	if hub == nil {
		h.log.Info("startup proxy reconcile skipped: host offline", "host_id", hostID)
		return false
	}
	if ag := h.reg.GetAgent(hostID); ag != nil && strings.EqualFold(ag.OS, "windows") {
		return true
	}
	h.pushMu.Lock()
	ensureErr := h.ensureProxyNginx(hub)
	var reloadErr error
	if ensureErr == nil {
		reloadErr = h.reloadNginx(hub)
	}
	h.pushMu.Unlock()
	if ensureErr != nil {
		h.log.Warn("startup proxy reconcile: ensure failed", "host_id", hostID, "error", ensureErr.Error())
		return false
	}
	if reloadErr != nil {
		h.log.Warn("startup proxy reconcile: reload failed", "host_id", hostID, "error", reloadErr.Error())
		return false
	}
	h.log.Info("startup proxy reconcile: reverse proxy reloaded", "host_id", hostID)
	return true
}

// ReconcileHostOnce reconciles the reverse proxy on hostID at most once per
// panel lifecycle, triggered when an agent connects. If the host serves no
// proxied applications it returns immediately; if reconciliation fails, it
// leaves the host unmarked so the next reconnect can retry.
func (h *ProxyHandler) ReconcileHostOnce(hostID string) {
	if h == nil || h.store == nil || h.reg == nil || hostID == "" {
		return
	}
	if !h.hostServesProxy(hostID) {
		return
	}
	h.reconciledMu.Lock()
	done := h.reconciledHosts != nil && h.reconciledHosts[hostID]
	h.reconciledMu.Unlock()
	if done {
		return
	}
	if h.reconcileHost(hostID) {
		h.reconciledMu.Lock()
		if h.reconciledHosts == nil {
			h.reconciledHosts = make(map[string]bool)
		}
		h.reconciledHosts[hostID] = true
		h.reconciledMu.Unlock()
	}
}

// ReconcileLocalProxies re-binds the reverse proxy on every host that serves
// application domains, once, at panel startup. The panel no longer holds
// :80/:443, so a proxy left deaf by the old conflict (nginx could not bind
// while the panel held the ports) must be reloaded once so it picks the ports
// up; without this the app domains on the panel host stay dead until the
// next bind/unbind/renewal touches the proxy. Best effort and log-only:
// offline hosts are skipped, and a failure here never blocks startup.
func (h *ProxyHandler) ReconcileLocalProxies() {
	if h.store == nil || h.reg == nil {
		return
	}
	seen := make(map[string]bool)
	for _, a := range h.store.ListApps() {
		if len(a.ProxyDomains) == 0 {
			continue
		}
		mode := a.ProxyMode
		if mode == "" {
			mode = "local"
		}
		var hostID string
		switch mode {
		case "local":
			hostID = a.HostID
		case "gateway":
			hostID = a.ProxyGatewayHostID
		default:
			continue
		}
		if hostID == "" || seen[hostID] {
			continue
		}
		seen[hostID] = true
		h.reconcileHost(hostID)
	}
}

// forwardUpstreamFor resolves the upstream (and websocket choice) of the single
// app that serves these domains from hostID, for the temporary http-01 vhost's
// pass-through location. It returns empty when the domains are unbound, span
// more than one app, are served from another host, or the app has no persisted
// upstream yet — in those cases the temporary vhost answers challenges only.
func (h *ProxyHandler) forwardUpstreamFor(hostID string, domains []string) (string, bool) {
	if h.store == nil || hostID == "" || len(domains) == 0 {
		return "", false
	}
	want := make(map[string]bool, len(domains))
	for _, d := range domains {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
			want[d] = true
		}
	}
	owner, upstream := "", ""
	var websocket *bool
	seen := make(map[string]bool, len(want))
	for _, a := range h.store.ListApps() {
		for _, b := range a.ProxyDomains {
			domain := strings.ToLower(strings.TrimSpace(b.Domain))
			if domain == "" || !want[domain] {
				continue
			}
			// Every domain must belong to the same app served from this host;
			// a partial match would make the temporary block proxy unbound
			// domains to an unrelated app.
			hosts := proxyTargetHosts(a)
			if len(hosts) == 0 || hosts[0] != hostID {
				return "", false
			}
			if owner != "" && owner != a.ID {
				return "", false
			}
			owner = a.ID
			upstream = strings.TrimSpace(a.ProxyUpstream)
			websocket = a.ProxyWebSocket
			seen[domain] = true
		}
	}
	if owner == "" || len(seen) != len(want) || !validProxyUpstream(upstream) {
		return "", false
	}
	return upstream, websocketEnabled(websocket)
}

// validHTTP01ForwardIdentifier validates one non-wildcard ACME identifier for
// nginx server_name in the temporary HTTP-01 forward vhost (domain name or
// IPv4/IPv6 literal).
func validHTTP01ForwardIdentifier(d string) (string, bool) {
	if validProxyDomain(d) {
		return d, true
	}
	if ip := net.ParseIP(d); ip != nil {
		if ip.To4() != nil {
			return ip.String(), true
		}
		return "[" + ip.String() + "]", true
	}
	return "", false
}

// InstallHTTP01Forward provisions the temporary ACME forward vhost on the
// serving host (hostID) and returns a cleanup that removes it. Called by the
// cert issuance flow around one ACME order; the panel address (panelBase) is
// what the serving host proxies challenge fetches back to and must be
// reachable from that host. The fixed conf name keeps repeated installs
// idempotent — issuance is serialized under the cert hub's acmeMu.
func (h *ProxyHandler) InstallHTTP01Forward(hostID, panelBase string, domains []string) (func(), error) {
	if h.reg == nil {
		return nil, fmt.Errorf("主机注册中心未初始化，无法下发 HTTP-01 转发配置")
	}
	// Same-host proxy runs in --network host, so dialing 127.0.0.1:<primaryPort>
	// avoids Hairpin NAT / cloud security-group blocks on the public IP.
	if panelHostID, _, ok := h.PanelHost(); ok && hostID == panelHostID && h.primaryPort != nil {
		if port := strings.TrimSpace(h.primaryPort()); port != "" {
			panelBase = "http://127.0.0.1:" + port
		}
	}
	if !validPanelBase(panelBase) {
		return nil, fmt.Errorf("控制端对外地址无效（%q），无法下发 HTTP-01 转发配置；请先绑定面板域名或用可被服务主机访问的地址打开面板", panelBase)
	}
	clean := make([]string, 0, len(domains))
	seen := make(map[string]bool, len(domains))
	for _, d := range domains {
		d = strings.TrimSpace(strings.ToLower(d))
		// Wildcard identifiers never use HTTP-01 (RFC 8555 §8.4); skip them so
		// mixed SAN sets (e.g. ["*.example.com", "example.com"]) do not fail
		// the hostname check for the plain domain's HTTP-01 forward vhost.
		if d == "" || strings.HasPrefix(d, "*.") || seen[d] {
			continue
		}
		serverName, ok := validHTTP01ForwardIdentifier(d)
		if !ok {
			return nil, fmt.Errorf("域名 %s 格式非法，无法写入 HTTP-01 转发 vhost", d)
		}
		seen[d] = true
		clean = append(clean, serverName)
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("HTTP-01 转发缺少有效非通配符域名")
	}
	agentHub := h.reg.Hub(hostID)
	if agentHub == nil {
		return nil, fmt.Errorf("服务主机 %s Agent 不在线，无法下发 HTTP-01 转发配置", hostID)
	}
	// The forward vhost is served by the same system-managed nginx companion
	// the bound domains rely on; its lifecycle scripts assume a Linux host.
	if ag := h.reg.GetAgent(hostID); ag != nil && strings.EqualFold(ag.OS, "windows") {
		return nil, fmt.Errorf("HTTP-01 转发暂仅支持 Linux 服务主机（系统托管的反代 Nginx 容器依赖 Linux 宿主）")
	}

	confPath := proxyConfigDir + "/" + acmeForwardConfName
	// Mirror the serving app's upstream so the name's normal traffic keeps
	// flowing while the temporary block owns it (see buildAcmeForwardVhost).
	upstream, websocket := h.forwardUpstreamFor(hostID, clean)
	body := buildAcmeForwardVhost(clean, panelBase, upstream, websocket, h.hostHasIPv6(hostID))

	h.pushMu.Lock()
	defer h.pushMu.Unlock()
	if err := h.ensureProxyNginx(agentHub); err != nil {
		return nil, fmt.Errorf("初始化服务主机反代容器失败: %w", err)
	}
	if err := writeFileOnAgent(agentHub, confPath, []byte(body)); err != nil {
		return nil, fmt.Errorf("下发 HTTP-01 转发 vhost 失败: %w", err)
	}
	if err := h.reloadNginx(agentHub); err != nil {
		// The vhost conf is already on disk: remove it so a broken config
		// cannot outlive the attempt, then surface the reload failure.
		_, _ = execOnAgent(nil, agentHub, "acme-fwd-clean-"+randomToken(4),
			"rm -f "+shellQuote(confPath), 30, 0, nil)
		return nil, fmt.Errorf("HTTP-01 转发 vhost 生效失败: %w", err)
	}
	// panelBase and the serving host are the two values every 502 diagnosis
	// needs: the CA reaches the serving host, which then proxies the challenge
	// path back to panelBase. Log them so the failure is reproducible from the
	// certificate log alone.
	if h.log != nil {
		h.log.Info("ACME HTTP-01 转发 vhost 已生效",
			"host", hostID, "panel_base", panelBase, "domains", clean, "path", confPath)
	}
	cleanup := func() {
		liveHub := h.reg.Hub(hostID)
		if liveHub == nil {
			h.log.Warn("ACME 转发 vhost 清理跳过：服务主机已离线（下次下发会覆盖）",
				"host", hostID, "path", confPath)
			return
		}
		h.pushMu.Lock()
		defer h.pushMu.Unlock()
		res, err := execOnAgent(nil, liveHub, "acme-fwd-clean-"+randomToken(4),
			"rm -f "+shellQuote(confPath), 30, 0, nil)
		if err != nil || res.GetExitCode() != 0 {
			h.log.Warn("ACME 转发 vhost 清理失败（不影响后续签发，下次安装会覆盖）",
				"host", hostID, "path", confPath, "err", err)
			return
		}
		if err := h.reloadNginx(liveHub); err != nil {
			h.log.Warn("ACME 转发 vhost 清理后 nginx 重载失败", "host", hostID, "err", err)
		}
	}
	return cleanup, nil
}

// InstallHTTP01ForwardMulti provisions temporary ACME forward vhosts across
// multiple serving hosts (e.g. a multi-SAN certificate spanning apps on
// different hosts), rolling back already-installed hosts if any host fails.
func (h *ProxyHandler) InstallHTTP01ForwardMulti(panelBase string, hostDomains map[string][]string) (func(), error) {
	if len(hostDomains) == 0 {
		return nil, fmt.Errorf("HTTP-01 转发缺少服务主机")
	}
	hosts := make([]string, 0, len(hostDomains))
	for hostID := range hostDomains {
		hosts = append(hosts, hostID)
	}
	sort.Strings(hosts)

	var cleanups []func()
	rollback := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	for _, hostID := range hosts {
		cl, err := h.InstallHTTP01Forward(hostID, panelBase, hostDomains[hostID])
		if err != nil {
			rollback()
			return nil, err
		}
		if cl != nil {
			cleanups = append(cleanups, cl)
		}
	}
	return rollback, nil
}
