package cert

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Handlers mounts the certificate hub REST API.
type Handlers struct {
	hub *Hub
	// panelCertInfo resolves the panel's certificate binding from the panel
	// security settings for the used-by reverse lookup and the delete
	// guard; injected at wiring time to keep the cert package decoupled
	// from the settings store.
	panelCertInfo func() PanelCertBinding
	// appDomains lists deployed applications with a bound domain, for the
	// same used-by lookup (one ref per domain binding, CertID included).
	appDomains func() []AppDomainRef
	// clearAppCertBindings drops the explicit CertID from every domain
	// binding that references a certificate, used by the delete-cert guard's
	// force path; injected at wiring time, nil keeps the guard read-only.
	clearAppCertBindings func(certID string) []string
	// switchAppCertBindings re-points app domain bindings from sourceIDs to
	// newCert after a merge issuance succeeds; injected at wiring time.
	switchAppCertBindings func(sourceIDs []string, newCert *Certificate) (apps []string, domains int)
	// http01ForwardInstall provisions the serving-host ACME forward vhost
	// for one http-01 issuance (hostID = app host for local mode / gateway
	// host for gateway mode; panelBase = the panel address that host
	// proxies the challenge back to). Injected at wiring time; nil keeps
	// http-01 panel-local.
	http01ForwardInstall func(hostID, panelBase string, domains []string) (cleanup func(), err error)
	// panelBaseURL resolves the panel's externally reachable base for one
	// request (scheme://host[:port]); the forward vhost proxies the CA's
	// challenge fetch there.
	panelBaseURL func(c *gin.Context) string
}

// PanelCertBinding describes how the panel security settings reference a
// certificate. CertID is the explicitly bound certificate id ("" when
// unbound) and Domain is the panel domain used for the SNI-fallback
// display. Active reports whether the panel actually serves that
// certificate right now: SSL enabled with a cert_center source. A stale
// SSLCertID left behind after switching to custom PEM (or after disabling
// SSL) must not keep blocking deletes of a certificate the panel no
// longer uses — the guard only fires for an active binding.
type PanelCertBinding struct {
	CertID string
	Domain string
	Active bool
}

// NewHandlers creates the certificate hub handlers. Both lookup deps may be
// nil (unit tests); the detail endpoint then simply omits those predicates.
func NewHandlers(hub *Hub, panelCertInfo func() PanelCertBinding, appDomains func() []AppDomainRef) *Handlers {
	return &Handlers{hub: hub, panelCertInfo: panelCertInfo, appDomains: appDomains}
}

// SetAppCertBindingClearer injects the force-delete hook that unreferences a
// certificate from every app domain binding (returns the affected app names).
func (h *Handlers) SetAppCertBindingClearer(fn func(certID string) []string) {
	h.clearAppCertBindings = fn
}

// SetAppCertBindingSwitcher injects the post-merge hook that migrates app
// domain bindings from merged source certificates to the newly issued multi-SAN
// certificate.
func (h *Handlers) SetAppCertBindingSwitcher(fn func(sourceIDs []string, newCert *Certificate) (apps []string, domains int)) {
	h.switchAppCertBindings = fn
}

// SetHTTP01Forward injects the serving-host ACME forward capability used by
// the issue endpoint when the request names the host terminating the domains'
// traffic (proxy_host_id, provided by the app binding flow): http-01 for an
// app-bound domain can only be answered through that host — its DNS never
// points at the panel. Either hook may be nil (feature disabled).
func (h *Handlers) SetHTTP01Forward(install func(hostID, panelBase string, domains []string) (cleanup func(), err error), panelBase func(c *gin.Context) string) {
	h.http01ForwardInstall = install
	h.panelBaseURL = panelBase
}

// forwardSpecForRequest builds the issuance's http-01 forward spec: an
// explicit proxy_host_id wins (the app binding flow knows its serving host);
// without one the domain→binding lookup factory serves already-bound domains
// (e.g. re-issuing from the cert center). nil when no serving host is known —
// http-01 then stays panel-local and its legacy reachability rules apply.
func (h *Handlers) forwardSpecForRequest(c *gin.Context, hostID string, domains []string, ch ChallengePreference) *HTTP01ForwardSpec {
	if ch != ChallengeAuto && ch != ChallengeHTTP01 {
		return nil
	}
	if hostID != "" {
		if h.http01ForwardInstall == nil || h.panelBaseURL == nil {
			return nil
		}
		base := strings.TrimSpace(h.panelBaseURL(c))
		if base == "" {
			return nil
		}
		return &HTTP01ForwardSpec{Install: func() (func(), error) {
			return h.http01ForwardInstall(hostID, base, domains)
		}}
	}
	return h.hub.forwardSpecForDomains(domains)
}

// Register mounts routes. Config reads are open to all roles (the UI shows
// integration state); config writes, issue/import/renew and delete are gated to
// roles allowed to change system state by the caller (writeRG).
func (h *Handlers) Register(readRG, writeRG *gin.RouterGroup) {
	readRG.GET("/certs/config", h.getConfig)
	readRG.GET("/certs/presets", h.listPresets)
	readRG.GET("/certs/accounts", h.listAccounts)
	readRG.GET("/certs/cover", h.getCertCover)
	readRG.GET("/certs/tasks", h.listTasks)
	readRG.GET("/certs/tasks/:taskID", h.getTask)
	readRG.GET("/certs", h.listCerts)
	readRG.GET("/certs/:id", h.getCert)
	readRG.GET("/certs/:id/detail", h.getCertDetail)
	readRG.GET("/certs/:id/download", h.downloadCert)
	readRG.GET("/certs/:id/log", h.getCertLog)
	readRG.GET("/certs/manual/:id", h.getManualOrder)

	writeRG.PUT("/certs/config", h.putConfig)
	writeRG.POST("/certs/accounts", h.createAccount)
	writeRG.PUT("/certs/accounts/:id", h.updateAccount)
	writeRG.POST("/certs/accounts/:id/key", h.revealAccountKey)
	writeRG.DELETE("/certs/accounts/:id", h.deleteAccount)
	writeRG.POST("/certs/issue", h.issueCert)
	writeRG.POST("/certs/merge", h.mergeCerts)
	writeRG.POST("/certs/manual/:id/confirm", h.confirmManualOrder)
	writeRG.DELETE("/certs/manual/:id", h.cancelManualOrder)
	writeRG.POST("/certs/import", h.importCert)
	writeRG.POST("/certs/:id/renew", h.renewCert)
	writeRG.POST("/certs/:id/reissue", h.reissueCert)
	writeRG.PUT("/certs/:id/remark", h.putCertRemark)
	writeRG.POST("/certs/:id/key", h.revealCertKey)
	writeRG.DELETE("/certs/:id", h.deleteCert)
}

func (h *Handlers) listPresets(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": Presets})
}

func (h *Handlers) listAccounts(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.hub.ListAccounts()})
}

type accountReq struct {
	Name         string `json:"name" binding:"required"`
	ProviderID   string `json:"provider_id"`
	DirectoryURL string `json:"directory_url" binding:"required"`
	Email        string `json:"email"` // optional for RFC 8555 CAs; required by GTS (see ValidateAccountContact)
	EABKeyID     string `json:"eab_key_id"`
	EABHMACKey   string `json:"eab_hmac_key"`
	IsDefault    bool   `json:"is_default"`
}

func (h *Handlers) createAccount(c *gin.Context) {
	var req accountReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请填写完整账户信息"})
		return
	}
	acc := &ACMEAccount{
		Name:         strings.TrimSpace(req.Name),
		ProviderID:   req.ProviderID,
		DirectoryURL: strings.TrimSpace(req.DirectoryURL),
		Email:        strings.TrimSpace(req.Email),
		EABKeyID:     NormalizeEABKeyID(req.EABKeyID),
		EABHMACKey:   NormalizeEABHMACKey(req.EABHMACKey),
		IsDefault:    req.IsDefault,
	}
	// 校验用规范化后的地址，与 PutAccount 落盘的官方地址保持一致：
	// 历史旧地址 dv.acme.pki.goog 本身也以 .pki.goog 结尾、同样命中规则，
	// 规范化不是为补判定缺口，而是避免校验与存储用两套地址。
	if err := ValidateAccountContact(NormalizeDirectoryURL(acc.DirectoryURL), acc.Email); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.hub.PutAccount(acc); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": acc.Redacted()})
}

func (h *Handlers) updateAccount(c *gin.Context) {
	id := c.Param("id")
	old, ok := h.hub.GetAccount(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	var req accountReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	old.Name = strings.TrimSpace(req.Name)
	old.ProviderID = req.ProviderID
	old.DirectoryURL = strings.TrimSpace(req.DirectoryURL)
	old.Email = strings.TrimSpace(req.Email)
	old.EABKeyID = NormalizeEABKeyID(req.EABKeyID)
	// Only overwrite HMAC key if a new one is supplied
	if req.EABHMACKey != "" && !strings.Contains(req.EABHMACKey, "••") {
		old.EABHMACKey = NormalizeEABHMACKey(req.EABHMACKey)
	}
	old.IsDefault = req.IsDefault
	if err := ValidateAccountContact(NormalizeDirectoryURL(old.DirectoryURL), old.Email); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.hub.PutAccount(old); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": old.Redacted()})
}

// revealAccountKey returns the stored EAB HMAC key in clear text for the
// account dialog's preview toggle. Every routine response masks it (see
// ACMEAccount.Redacted); this endpoint is the single explicit door, kept on
// the audited admin write group and recorded as cert_account_key_reveal /
// RiskHigh — the same convention as the certificate private key and the AI
// API key reveals. POST (not GET) because the shared audit middleware skips
// GET requests.
func (h *Handlers) revealAccountKey(c *gin.Context) {
	acc, ok := h.hub.GetAccount(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
		return
	}
	if strings.TrimSpace(acc.EABHMACKey) == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "该机构账户未配置 EAB HMAC Key"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"eab_hmac_key": acc.EABHMACKey}})
}

func (h *Handlers) deleteAccount(c *gin.Context) {
	if err := h.hub.DeleteAccount(c.Param("id")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handlers) getConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.hub.GetConfig()})
}

func (h *Handlers) putConfig(c *gin.Context) {
	var cfg Config
	if err := c.ShouldBindJSON(&cfg); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if cfg.Enabled {
		if strings.TrimSpace(cfg.BaseURL) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "启用时必须填写 dns-mng 服务地址"})
			return
		}
		if cfg.Username == "" || cfg.Password == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "启用时必须填写 dns-mng Basic Auth 账号密码"})
			return
		}
	}
	if err := h.hub.UpdateConfig(cfg); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": h.hub.GetConfig()})
}

func (h *Handlers) listCerts(c *gin.Context) {
	list := h.hub.ListView()
	if list == nil {
		list = []*CertView{}
	}
	c.JSON(http.StatusOK, gin.H{"data": list})
}

// getCertCover reports whether any stored certificate covers the given
// domain, so the app create page can pre-check coverage while the domain is
// being typed and the issuance flow can poll for completion. Matching goes
// through hub.FindByDomain — the exact rule the reverse-proxy binding
// applies — while `usable`/`reason` come from the same predicate the bind's
// automatic certificate resolution uses, so the pre-check and the eventual
// bind can never disagree. Read-only and login-accessible like the detail
// endpoint (exempt from operation audit per §7, same example as
// detail/download); PEM material never crosses this boundary (json:"-" on
// Certificate).
func (h *Handlers) getCertCover(c *gin.Context) {
	domain := strings.TrimSpace(strings.ToLower(c.Query("domain")))
	if !validCoverDomain(domain) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "域名格式非法（须为主机名，通配符域名请先到证书中心签发）"})
		return
	}
	crt, ok := h.hub.FindByDomain(domain)
	if !ok {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"covered": false}})
		return
	}
	view := &CertView{Certificate: crt, Source: h.hub.sourceOf(crt), AccountName: h.hub.accountNameOf(crt)}
	if usable, ok := h.hub.FindUsableByDomain(domain); ok {
		view = &CertView{Certificate: usable, Source: h.hub.sourceOf(usable), AccountName: h.hub.accountNameOf(usable)}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"covered": true, "usable": true, "cert": view}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"covered": true,
		"usable":  false,
		"reason":  CertUnusableReason(crt, time.Now()),
		"cert":    view,
	}})
}

// validCoverDomain mirrors the reverse-proxy domain rule (apps' strict
// RFC-1035-ish hostname shape) so the create-page probe only green-lights
// domains the proxy binding itself would accept. Wildcards are rejected here
// as there: app-bound domains are plain hostnames, wildcard material must
// be issued in the cert center first and selected explicitly.
func validCoverDomain(d string) bool {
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

func (h *Handlers) getCert(c *gin.Context) {
	crt, ok := h.hub.Get(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	crt.KeyPEM = "" // never expose the private key over REST
	c.JSON(http.StatusOK, gin.H{"data": crt})
}

// getCertDetail serves the enriched X.509 view (fingerprint, serial, key
// algorithm, chain length, used-by reverse lookup) for the detail dialog.
// Read-only and login-accessible like getCert; the chain PEM in the response
// is public certificate material only — the private key leaves the hub via
// the explicit revealCertKey endpoint (adminOnly, audited), never here.
func (h *Handlers) getCertDetail(c *gin.Context) {
	var certID, domain string
	if h.panelCertInfo != nil {
		binding := h.panelCertInfo()
		certID, domain = binding.CertID, binding.Domain
	}
	var apps []AppDomainRef
	if h.appDomains != nil {
		apps = h.appDomains()
	}
	d, ok := h.hub.Detail(c.Param("id"), certID, domain, apps)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": d})
}

// downloadCert serves the stored certificate chain as a "<domain>.crt"
// attachment. The download stays public-chain-only — the private key is not
// bundled with it (servers need the key placed separately, and a download
// must not hand over the site's identity in one file); key viewing goes
// through revealCertKey instead. Read-only and login-accessible like the
// detail endpoint; the browser navigates to it with the JWT in the query
// string (the standard download-auth path shared with audit export /
// backup / file downloads).
func (h *Handlers) downloadCert(c *gin.Context) {
	crt, ok := h.hub.Get(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	if strings.TrimSpace(crt.CertPEM) == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "证书材料缺失，无法下载"})
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", downloadFilename(crt)))
	c.Data(http.StatusOK, "application/x-pem-file", []byte(crt.CertPEM))
}

// downloadFilename builds a filesystem-safe "<primary-domain>.crt" name for
// the chain download: "*.example.com" maps to "_wildcard.example.com.crt",
// remaining filename-unsafe characters collapse to "_", and a certificate
// without domains falls back to its id.
func downloadFilename(c *Certificate) string {
	base := c.ID
	if len(c.Domains) > 0 {
		base = strings.TrimSpace(c.Domains[0])
	}
	if base == "" {
		base = c.ID
	}
	base = strings.ReplaceAll(base, "*", "_wildcard")
	base = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		}
		return '_'
	}, base)
	return base + ".crt"
}

func (h *Handlers) issueCert(c *gin.Context) {
	var req struct {
		Domains   []string `json:"domains"`
		AccountID string   `json:"account_id"`
		// Challenge pins the ACME challenge mechanism: "" (auto),
		// "http-01", "dns-01" or "dns-01-manual".
		Challenge string `json:"challenge"`
		// ProxyHostID names the host that terminates the domains' traffic
		// (app host for local mode / gateway host for gateway mode). With it,
		// an http-01 issuance installs a temporary ACME forward vhost on
		// that host: the CA's challenge fetch follows the domains' DNS
		// there, never to the panel — without the forward, http-01 can
		// never validate an app-bound domain (the binding paradox).
		ProxyHostID string `json:"proxy_host_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(req.Domains) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "至少需要一个域名或 IP"})
		return
	}
	ch := ChallengePreference(strings.TrimSpace(req.Challenge))
	if !ch.Valid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("未知的验证方式: %q", req.Challenge)})
		return
	}

	// Manual DNS-01 is a two-phase flow: create the order now and return the
	// TXT records for the administrator to provision; the UI then calls
	// confirmManualOrder after the records are in place.
	if ch == ChallengeDNS01Manual {
		order, err := h.hub.StartManualDNSOrder(req.Domains, req.AccountID)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": order})
		return
	}

	fwd := h.forwardSpecForRequest(c, strings.TrimSpace(req.ProxyHostID), req.Domains, ch)
	task, cert, err := h.hub.StartIssueTaskWithForward(req.Domains, req.AccountID, ch, fwd)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{
		"ok":      true,
		"task_id": task.ID,
		"cert_id": cert.ID,
		"data":    task,
		"message": "签发请求已受理，正在后台执行",
	})
}

func (h *Handlers) mergeCerts(c *gin.Context) {
	var req struct {
		SourceCertIDs []string `json:"source_cert_ids"`
		AccountID     string   `json:"account_id"`
		Challenge     string   `json:"challenge"`
		Remark        string   `json:"remark"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ch := ChallengePreference(strings.TrimSpace(req.Challenge))
	cleanIDs, mergedDomains, err := h.hub.PrepareMerge(req.SourceCertIDs, ch)
	if err != nil {
		if errors.Is(err, ErrCertificateBeingIssued) || errors.Is(err, ErrCertRenewing) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	sourceSet := make(map[string]bool, len(cleanIDs))
	for _, id := range cleanIDs {
		sourceSet[id] = true
	}
	var affectedApps []string
	if h.appDomains != nil {
		seenApp := make(map[string]bool)
		for _, ref := range h.appDomains() {
			if sourceSet[ref.CertID] && !seenApp[ref.Name] {
				seenApp[ref.Name] = true
				affectedApps = append(affectedApps, ref.Name)
			}
		}
	}
	var warnings []string
	if h.panelCertInfo != nil {
		if binding := h.panelCertInfo(); binding.Active && sourceSet[binding.CertID] {
			warnings = append(warnings, "所选证书中包含面板当前绑定的 SSL 证书，合并成功后不会自动改写面板配置；如需切换请前往「系统设置 → 面板域名与证书」手动更换")
		}
	}

	fwd := h.forwardSpecForRequest(c, "", mergedDomains, ch)
	onMerged := func(newCert *Certificate, logf func(stage, format string, args ...any)) {
		if h.switchAppCertBindings != nil {
			apps, count := h.switchAppCertBindings(cleanIDs, newCert)
			if count > 0 {
				logf("绑定迁移", "已将 %d 个应用（%s）的 %d 条域名绑定切换至新合并证书 %s", len(apps), strings.Join(apps, "、"), count, newCert.ID)
			} else {
				logf("绑定迁移", "没有需要迁移的应用域名绑定")
			}
		} else {
			// 没有接线时绑定不会自动切换：签发本身仍成功，但不能让运维以为
			// 关联应用已经用上新证书。
			logf("绑定迁移", "未接入应用绑定切换能力，关联应用仍指向源证书，请到各应用详情页手动重新绑定")
		}
		logf("绑定迁移", "源证书（%s）均已保留，确认无误后可在证书中心手动删除", strings.Join(cleanIDs, ", "))
	}

	task, crt, _, err := h.hub.StartMergeTaskWithForward(cleanIDs, req.AccountID, ch, req.Remark, fwd, onMerged)
	if err != nil {
		if errors.Is(err, ErrCertificateBeingIssued) || errors.Is(err, ErrCertRenewing) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	resp := gin.H{
		"ok":              true,
		"task_id":         task.ID,
		"cert_id":         crt.ID,
		"domains":         mergedDomains,
		"source_cert_ids": cleanIDs,
		"affected_apps":   affectedApps,
		"data":            task,
		"message":         "合并签发任务已受理，成功后将自动切换关联应用绑定，旧证书将保留",
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	// The middleware audit row only knows the route; a merge is a high-risk
	// action whose audit must name what was folded together. The override is
	// read by auditMutation after the handler returns.
	c.Set("audit_detail", fmt.Sprintf("合并签发多张证书：源 %s，合并后 %d 个域名", strings.Join(cleanIDs, "、"), len(mergedDomains)))
	c.JSON(http.StatusAccepted, resp)
}

func (h *Handlers) listTasks(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": h.hub.ListTasks()})
}

func (h *Handlers) getTask(c *gin.Context) {
	taskID := c.Param("taskID")
	task, ok := h.hub.GetTask(taskID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": task})
}

func (h *Handlers) getCertLog(c *gin.Context) {
	id := c.Param("id")
	if live, ok := h.hub.LiveLog(id); ok {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"id":         id,
			"running":    true,
			"status":     "running",
			"log":        live,
			"updated_at": time.Now(),
		}})
		return
	}

	resolveCertOutcome := func(crt *Certificate) (status string, running bool, errMsg string) {
		if crt == nil {
			return "", false, ""
		}
		if crt.Status == CertStatusPending || crt.Renewing {
			return "running", true, ""
		}
		if crt.Status == CertStatusFailed || crt.LastError != "" {
			return "failed", false, crt.LastError
		}
		return "success", false, ""
	}

	if logText, modTime, ok := h.hub.GetCertLog(id); ok {
		status, running, errMsg := "success", false, ""
		if crt, ok := h.hub.Get(id); ok {
			status, running, errMsg = resolveCertOutcome(crt)
		} else if validPendingID(id) {
			if order, oerr := h.hub.GetPendingOrder(id); oerr == nil {
				switch order.Status {
				case ManualOrderVerifying:
					status, running = "running", true
				case ManualOrderError:
					status, errMsg = "failed", order.Error
				case ManualOrderDone:
					status = "success"
				default:
					status = ""
				}
			}
		}
		payload := gin.H{
			"id":         id,
			"running":    running,
			"status":     status,
			"log":        logText,
			"updated_at": modTime,
		}
		if errMsg != "" {
			payload["error"] = errMsg
		}
		c.JSON(http.StatusOK, gin.H{"data": payload})
		return
	}

	crt, ok := h.hub.Get(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "证书日志不存在"})
		return
	}
	status, running, errMsg := resolveCertOutcome(crt)
	fallback := ""
	if crt.LastError != "" {
		fallback = fmt.Sprintf("[%s] [异常记录] %s", crt.CreatedAt.Format("2006-01-02 15:04:05"), crt.LastError)
	} else {
		fallback = fmt.Sprintf("[%s] [证书就绪] 证书已就绪，颁发者: %s，有效期: %s ~ %s",
			crt.CreatedAt.Format("2006-01-02 15:04:05"), crt.Issuer,
			crt.NotBefore.Format("2006-01-02 15:04:05"), crt.NotAfter.Format("2006-01-02 15:04:05"))
	}
	payload := gin.H{
		"id":         id,
		"running":    running,
		"status":     status,
		"log":        fallback,
		"updated_at": crt.CreatedAt,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	c.JSON(http.StatusOK, gin.H{"data": payload})
}

// getManualOrder returns the status and DNS records of a pending manual
// DNS-01 order.
func (h *Handlers) getManualOrder(c *gin.Context) {
	order, err := h.hub.GetPendingOrder(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": order})
}

// confirmManualOrder starts CA validation for a pending manual DNS-01 order.
// The administrator must have provisioned the TXT records first; validation
// runs async and the UI polls getManualOrder for progress.
func (h *Handlers) confirmManualOrder(c *gin.Context) {
	id := c.Param("id")
	if err := h.hub.StartConfirmManualDNSOrder(id); err != nil {
		switch {
		case errors.Is(err, ErrManualOrderNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, ErrManualOrderVerifying):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "message": "已通知 CA 开始验证，请稍后查询任务状态"})
}

// cancelManualOrder discards a pending manual DNS-01 order (awaiting_dns or
// error state). The CA-side order is simply left to expire; the administrator
// removes the provisioned TXT records at their DNS provider if desired.
func (h *Handlers) cancelManualOrder(c *gin.Context) {
	if err := h.hub.CancelManualDNSOrder(c.Param("id")); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": "已取消手动签发任务"})
}

func (h *Handlers) importCert(c *gin.Context) {
	var req struct {
		CertPEM string `json:"cert_pem"`
		KeyPEM  string `json:"key_pem"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	crt, err := h.hub.Import([]byte(req.CertPEM), []byte(req.KeyPEM))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	crt.KeyPEM = "" // never expose the private key over REST
	c.JSON(http.StatusOK, gin.H{"data": crt})
}

func (h *Handlers) renewCert(c *gin.Context) {
	id := c.Param("id")
	if err := h.hub.StartRenew(id); err != nil {
		switch {
		case errors.Is(err, ErrCertNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		case errors.Is(err, ErrCertificateBeingIssued), errors.Is(err, ErrCertRenewing):
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "message": "续期请求已受理，请稍后刷新列表"})
}

// reissueCert re-issues an existing certificate under a new configuration
// (ACME account, domains, challenge preference) — the "real edit" behind
// the cert list's 编辑 button. The new material lands back into the same
// record (same ID, same bindings); the old material keeps serving until
// it does, and a failed reissue leaves it in place.
//
//   - Manual DNS-01 is two-phase like a fresh issuance: the order is
//     created now and the TXT records are returned; the administrator
//     confirms via POST /certs/manual/:id/confirm, which stores into the
//     same record.
//   - Any other challenge starts a background task (202, like renew);
//     the record's Renewing flag tracks it and the log is readable under
//     the task id and the cert id alike.
//
// Guards: pending / renewing rows refuse (409) — an in-flight issuance
// would land after this one and silently undo it. Runs under the audited
// admin write group, risk high.
func (h *Handlers) reissueCert(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Domains   []string `json:"domains"`
		AccountID string   `json:"account_id"`
		Challenge string   `json:"challenge"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	cur, ok := h.hub.Get(id)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	if cur.Status == CertStatusPending {
		c.JSON(http.StatusConflict, gin.H{"error": "该证书正在签发中，请等待签发完成后再重新签发"})
		return
	}
	if cur.Renewing {
		c.JSON(http.StatusConflict, gin.H{"error": "该证书正在续期中，请等待续期完成后再重新签发"})
		return
	}
	if len(req.Domains) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "至少需要一个域名或 IP"})
		return
	}
	ch := ChallengePreference(strings.TrimSpace(req.Challenge))
	if !ch.Valid() {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("未知的验证方式: %q", req.Challenge)})
		return
	}
	if ch == ChallengeDNS01Manual {
		order, err := h.hub.StartManualReissueOrder(id, req.Domains, req.AccountID)
		if err != nil {
			if errors.Is(err, ErrCertificateBeingIssued) {
				c.JSON(http.StatusConflict, gin.H{"error": "该证书正在签发中，请等待签发完成后再重新签发"})
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "order": order, "message": "手动 DNS-01 订单已创建，请按指引添加 TXT 解析"})
		return
	}
	task, _, err := h.hub.StartReissueTaskWithForward(id, req.Domains, req.AccountID, ch, h.forwardSpecForRequest(c, "", req.Domains, ch))
	if err != nil {
		if errors.Is(err, ErrCertificateBeingIssued) {
			c.JSON(http.StatusConflict, gin.H{"error": "该证书正在签发中，请等待签发完成后再重新签发"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "task_id": task.ID, "cert_id": id, "message": "重新签发请求已受理，请稍后刷新列表"})
}

// deleteCert removes a certificate.
//
// Two guards protect certificates that are still in use:
//
//   - Panel binding: when the panel security settings actively serve this
//     certificate (panelCertInfo with Active set: SSL enabled, cert_center
//     mode), the delete is refused (409) and ?force=true does NOT override
//     it. The panel certificate can only be unbound from the panel
//     security settings; deleting it out from under a running panel would
//     make panelsec silently fall back to another certificate (or fail
//     outright once the hub is empty), so the operator must unbind it
//     there first. A stale SSLCertID left after switching to custom PEM
//     or disabling SSL is not an active binding and does not block the
//     delete.
//   - App domain bindings: when an app domain explicitly references the
//     certificate, the delete is refused (409) with the app names so the
//     operator rebinds those domains first; ?force=true clears the
//     references (the domains keep serving whatever cert is already on the
//     nginx host and fall back to deterministic best-match until rebound)
//     and deletes anyway.
func (h *Handlers) deleteCert(c *gin.Context) {
	id := c.Param("id")
	if h.panelCertInfo != nil {
		if binding := h.panelCertInfo(); binding.Active && binding.CertID != "" && binding.CertID == id {
			c.JSON(http.StatusConflict, gin.H{"error": "该证书正被面板证书绑定使用（系统设置 → 面板域名与证书）。请先解除面板证书绑定后再删除；force 参数不适用于面板绑定证书"})
			return
		}
	}
	if h.appDomains != nil {
		var names []string
		seen := make(map[string]bool)
		for _, ref := range h.appDomains() {
			if ref.CertID == id && !seen[ref.Name] {
				seen[ref.Name] = true
				names = append(names, ref.Name)
			}
		}
		if len(names) > 0 {
			force := c.Query("force") == "true" || c.Query("force") == "1"
			if !force {
				c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf(
					"证书已被以下应用绑定：%s。请先在应用详情-域名与反代中更换证书，或携带 force=true 强制删除（相关域名将回落为待重新绑定证书状态）",
					strings.Join(names, "、"))})
				return
			}
			if h.clearAppCertBindings != nil {
				_ = h.clearAppCertBindings(id)
			}
		}
	}
	// A pending row has a live issuance task. Deleting it now would only
	// look deleted: the task's storeResult recreates it as issued on
	// success. Refuse until the issuance reaches a terminal state.
	if crt, ok := h.hub.Get(id); ok && crt.Status == CertStatusPending {
		c.JSON(http.StatusConflict, gin.H{"error": "该证书正在签发中，删除后签发完成仍会重新出现。请等待签发完成（或失败）后再删除"})
		return
	}
	if err := h.hub.Delete(id); err != nil {
		if errors.Is(err, ErrCertificateBeingIssued) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// putCertRemark edits the admin remark of one certificate. Metadata only;
// runs under the audited admin write group like every other cert mutation.
func (h *Handlers) putCertRemark(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Remark string `json:"remark"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if _, ok := h.hub.Get(id); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	updated, err := h.hub.UpdateRemark(id, req.Remark)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	updated.CertPEM, updated.KeyPEM = "", "" // same material stripping as list/get
	c.JSON(http.StatusOK, gin.H{"data": updated})
}

// revealCertKey returns the stored private key in clear text for the detail
// dialog. Every routine response (list/get/detail/download) strips the key;
// this endpoint is the single explicit door, kept on the audited admin write
// group and recorded as cert_key_reveal / RiskHigh — the same convention as
// the AI API key reveal. POST (not GET) because the shared audit middleware
// skips GET requests.
func (h *Handlers) revealCertKey(c *gin.Context) {
	crt, ok := h.hub.Get(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "certificate not found"})
		return
	}
	if strings.TrimSpace(crt.KeyPEM) == "" {
		c.JSON(http.StatusNotFound, gin.H{"error": "私钥材料缺失，无法查看"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"key_pem": crt.KeyPEM}})
}
