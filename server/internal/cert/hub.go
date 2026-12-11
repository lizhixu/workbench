// Package cert implements the SSL certificate hub: it obtains and renews
// certificates via ACME (Let's Encrypt, ZeroSSL, Google Trust Services, SSL.com, LiteSSL),
// delegating the DNS-01 challenge to an external dns-mng instance (D:\codes\ai-api\dns-mng)
// through its HTTP API.
package cert

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Config is the dns-mng integration settings.
type Config struct {
	Enabled   bool      `json:"enabled"`
	BaseURL   string    `json:"base_url"`
	Username  string    `json:"username"`
	Password  string    `json:"password"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Certificate lifecycle status. Empty is treated as issued for records written
// before the field existed.
const (
	CertStatusPending = "pending" // 签发中：点击申请即建档的占位记录，等待 ACME 完成
	CertStatusIssued  = "issued"  // 已签发
	CertStatusFailed  = "failed"  // 签发失败
)

// ErrCertificateBeingIssued is returned by Hub.Delete when the target is a
// pending issuance placeholder. Refusing the delete is a temporary conflict
// (HTTP 409), not a missing record (HTTP 404); handlers map it with errors.Is.
var ErrCertificateBeingIssued = errors.New("certificate is being issued and cannot be deleted yet")

var (
	ErrCertNotFound   = errors.New("certificate not found")
	ErrCertRenewing   = errors.New("该证书正在续期中")
	ErrCertOrphanedIP = errors.New("面板已绑定域名，IP 证书不再适用；如不再需要可在证书中心删除该证书，或解绑面板域名后重新申请")
)

// Certificate is one issued certificate with its PEM material.
type Certificate struct {
	ID        string              `json:"id"`
	AccountID string              `json:"account_id,omitempty"` // ID of the ACMEAccount that issued this cert
	Challenge ChallengePreference `json:"challenge,omitempty"`  // preferred ACME challenge for issuance/renewal (auto/http-01/dns-01); manual DNS-01 is per-issuance only and is never stored
	Domains   []string            `json:"domains"`              // SANs, e.g. ["*.example.com", "example.com"]
	Status    string              `json:"status,omitempty"`     // pending | issued | failed；空值按 issued 兼容存量
	CertPEM   string              `json:"-"`
	KeyPEM    string              `json:"-"`
	NotBefore time.Time           `json:"not_before"`
	NotAfter  time.Time           `json:"not_after"`
	Issuer    string              `json:"issuer,omitempty"`
	AutoRenew bool                `json:"auto_renew"`
	CreatedAt time.Time           `json:"created_at"`
	Renewing  bool                `json:"renewing,omitempty"`
	LastError string              `json:"last_error,omitempty"`
	Remark    string              `json:"remark,omitempty"` // admin-managed note (≤200 runes), edited via PUT /certs/:id/remark
	LastLogAt time.Time           `json:"last_log_at,omitempty"`
}

// isIPIdentifiers reports whether the list is non-empty and every entry is a
// bare IP address.
func isIPIdentifiers(domains []string) bool {
	if len(domains) == 0 {
		return false
	}
	for _, d := range domains {
		if net.ParseIP(strings.TrimSpace(d)) == nil {
			return false
		}
	}
	return true
}

// IsIPOnly reports whether every SAN on the record is a bare IP address.
// IP certificates exist solely for the panel itself — app proxy domains and
// ACME issuance flows both require hostnames — so once the panel binds a
// domain (strict domain restriction then 403s direct IP access) an
// IP-only certificate has no possible consumer left and must stop renewing.
func (c *Certificate) IsIPOnly() bool { return isIPIdentifiers(c.Domains) }

// DefaultDirectoryURL is the Let's Encrypt production ACME directory.
const DefaultDirectoryURL = "https://acme-v02.api.letsencrypt.org/directory"

// MaxSANsPerCert caps the number of SANs on a single issued certificate
// (aligned with Let's Encrypt's 100-identifier hard limit).
const MaxSANsPerCert = 100

// MergeIdentifiers deduplicates and lowercases SAN identifiers across groups
// while preserving first-seen order. Empty entries are skipped.
func MergeIdentifiers(groups ...[]string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, g := range groups {
		for _, raw := range g {
			d := strings.ToLower(strings.TrimSpace(raw))
			if d == "" {
				continue
			}
			if _, ok := seen[d]; ok {
				continue
			}
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	return out
}

// Hub manages dns-mng settings, multiple ACME accounts, certificates and renewals.
type Hub struct {
	mu sync.RWMutex
	// acmeMu serializes the actual ACME network/order/challenge work across
	// issuance, renewal, and manual DNS-01 flows. Handler locks cannot protect
	// background goroutines, so this lock lives at the Hub execution boundary.
	acmeMu   sync.Mutex
	dir      string
	log      *slog.Logger
	cfg      Config
	accounts map[string]*ACMEAccount
	certs    map[string]*Certificate
	tasks    map[string]*IssueTask
	liveLogs sync.Map // id (string) -> *certLogger
	// onCertEvent is invoked on renewal and background issuance outcomes.
	onCertEvent func(CertNotifyEvent)
	// deletedCerts records ids removed through Delete. Issue/Import and the
	// manual flow call storeResult with a brand-new id, so a missing certs[id]
	// alone cannot distinguish "new certificate" from "deleted while a renewal
	// was in flight"; this tombstone lets a late storeResult discard (and clean
	// up) a result for a row the operator already deleted.
	deletedCerts map[string]struct{}
	// renewBeforeDays supplies the configured "days before expiry" for
	// automatic renewal (settings: certs.auto_renew_days). Nil means the
	// built-in default (30 days). Injected by the server entrypoint so the
	// cert package stays decoupled from the settings store.
	renewBeforeDays func() int
	// panelDomain supplies the currently bound panel domain (settings:
	// security.panel_domain, "" = panel reachable by IP). Injected by the
	// server entrypoint so the cert package stays decoupled from the
	// settings store, mirroring renewBeforeDays.
	panelDomain func() string
	// onRenewed, when set, is invoked after a certificate lands in the store
	// — new ACME issuance, renewal, manual DNS-01 confirmation and import
	// all funnel there. Injected by the wiring layer (router) so a re-issued
	// certificate is re-distributed to the nginx hosts serving bound app
	// domains; see SetOnRenewed for the execution contract.
	onRenewed func(*Certificate)
	// http01ForwardFactory resolves the serving-host ACME forward vhost for
	// background flows (renew / auto-renew): app-bound domains point their DNS
	// at the serving host, not at the panel, so http-01 can only be answered
	// through a temporary forward vhost on that host. Injected by the wiring
	// layer; nil keeps http-01 panel-local (legacy behavior).
	http01ForwardFactory HTTP01ForwardFactory
	// servingDomainsFilter prunes identifiers that no longer have a serving
	// host (no app binding and not the panel's own domain) before a renewal
	// re-issues, so a certificate stops covering names the operator removed.
	// Injected by the wiring layer; nil keeps the stored identifier list.
	servingDomainsFilter func([]string) []string
	// http01LocalUnusable reports whether the given identifiers are served by
	// an app host while the panel itself has no bound public domain — the
	// topology where a panel-local http-01 challenge can never be fetched by
	// the CA. Injected by the wiring layer, which knows both the app bindings
	// and the panel address; nil means "no opinion" (keep auto's http-01
	// preference).
	http01LocalUnusable func(domains []string) bool
}

// CertNotifyEvent summarizes a certificate renewal or background issuance outcome.
type CertNotifyEvent struct {
	Kind    string // "renew_ok" | "renew_failed" | "issue_ok" | "issue_failed"
	CertID  string
	Domains []string
	Error   string
}

// SetOnCertEvent registers a callback invoked asynchronously on renewal or
// background issuance completion/failure.
func (h *Hub) SetOnCertEvent(fn func(CertNotifyEvent)) {
	h.mu.Lock()
	h.onCertEvent = fn
	h.mu.Unlock()
}

func (h *Hub) emitCertEvent(ev CertNotifyEvent) {
	h.mu.RLock()
	fn := h.onCertEvent
	h.mu.RUnlock()
	if fn != nil {
		go fn(ev)
	}
}

// SetHTTP01LocalUnusable injects the predicate that tells auto mode when a
// panel-local http-01 challenge is unreachable for the given identifiers.
func (h *Hub) SetHTTP01LocalUnusable(fn func(domains []string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.http01LocalUnusable = fn
}

// SetHTTP01ForwardFactory injects the serving-host forward resolver used by
// renew / auto-renew (no request carries the serving host there). The
// handler-driven paths (issue with proxy_host_id, reissue) build their
// HTTP01ForwardSpec directly and never consult this factory. A nil factory
// disables background-forwarded http-01.
func (h *Hub) SetHTTP01ForwardFactory(fn HTTP01ForwardFactory) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.http01ForwardFactory = fn
}

// SetServingDomainsFilter injects the binding-based identifier filter applied
// before a renewal (manual or automatic) builds its ACME order: identifiers
// with no app binding and not equal to the panel's own domain are dropped, so
// a certificate stops covering names that were unbound or whose app was
// deleted. nil disables pruning.
func (h *Hub) SetServingDomainsFilter(fn func([]string) []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.servingDomainsFilter = fn
}

// forwardSpecForDomains resolves the background forward spec for one
// issuance's identifiers via the injected factory; nil when no factory is
// wired or no serving host / panel base is resolvable. Must never be called
// while holding h.mu (the factory reads the stores injected at wiring time
// and may itself take locks).
func (h *Hub) forwardSpecForDomains(domains []string) *HTTP01ForwardSpec {
	h.mu.RLock()
	fn := h.http01ForwardFactory
	h.mu.RUnlock()
	if fn == nil {
		return nil
	}
	install, ok := fn(domains)
	if !ok || install == nil {
		return nil
	}
	return &HTTP01ForwardSpec{Install: install}
}

// SetRenewBeforeDaysProvider injects the auto-renew lead-time source.
// A nil provider restores the built-in default.
func (h *Hub) SetRenewBeforeDaysProvider(fn func() int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.renewBeforeDays = fn
}

// SetPanelDomainProvider injects the bound panel-domain source. A nil
// provider (or an empty domain) keeps IP-only certificates renewable.
func (h *Hub) SetPanelDomainProvider(fn func() string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.panelDomain = fn
}

// panelDomainOrDefault must never be called while holding h.mu — it takes
// the same lock to snapshot the provider.
func (h *Hub) panelDomainOrDefault() string {
	h.mu.RLock()
	fn := h.panelDomain
	h.mu.RUnlock()
	if fn == nil {
		return ""
	}
	return strings.TrimSpace(fn())
}

// SetOnRenewed injects the post-store callback fired whenever a certificate
// is stored (renewal, fresh issuance covering already-bound domains, manual
// DNS-01 confirmation, import). The callback runs on its own goroutine with
// a PEM-carrying copy; it must never be required for correctness of the
// issuance flow itself — panics are recovered and logged, a slow callback
// cannot block Issue/Renew/Import (which may run inside synchronous HTTP
// handlers such as the proxy bind's auto-issue fallback). A nil callback
// disables the hook.
func (h *Hub) SetOnRenewed(fn func(*Certificate)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onRenewed = fn
}

// notifyRenewed hands the freshly stored certificate (PEMs included) to the
// onRenewed hook. Best-effort by design: no callback, a missing certificate
// or a panicking hook are all tolerated silently.
func (h *Hub) notifyRenewed(id string) {
	if ll, ok := h.liveLogs.Load(id); ok {
		if clog, ok2 := ll.(*certLogger); ok2 {
			clog.Logf("反代回推", "已触发应用反代 Nginx 证书分发与热重载通知 (cert=%s)", id)
		}
	}
	h.mu.RLock()
	fn := h.onRenewed
	h.mu.RUnlock()
	if fn == nil {
		return
	}
	c, ok := h.Get(id)
	if !ok {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				h.log.Warn("证书回推回调 panic，已忽略", "cert", id, "panic", r)
			}
		}()
		fn(c)
	}()
}

func (h *Hub) renewBeforeDaysOrDefault() int {
	h.mu.RLock()
	fn := h.renewBeforeDays
	h.mu.RUnlock()
	if fn == nil {
		return defaultRenewBeforeDays
	}
	if d := fn(); d >= 1 && d <= 90 {
		return d
	}
	return defaultRenewBeforeDays
}

// NewHub loads or initializes the hub under dataDir.
func NewHub(dataDir string, log *slog.Logger) (*Hub, error) {
	if log == nil {
		log = slog.Default()
	}
	h := &Hub{
		dir:      filepath.Join(dataDir, "certs"),
		log:      log,
		accounts: make(map[string]*ACMEAccount),
		certs:    make(map[string]*Certificate),
		tasks:    make(map[string]*IssueTask),
	}
	h.deletedCerts = make(map[string]struct{})
	if err := os.MkdirAll(h.dir, 0700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(h.logsDir(), 0700); err != nil {
		return nil, err
	}
	if err := h.loadConfig(); err != nil {
		return nil, err
	}
	if err := h.loadAccounts(); err != nil {
		return nil, err
	}
	if err := h.loadCerts(); err != nil {
		return nil, err
	}
	if err := h.loadTasks(); err != nil {
		return nil, err
	}
	// A restart must not leave manual DNS-01 orders stuck in "verifying":
	// flip them back to a retryable error so the administrator can confirm
	// again (or cancel) instead of staring at a dead task.
	h.recoverInterruptedPending()
	return h, nil
}

func (h *Hub) configPath() string        { return filepath.Join(h.dir, "hub.json") }
func (h *Hub) accountsPath() string      { return filepath.Join(h.dir, "accounts.json") }
func (h *Hub) certIndexPath() string     { return filepath.Join(h.dir, "index.json") }
func (h *Hub) certFile(id string) string { return filepath.Join(h.dir, id+".crt") }
func (h *Hub) keyFile(id string) string  { return filepath.Join(h.dir, id+".key") }

func (h *Hub) loadConfig() error {
	b, err := os.ReadFile(h.configPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read cert hub config: %w", err)
	}
	return unmarshalJSON(b, &h.cfg)
}

func (h *Hub) saveConfigLocked() error {
	b, err := marshalJSON(h.cfg)
	if err != nil {
		return err
	}
	tmp := h.configPath() + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, h.configPath())
}

// GetConfig returns a copy of the dns-mng integration settings.
func (h *Hub) GetConfig() Config {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cfg
}

// UpdateConfig replaces the settings and persists them.
func (h *Hub) UpdateConfig(cfg Config) error {
	cfg.UpdatedAt = time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cfg = cfg
	return h.saveConfigLocked()
}

// ---- ACME Accounts Storage ----

func (h *Hub) loadAccounts() error {
	b, err := os.ReadFile(h.accountsPath())
	if err != nil {
		if os.IsNotExist(err) {
			// Auto-seed default Let's Encrypt account
			def := &ACMEAccount{
				ID:           "acc_letsencrypt",
				Name:         "Let's Encrypt (默认)",
				ProviderID:   "letsencrypt",
				DirectoryURL: DefaultDirectoryURL,
				Email:        "",
				IsDefault:    true,
				CreatedAt:    time.Now(),
			}
			h.accounts[def.ID] = def
			_ = h.saveAccountsLocked()
			return nil
		}
		return fmt.Errorf("read acme accounts: %w", err)
	}
	var list []*ACMEAccount
	if err := unmarshalJSON(b, &list); err != nil {
		h.log.Warn("acme accounts corrupted, starting fresh", "err", err)
		return nil
	}
	for _, acc := range list {
		h.accounts[acc.ID] = acc
	}
	if len(h.accounts) == 0 {
		def := &ACMEAccount{
			ID:           "acc_letsencrypt",
			Name:         "Let's Encrypt (默认)",
			ProviderID:   "letsencrypt",
			DirectoryURL: DefaultDirectoryURL,
			Email:        "",
			IsDefault:    true,
			CreatedAt:    time.Now(),
		}
		h.accounts[def.ID] = def
		_ = h.saveAccountsLocked()
	}
	// Migrate legacy placeholder emails: earlier versions seeded
	// admin@watchman.local (and the UI prefilled admin@example.com);
	// neither has a valid public suffix, so Let's Encrypt rejects them
	// with invalidContact. Empty means "omit contact", which RFC 8555 allows.
	//
	// Also migrate obsolete ACME directory URLs (see legacyDirectoryURLs):
	// an account saved against a non-existent endpoint keeps failing TLS
	// verification until the stored URL is corrected.
	migrated := false
	for _, acc := range h.accounts {
		if acc.Email == "admin@watchman.local" || acc.Email == "admin@example.com" {
			acc.Email = ""
			migrated = true
		}
		if fixed := NormalizeDirectoryURL(acc.DirectoryURL); fixed != acc.DirectoryURL {
			acc.DirectoryURL = fixed
			migrated = true
		}
	}
	if migrated {
		_ = h.saveAccountsLocked()
	}
	return nil
}

func (h *Hub) saveAccountsLocked() error {
	list := make([]*ACMEAccount, 0, len(h.accounts))
	for _, acc := range h.accounts {
		list = append(list, acc)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	b, err := marshalJSON(list)
	if err != nil {
		return err
	}
	tmp := h.accountsPath() + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, h.accountsPath())
}

// ListAccounts returns all configured ACME accounts (redacted HMAC keys).
func (h *Hub) ListAccounts() []*ACMEAccount {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]*ACMEAccount, 0, len(h.accounts))
	for _, a := range h.accounts {
		out = append(out, a.Redacted())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// GetAccount returns one account with full credentials for server-side signing.
func (h *Hub) GetAccount(id string) (*ACMEAccount, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	a, ok := h.accounts[id]
	if !ok {
		return nil, false
	}
	cp := *a
	return &cp, true
}

// PutAccount creates or replaces an ACME account.
func (h *Hub) PutAccount(acc *ACMEAccount) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if acc.ID == "" {
		acc.ID = "acc_" + randomHex(6)
	}
	if acc.CreatedAt.IsZero() {
		acc.CreatedAt = time.Now()
	}
	// Never persist an obsolete directory endpoint (see legacyDirectoryURLs):
	// the UI prefilled one in older builds and clients may still send it.
	acc.DirectoryURL = NormalizeDirectoryURL(acc.DirectoryURL)
	// A cached account URL is tied to the CA that issued it; switching the
	// account to another directory must not make the client reuse the old kid.
	if prev, ok := h.accounts[acc.ID]; ok && NormalizeDirectoryURL(prev.DirectoryURL) != acc.DirectoryURL {
		_ = os.Remove(h.acmeAccountURLPath(acc.ID))
	}
	// If set as default, clear previous defaults
	if acc.IsDefault {
		for _, a := range h.accounts {
			a.IsDefault = false
		}
	}
	h.accounts[acc.ID] = acc
	return h.saveAccountsLocked()
}

// DeleteAccount deletes an ACME account.
func (h *Hub) DeleteAccount(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.accounts[id]; !ok {
		return fmt.Errorf("account %s not found", id)
	}
	delete(h.accounts, id)
	_ = os.Remove(filepath.Join(h.dir, "acme-account-"+id+".key"))
	_ = os.Remove(h.acmeAccountURLPath(id))
	return h.saveAccountsLocked()
}

// hasIPIdentifier reports whether any identifier is an IP literal.
func hasIPIdentifier(identifiers []string) bool {
	for _, d := range identifiers {
		if identifierType(d) == "ip" {
			return true
		}
	}
	return false
}

// resolveAccountForIdentifiers picks the ACME account for an order. An explicit
// accountID is honoured as-is. Without one the default account is used, except
// that an IP order never lands on Google Trust Services: GTS only issues IP
// certificates for the requester's own RIR address blocks, so a regular public
// IP request would always be rejected. In that case the best non-GTS account
// (production Let's Encrypt, then ZeroSSL, then any other) is used and a note
// describing the switch is returned for the issuance log.
func (h *Hub) resolveAccountForIdentifiers(accountID string, identifiers []string) (*ACMEAccount, string, error) {
	if accountID != "" {
		got, ok := h.GetAccount(accountID)
		if !ok {
			return nil, "", fmt.Errorf("ACME 机构账户 %s 不存在", accountID)
		}
		return got, "", nil
	}
	def, err := h.GetDefaultAccount()
	if err != nil {
		return nil, "", err
	}
	if !hasIPIdentifier(identifiers) || !IsGoogleTrustServices(def.DirectoryURL) {
		return def, "", nil
	}
	h.mu.RLock()
	cands := make([]*ACMEAccount, 0, len(h.accounts))
	for _, a := range h.accounts {
		if !IsGoogleTrustServices(a.DirectoryURL) {
			cp := *a
			cands = append(cands, &cp)
		}
	}
	h.mu.RUnlock()
	sort.Slice(cands, func(i, j int) bool { return cands[i].CreatedAt.Before(cands[j].CreatedAt) })
	lower := func(a *ACMEAccount) string { return strings.ToLower(a.DirectoryURL) }
	pick := func(match func(a *ACMEAccount) bool) *ACMEAccount {
		for _, a := range cands {
			if match(a) {
				return a
			}
		}
		return nil
	}
	alt := pick(func(a *ACMEAccount) bool {
		return a.ProviderID == "letsencrypt" || strings.Contains(lower(a), "acme-v02.api.letsencrypt.org")
	})
	if alt == nil {
		alt = pick(func(a *ACMEAccount) bool {
			return a.ProviderID == "zerossl" || strings.Contains(lower(a), "zerossl.com")
		})
	}
	if alt == nil {
		alt = pick(func(a *ACMEAccount) bool {
			return !strings.Contains(lower(a), "staging") && !strings.Contains(lower(a), "test-api")
		})
	}
	if alt == nil && len(cands) > 0 {
		alt = cands[0]
	}
	if alt == nil {
		return nil, "", fmt.Errorf("当前默认 ACME 账户 %q 为 Google Trust Services（GTS 仅支持自有 RIR IP 段，不支持普通公网 IP 免费证书），请先在「证书中心 → ACME 账户」添加 Let's Encrypt 账户后再申请 IP 证书", def.Name)
	}
	return alt, fmt.Sprintf("默认 ACME 账户 %q (Google Trust Services) 不支持普通公网 IP 证书，已自动切换至 %q", def.Name, alt.Name), nil
}

// GetDefaultAccount returns the default ACME account or the first available.
func (h *Hub) GetDefaultAccount() (*ACMEAccount, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, a := range h.accounts {
		if a.IsDefault {
			cp := *a
			return &cp, nil
		}
	}
	for _, a := range h.accounts {
		cp := *a
		return &cp, nil
	}
	return nil, fmt.Errorf("no ACME accounts configured")
}

// ---- Certificates Storage ----

func (h *Hub) loadCerts() error {
	b, err := os.ReadFile(h.certIndexPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read cert index: %w", err)
	}
	var list []*Certificate
	if err := unmarshalJSON(b, &list); err != nil {
		h.log.Warn("cert index corrupted, starting empty", "err", err)
		return nil
	}
	needSave := false
	for _, c := range list {
		// 重启对账：残留的「签发中」占位记录不可能还在推进（签发协程已随
		// 进程消失），置为失败，避免前端永远显示签发中。与 loadTasks 把
		// running 任务对账为 failed 同一语义。
		if c.Status == CertStatusPending {
			c.Status = CertStatusFailed
			c.LastError = "服务重启，签发中断"
			needSave = true
		}
		// 只有已签发（含存量空状态）的记录才期望磁盘上有证书与私钥材料；
		// pending/failed 占位记录本来就没有材料，绝不能覆盖它们真实的 LastError。
		if c.Status != CertStatusFailed {
			certB, errCert := os.ReadFile(h.certFile(c.ID))
			keyB, errKey := os.ReadFile(h.keyFile(c.ID))
			if errCert == nil && errKey == nil {
				c.CertPEM = string(certB)
				c.KeyPEM = string(keyB)
			} else {
				c.LastError = "certificate material missing on disk"
			}
		}
		// Renewing 是内存中的「某个协程正在推进」标记，进程重启后持有它的
		// 协程已消失。不复位会让这张证书被续期循环永久跳过、手动续期/重新
		// 签发一直 409「正在续期中」，直到证书自然过期再无人能救。
		if c.Renewing {
			c.Renewing = false
			needSave = true
		}
		h.certs[c.ID] = c
	}
	if needSave {
		if err := h.saveCertsLocked(); err != nil {
			h.log.Warn("persist interrupted cert state failed", "err", err)
		}
	}
	return nil
}

func (h *Hub) saveCertsLocked() error {
	list := make([]*Certificate, 0, len(h.certs))
	for _, c := range h.certs {
		cp := *c
		cp.CertPEM, cp.KeyPEM = "", ""
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	b, err := marshalJSON(list)
	if err != nil {
		return err
	}
	tmp := h.certIndexPath() + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, h.certIndexPath())
}

// List returns all certificates.
func (h *Hub) List() []*Certificate {
	h.mu.RLock()
	defer h.mu.RUnlock()
	list := make([]*Certificate, 0, len(h.certs))
	for _, c := range h.certs {
		cp := *c
		cp.CertPEM, cp.KeyPEM = "", ""
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return list
}

// Get returns one certificate including PEM material.
func (h *Hub) Get(id string) (*Certificate, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.certs[id]
	if !ok {
		return nil, false
	}
	cp := *c
	return &cp, true
}

// FindByDomain returns the best certificate covering domain. With several
// certificates covering the same name (multiple CA vendors, wildcard plus
// exact) the pick must be deterministic — cover probe, panel SNI fallback and
// legacy binding resolution all share this function, and a map-iteration
// order would let two calls disagree. Ranking: exact SAN beats wildcard;
// among wildcards more labels win; then the longest remaining validity;
// finally the certificate ID keeps the order stable across restarts.
func (h *Hub) FindByDomain(domain string) (*Certificate, bool) {
	return h.findByDomain(domain, false)
}

// FindUsableByDomain is FindByDomain restricted to certificates that can
// actually serve traffic right now: private key present and validity window
// covering now. The reverse-proxy bind resolves its automatic certificate
// through this function, so a renewal-in-progress or expired record can never
// be materialized into an app binding while a sibling covering certificate is
// still good.
func (h *Hub) FindUsableByDomain(domain string) (*Certificate, bool) {
	return h.findByDomain(domain, true)
}

// CertUnusableReason explains why a covering certificate cannot serve now;
// empty means usable.
func CertUnusableReason(c *Certificate, now time.Time) string {
	if !now.Before(c.NotAfter) {
		return "证书已过期"
	}
	if now.Before(c.NotBefore) {
		return "证书尚未生效"
	}
	if c.KeyPEM == "" {
		return "证书缺少私钥材料"
	}
	return ""
}

func (h *Hub) findByDomain(domain string, usableOnly bool) (*Certificate, bool) {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	now := time.Now()
	h.mu.RLock()
	defer h.mu.RUnlock()
	var best *Certificate
	bestRank := certMatchRank{}
	for _, c := range h.certs {
		// 占位/失败的证书记录不参与域名匹配：它们没有可用材料，绝不能在
		// cover 探测、used-by 反查或 SNI 回退中遮蔽同域名的真实证书。
		if c.Status == CertStatusPending || c.Status == CertStatusFailed {
			continue
		}
		if usableOnly && CertUnusableReason(c, now) != "" {
			continue
		}
		// A certificate's rank is governed by its best covering SAN, not the
		// first one found (a cert may carry both `*.example.com` and an exact
		// entry for the very domain being resolved).
		found := false
		certBest := certMatchRank{}
		for _, san := range c.Domains {
			if !DomainCovers(san, domain) {
				continue
			}
			if r := rankCertMatch(san, c); !found || r.betterThan(certBest) {
				found, certBest = true, r
			}
		}
		if found && (best == nil || certBest.betterThan(bestRank)) {
			best, bestRank = c, certBest
		}
	}
	if best == nil {
		return nil, false
	}
	cp := *best
	return &cp, true
}

// certMatchRank scores how well one SAN entry covers a domain: exact matches
// outrank wildcards, and deeper wildcards (more labels) outrank shallower
// ones (`*.a.example.com` > `*.example.com`).
type certMatchRank struct {
	exact    bool
	labels   int
	notAfter time.Time
	id       string
}

func rankCertMatch(san string, c *Certificate) certMatchRank {
	exact := !strings.HasPrefix(san, "*.")
	labels := strings.Count(san, ".")
	if !exact {
		labels = strings.Count(strings.TrimPrefix(san, "*."), ".")
	}
	return certMatchRank{exact: exact, labels: labels, notAfter: c.NotAfter, id: c.ID}
}

func (r certMatchRank) betterThan(o certMatchRank) bool {
	if r.exact != o.exact {
		return r.exact
	}
	if r.labels != o.labels {
		return r.labels > o.labels
	}
	if !r.notAfter.Equal(o.notAfter) {
		return r.notAfter.After(o.notAfter)
	}
	return r.id > o.id
}

// Delete removes one certificate from the hub.
func (h *Hub) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.certs[id]
	if !ok {
		return fmt.Errorf("certificate %s not found", id)
	}
	// Backstop for the handler's pending guard: a pending row has a live
	// issuance task whose storeResult would resurrect it on success.
	if c.Status == CertStatusPending {
		return fmt.Errorf("%w: %s", ErrCertificateBeingIssued, id)
	}
	delete(h.certs, id)
	// Mark the id as terminally deleted so a late storeResult (e.g. a renewal
	// that was in flight when the operator deleted this issued certificate)
	// discards its result instead of resurrecting the row.
	h.deletedCerts[id] = struct{}{}
	_ = os.Remove(h.certFile(id))
	_ = os.Remove(h.keyFile(id))
	_ = os.Remove(h.certLogFile(id))
	return h.saveCertsLocked()
}

// maxRemarkRunes caps the admin-managed certificate note.
const maxRemarkRunes = 200

// UpdateRemark edits the admin-managed note of one certificate. The remark is
// metadata only — it never affects issuance, renewal or serving.
func (h *Hub) UpdateRemark(id, remark string) (*Certificate, error) {
	remark = strings.TrimSpace(remark)
	if utf8.RuneCountInString(remark) > maxRemarkRunes {
		return nil, fmt.Errorf("备注最长 %d 字", maxRemarkRunes)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.certs[id]
	if !ok {
		return nil, fmt.Errorf("certificate %s not found", id)
	}
	c.Remark = remark
	if err := h.saveCertsLocked(); err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}

// effectiveChallenge returns the challenge mechanism a renewal should
// use: the preference stored on the record, falling back to auto when
// unset, invalid, or manual (manual TXT provisioning cannot run
// unattended in the renewal loop).
func (c *Certificate) effectiveChallenge() ChallengePreference {
	if c == nil {
		return ChallengeAuto
	}
	switch c.Challenge {
	case ChallengeAuto, ChallengeHTTP01, ChallengeDNS01:
		return c.Challenge
	default:
		return ChallengeAuto
	}
}

func (h *Hub) storeResult(id string, accountID string, domains []string, certPEM, keyPEM []byte, notBefore, notAfter time.Time, issuer string, autoRenew bool) error {
	h.mu.RLock()
	_, exists := h.certs[id]
	_, deleted := h.deletedCerts[id]
	h.mu.RUnlock()
	if !exists && deleted {
		return fmt.Errorf("证书 %s 已被删除，丢弃本次签发结果", id)
	}

	nonce := fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	certTmp := h.certFile(id) + nonce
	keyTmp := h.keyFile(id) + nonce
	cleanupTmp := func() {
		_ = os.Remove(certTmp)
		_ = os.Remove(keyTmp)
	}
	if err := os.WriteFile(certTmp, certPEM, 0600); err != nil {
		cleanupTmp()
		return err
	}
	if err := os.WriteFile(keyTmp, keyPEM, 0600); err != nil {
		cleanupTmp()
		return err
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	// Only a still-registered record may be rebuilt. If the operator deleted
	// this id while an issuance/renewal was in flight, storeResult must not
	// resurrect the row, and must not leave the PEM files it just wrote as
	// orphans. Brand-new ids from Issue/Import/manual/test injection are
	// absent from certs but also absent from deletedCerts, so they still
	// create a fresh record as before.
	if _, exists := h.certs[id]; !exists {
		if _, deleted := h.deletedCerts[id]; deleted {
			cleanupTmp()
			return fmt.Errorf("证书 %s 已被删除，丢弃本次签发结果", id)
		}
	}
	if err := os.Rename(certTmp, h.certFile(id)); err != nil {
		cleanupTmp()
		return err
	}
	if err := os.Rename(keyTmp, h.keyFile(id)); err != nil {
		_ = os.Remove(keyTmp)
		return err
	}
	// A renewal rebuilds the record in place (same ID); the admin-managed
	// remark and the stored challenge preference predate it and must
	// survive the re-issue.
	var remark string
	var challenge ChallengePreference
	if prev, ok := h.certs[id]; ok {
		remark = prev.Remark
		challenge = prev.Challenge
	}
	h.certs[id] = &Certificate{
		ID:        id,
		AccountID: accountID,
		Challenge: challenge,
		Domains:   domains,
		Status:    CertStatusIssued,
		CertPEM:   string(certPEM),
		KeyPEM:    string(keyPEM),
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Issuer:    issuer,
		AutoRenew: autoRenew,
		CreatedAt: time.Now(),
		Remark:    remark,
		LastLogAt: time.Now(),
	}
	return h.saveCertsLocked()
}

// StoreCertForTest injects a certificate directly into the hub storage.
// Used by tests across packages (e.g. apps proxy tests).
func (h *Hub) StoreCertForTest(id string, domains []string, certPEM, keyPEM string) error {
	return h.storeResult(id, "", domains, []byte(certPEM), []byte(keyPEM), time.Now(), time.Now().Add(90*24*time.Hour), "test", false)
}

// StoreACMECertForTest injects an auto-renewable ACME certificate into hub storage.
func (h *Hub) StoreACMECertForTest(id, accountID string, domains []string, certPEM, keyPEM string) error {
	return h.storeResult(id, accountID, domains, []byte(certPEM), []byte(keyPEM), time.Now(), time.Now().Add(90*24*time.Hour), "test", true)
}

func (h *Hub) markError(id, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.certs[id]; ok {
		c.LastError = msg
		c.Renewing = false
		_ = h.saveCertsLocked()
	}
}

// createPendingCert registers the placeholder certificate record the moment an
// issuance is accepted, so the UI shows a「签发中」row immediately instead of
// only after the ACME flow succeeds. The record carries no key material and a
// zero validity window, so it is never usable for serving traffic; the issuing
// goroutine later fills it in place (storeResult) or marks it failed.
func (h *Hub) createPendingCert(id, accountID string, domains []string, ch ChallengePreference) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Manual DNS-01 is per-issuance only and can never run unattended;
	// never persist it as the record's challenge preference.
	if ch == ChallengeDNS01Manual {
		ch = ChallengeAuto
	}
	h.certs[id] = &Certificate{
		ID:        id,
		AccountID: accountID,
		Challenge: ch,
		Domains:   append([]string(nil), domains...),
		Status:    CertStatusPending,
		AutoRenew: true,
		CreatedAt: time.Now(),
	}
	return h.saveCertsLocked()
}

// markIssueFailed flips a pending placeholder to failed, recording the cause so
// the row shows「签发失败」with an inspectable log. Best-effort persistence.
func (h *Hub) markIssueFailed(id, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Only a pending placeholder may become failed. A late failure callback
	// must never downgrade a record that already reached CertStatusIssued
	// (an empty status is a legacy issued record, not a placeholder).
	if c, ok := h.certs[id]; ok && c.Status == CertStatusPending {
		c.Status = CertStatusFailed
		c.LastError = msg
		c.Renewing = false
		_ = h.saveCertsLocked()
	}
}

// issueACME runs the ACME flow using the specified account. Challenge
// validation is compatible across mechanisms: plain DNS names prefer HTTP-01
// (temporary :80 listener, no external dependency) and fall back to DNS-01
// via dns-mng when HTTP-01 is unavailable or fails; wildcards require
// DNS-01; IP identifiers (RFC 8738) require HTTP-01. An explicit non-auto
// challenge preference restricts the flow to that mechanism.
func (h *Hub) issueACME(acc *ACMEAccount, identifiers []string, ch ChallengePreference, clog *certLogger, fwd *HTTP01ForwardSpec) (certPEM, keyPEM []byte, notBefore, notAfter time.Time, issuer string, err error) {
	if clog != nil {
		clog.Logf("准备账户", "使用 ACME 账户 %q (%s), 目标标识符: %s", acc.Name, acc.Email, strings.Join(identifiers, ", "))
		prefLabel := ch.Label()
		if !ch.Valid() {
			prefLabel = fmt.Sprintf("未知(%q)", string(ch))
		}
		clog.Logf("挑战选择", "首选验证机制: %s", prefLabel)
		if fwd != nil {
			clog.Logf("挑战选择", "HTTP-01 将经域名服务主机（反代 Nginx）转发回控制端验证，签发期间临时下发转发 vhost")
		}
	}
	if !ch.Valid() {
		if clog != nil {
			clog.Warnf("挑战选择", "未知的验证方式: %q", string(ch))
		}
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("未知的验证方式: %q", string(ch))
	}
	if ch == ChallengeDNS01Manual {
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("DNS-01 手动验证需分两步完成（先获取解析记录，管理员添加解析后再确认），请使用 StartManualDNSOrder/ConfirmManualDNSOrder")
	}
	// RFC 8555 §8.4: a wildcard authorization only offers dns-01. Detect it up
	// front so the operator gets an actionable message instead of a mid-flow
	// "no usable challenge" after the order has already been created.
	wildcard, hasWildcard := firstWildcard(identifiers)
	if hasWildcard && ch == ChallengeHTTP01 {
		msg := fmt.Sprintf("泛域名 %q 只能使用 DNS-01 验证（CA 不会为 *. 前缀下发 http-01 挑战），请把验证方式改为「自动」或「DNS-01」，不能选择 HTTP-01", wildcard)
		if clog != nil {
			clog.Warn("挑战选择", msg)
		}
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("%s", msg)
	}
	solvers := h.buildSolvers(fwd != nil)
	defer solvers.stop()
	solvers, err = solvers.applyPreference(ch)
	if err != nil {
		if clog != nil {
			clog.Warnf("挑战选择", "挑战求解器筛选失败: %v", err)
		}
		return nil, nil, time.Time{}, time.Time{}, "", err
	}
	// Auto prefers http-01, but that is only workable when the CA's fetch
	// reaches this panel: either the domains resolve to the panel itself, or a
	// serving-host forward vhost proxies the challenge back (fwd != nil).
	// For app-bound domains with no panel domain bound, the order would sit
	// pending until the 10-minute authorization poll times out and then fall
	// back to dns-01 anyway — so pick dns-01 up front when it is available.
	if ch == ChallengeAuto && fwd == nil && solvers.http != nil && solvers.dns != nil &&
		h.http01LocalUnusable != nil && h.http01LocalUnusable(identifiers) {
		solvers.http = nil
		if clog != nil {
			clog.Logf("挑战选择", "域名由应用主机承载且面板未绑定对外域名，HTTP-01 无法回传验证，自动改用 DNS-01")
		}
	}
	if hasWildcard && solvers.dns == nil {
		msg := fmt.Sprintf("泛域名 %q 必须使用 DNS-01 验证，但当前没有可用的 DNS-01 求解器：请在证书中心配置并启用 dns-mng，或改用「DNS-01（手动解析）」手工添加 TXT 记录", wildcard)
		if clog != nil {
			clog.Warn("挑战选择", msg)
		}
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("%s", msg)
	}
	if !solvers.hasAny() {
		msg := "无法完成域名验证：HTTP-01 需要临时监听 80 端口（当前不可用），DNS-01 需要在证书中心配置并启用 dns-mng"
		if clog != nil {
			clog.Warn("挑战选择", msg)
		}
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("%s", msg)
	}
	dirURL := acc.DirectoryURL
	if dirURL == "" {
		dirURL = DefaultDirectoryURL
	}

	acmeClient := &acmeClient{
		directoryURL: dirURL,
		email:        acc.Email,
		eabKeyID:     acc.EABKeyID,
		eabHMACKey:   acc.EABHMACKey,
		http:         &http.Client{Timeout: 30 * time.Second},
		log:          h.log,
		clog:         clog,
	}

	accountKey, err := h.loadOrCreateAccountKey(acc.ID)
	if err != nil {
		if clog != nil {
			clog.Warnf("准备账户", "加载/创建账户密钥失败: %v", err)
		}
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("account key: %w", err)
	}
	knownAccountURL, cacheMiss := h.loadAccountURL(acc.ID, dirURL)
	if knownAccountURL == "" && clog != nil {
		// 缓存未命中的原因必须留痕：账户最终走 EAB 重新注册时，是否
		// 「缓存丢了」是判断 EAB 会不会在 7 天后过期续期失败的关键。
		clog.Logf("准备账户", "未使用缓存的账户 URL：%s", cacheMiss)
	}
	if err := acmeClient.ensureAccount(accountKey, knownAccountURL); err != nil {
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("acme account (%s): %w", acc.Name, err)
	}
	if acmeClient.kid != "" && acmeClient.kid != knownAccountURL {
		if err := h.saveAccountURL(acc.ID, dirURL, acmeClient.kid); err != nil && clog != nil {
			clog.Warnf("准备账户", "缓存 ACME 账户 URL 失败（下次签发将重新定位账户）: %v", err)
		}
	}

	// Install the serving-host forward vhost for the challenge window: the
	// CA's http-01 fetch follows the domain's DNS to the app/gateway host,
	// so only that host can answer /.well-known/acme-challenge/ on :80.
	// Installed after account preparation on purpose (a broken account must
	// not cost an agent round-trip) and cleaned up no matter how the order
	// ends. Skipped when http-01 cannot be used at all (dns-01 pinned, no
	// usable http solver, wildcard-only identifiers).
	if fwd != nil && fwd.Install != nil && solvers.http != nil && !allWildcard(identifiers) {
		cleanup, err := fwd.Install()
		if err != nil {
			if clog != nil {
				clog.Warnf("挑战选择", "下发 HTTP-01 转发 vhost 失败: %v", err)
			}
			// 转发配置下发不了（服务主机离线、反代容器起不来、Windows 主机、
			// 控制端地址不可达）时 http-01 必然取不回验证：有 DNS-01 就当场改用
			// DNS-01，而不是把一个「验证方式本身不可用」的问题报成签发失败——
			// 这与 http-01 在 CA 校验阶段失败后的回退口径保持一致。
			if solvers.dns == nil {
				return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("HTTP-01 验证转发配置下发失败: %w", err)
			}
			solvers.http = nil
			if clog != nil {
				clog.Logf("挑战选择", "改用 DNS-01 验证（HTTP-01 转发不可用）")
			}
		} else {
			if clog != nil {
				clog.Logf("挑战选择", "HTTP-01 转发 vhost 已下发，验证结束后自动清理")
			}
			defer func() {
				if cleanup != nil {
					cleanup()
				}
			}()
		}
	}

	certPEM, keyPEM, notBefore, notAfter, issuer, err = acmeClient.obtainCertificate(accountKey, identifiers, solvers)
	if err != nil {
		return nil, nil, time.Time{}, time.Time{}, "", err
	}
	if issuer == "" {
		issuer = acc.Name
	}
	return certPEM, keyPEM, notBefore, notAfter, issuer, nil
}

// Issue requests a new certificate using a specific or default ACME account.
// identifiers accepts DNS names and/or IP literals (RFC 8738); the challenge
// is picked per identifier type automatically (HTTP-01 preferred, DNS-01
// fallback). Use IssueWithChallenge to pin the challenge mechanism.
func (h *Hub) Issue(identifiers []string, accountID string) (*Certificate, error) {
	return h.IssueWithChallenge(identifiers, accountID, ChallengeAuto)
}

// IssueWithChallenge is Issue with an explicit challenge preference
// (ChallengeAuto, ChallengeHTTP01 or ChallengeDNS01).
func (h *Hub) IssueWithChallenge(identifiers []string, accountID string, ch ChallengePreference) (*Certificate, error) {
	clean := make([]string, 0, len(identifiers))
	for _, d := range identifiers {
		d = strings.TrimSpace(strings.ToLower(d))
		if d != "" {
			clean = append(clean, d)
		}
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("至少需要一个域名或 IP")
	}

	var acc *ACMEAccount
	var accNote string
	var accErr error
	acc, accNote, accErr = h.resolveAccountForIdentifiers(accountID, clean)
	if accErr != nil {
		return nil, accErr
	}

	clog := newCertLogger("issue_"+randomHex(4), h.log)
	if accNote != "" {
		clog.Logf("准备账户", "%s", accNote)
	}
	h.acmeMu.Lock()
	defer h.acmeMu.Unlock()
	var fwd *HTTP01ForwardSpec
	if ch == ChallengeAuto || ch == ChallengeHTTP01 {
		fwd = h.forwardSpecForDomains(clean)
	}
	certPEM, keyPEM, notBefore, notAfter, issuer, err := h.issueACME(acc, clean, ch, clog, fwd)
	if err != nil {
		return nil, err
	}
	id := "crt_" + randomHex(8)
	if err := h.storeResult(id, acc.ID, clean, certPEM, keyPEM, notBefore, notAfter, issuer, true); err != nil {
		return nil, err
	}
	// Persist the challenge preference on the new record (storeResult only
	// preserves it from a previous record, and there is none here).
	if ch != ChallengeAuto && ch != ChallengeDNS01Manual {
		h.mu.Lock()
		if c, ok := h.certs[id]; ok {
			c.Challenge = ch
			_ = h.saveCertsLocked()
		}
		h.mu.Unlock()
	}
	clog.Logf("完成入库", "证书入库成功: ID=%s, 包含域名: %s", id, strings.Join(clean, ", "))
	h.notifyRenewed(id)
	_ = h.SaveCertLog(id, clog.String())
	c, _ := h.Get(id)
	return c, nil
}

// StartIssueTask creates a background ACME issuance task and returns its
// tracking record. HTTP-01 is validated panel-locally (temporary :80 listener
// or the panel's own listener); use StartIssueTaskWithForward when the
// domains' traffic lands on a remote serving host.
func (h *Hub) StartIssueTask(identifiers []string, accountID string, ch ChallengePreference) (*IssueTask, *Certificate, error) {
	return h.StartIssueTaskWithForward(identifiers, accountID, ch, nil)
}

// StartIssueTaskWithForward is StartIssueTask with a serving-host ACME
// forward spec: when http-01 is usable for the identifiers, the spec's
// Install provisions a temporary vhost on the host that terminates the
// domains' traffic (app host in local mode, gateway host in gateway mode)
// which forwards /.well-known/acme-challenge/ back to the panel, letting the
// CA's fetch reach the only host the domain actually points at.
func (h *Hub) StartIssueTaskWithForward(identifiers []string, accountID string, ch ChallengePreference, fwd *HTTP01ForwardSpec) (*IssueTask, *Certificate, error) {
	return h.startIssueTask(identifiers, accountID, ch, fwd, true, false, false, "", nil)
}

// StartBindIssueTask is the form used by background domain-binding issuance.
// It keeps a certificate-center row — a failure has to be visible in the
// certificate center, not only in the binding's intent record. The row ID is
// derived from the domain set, so retrying the same domains rewrites that
// single row (pending → failed → pending → issued) instead of appending one
// 「签发失败」record per attempt. A deletion tombstone from an earlier deleted row
// of the same ID is cleared first so a later retry can rebuild it.
func (h *Hub) StartBindIssueTask(identifiers []string, accountID string, ch ChallengePreference, fwd *HTTP01ForwardSpec) (*IssueTask, error) {
	task, _, err := h.startIssueTask(identifiers, accountID, ch, fwd, true, true, true, "", nil)
	return task, err
}

// PrepareMerge validates source certificates for SAN merging and returns the
// deduplicated source IDs and merged domain list.
func (h *Hub) PrepareMerge(sourceIDs []string, ch ChallengePreference) (cleanIDs []string, mergedDomains []string, err error) {
	if !ch.Valid() {
		return nil, nil, fmt.Errorf("未知的验证方式: %q", string(ch))
	}
	if ch == ChallengeDNS01Manual {
		return nil, nil, fmt.Errorf("合并签发暂仅支持自动推荐、HTTP-01 或自动 DNS-01，不支持手动 DNS-01")
	}
	seenID := make(map[string]struct{}, len(sourceIDs))
	for _, raw := range sourceIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seenID[id]; ok {
			continue
		}
		seenID[id] = struct{}{}
		cleanIDs = append(cleanIDs, id)
	}
	if len(cleanIDs) < 2 {
		return nil, nil, fmt.Errorf("合并签发至少需要选择 2 张证书")
	}

	var domainGroups [][]string
	for _, id := range cleanIDs {
		crt, ok := h.Get(id)
		if !ok {
			return nil, nil, fmt.Errorf("%w: %s", ErrCertNotFound, id)
		}
		if crt.Status == CertStatusPending {
			return nil, nil, fmt.Errorf("%w: 证书 %s 正在签发中，请等待完成后再合并", ErrCertificateBeingIssued, id)
		}
		if crt.Renewing {
			return nil, nil, fmt.Errorf("%w: 证书 %s 正在续期/重签中，请等待完成后再合并", ErrCertRenewing, id)
		}
		if crt.Status == CertStatusFailed {
			return nil, nil, fmt.Errorf("证书 %s 状态为签发失败，仅支持合并已签发证书", id)
		}
		if crt.IsIPOnly() {
			return nil, nil, fmt.Errorf("IP 证书不支持与域名证书合并签发")
		}
		for _, d := range crt.Domains {
			if net.ParseIP(strings.TrimSpace(d)) != nil {
				return nil, nil, fmt.Errorf("IP 证书不支持与域名证书合并签发（含 IP: %s）", d)
			}
		}
		domainGroups = append(domainGroups, crt.Domains)
	}

	mergedDomains = MergeIdentifiers(domainGroups...)
	if len(mergedDomains) < 2 {
		return nil, nil, fmt.Errorf("所选证书去重后不足 2 个不同域名，无需合并")
	}
	if len(mergedDomains) > MaxSANsPerCert {
		return nil, nil, fmt.Errorf("合并后域名数（%d）超过单张证书上限（%d）", len(mergedDomains), MaxSANsPerCert)
	}
	if wc, hasWildcard := firstWildcard(mergedDomains); hasWildcard && ch == ChallengeHTTP01 {
		return nil, nil, fmt.Errorf("合并后的域名包含泛域名 %q，只能使用自动推荐或 DNS-01 验证，不能选择 HTTP-01", wc)
	}
	return cleanIDs, mergedDomains, nil
}

// StartMergeTaskWithForward mints a new multi-SAN certificate covering the
// deduplicated union of domains from sourceIDs. When issuance succeeds,
// onMerged runs synchronously after storeResult and before notifyRenewed so
// caller-managed app bindings switch to the new certificate before the
// certificate push fan-out runs. Source certificates are never deleted.
func (h *Hub) StartMergeTaskWithForward(
	sourceIDs []string,
	accountID string,
	ch ChallengePreference,
	remark string,
	fwd *HTTP01ForwardSpec,
	onMerged func(newCert *Certificate, logf func(stage, format string, args ...any)),
) (*IssueTask, *Certificate, []string, error) {
	_, mergedDomains, err := h.PrepareMerge(sourceIDs, ch)
	if err != nil {
		return nil, nil, nil, err
	}
	cleanRemark := strings.TrimSpace(remark)
	if utf8.RuneCountInString(cleanRemark) > 200 {
		return nil, nil, nil, fmt.Errorf("备注长度不能超过 200 个字符")
	}
	var hook func(newCert *Certificate, clog *certLogger)
	if onMerged != nil {
		hook = func(newCert *Certificate, clog *certLogger) {
			logf := func(stage, format string, args ...any) {
				if clog != nil {
					clog.Logf(stage, format, args...)
				}
			}
			onMerged(newCert, logf)
		}
	}
	task, certCopy, err := h.startIssueTask(mergedDomains, accountID, ch, fwd, true, false, false, cleanRemark, hook)
	if err != nil {
		return nil, nil, nil, err
	}
	return task, certCopy, mergedDomains, nil
}

// bindCertID derives the stable certificate ID for one domain set.
func bindCertID(domains []string) string {
	sorted := make([]string, 0, len(domains))
	seen := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		d = strings.TrimSpace(strings.ToLower(d))
		if d == "" {
			continue
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		sorted = append(sorted, d)
	}
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "|")))
	return "crt_bind_" + hex.EncodeToString(sum[:6])
}

// forgetDeleted drops the deletion tombstone of id so a later issuance may
// create the row again (only called before registering a fresh placeholder).
func (h *Hub) forgetDeleted(id string) {
	h.mu.Lock()
	delete(h.deletedCerts, id)
	h.mu.Unlock()
}

// rowActiveOrIssued reports whether id already holds an issued certificate or
// an active in-flight attempt (pending/renewing). The stable bind ID must never
// overwrite such a row with a fresh「签发中」placeholder or collide on liveLogs.
func (h *Hub) rowActiveOrIssued(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.certs[id]
	return ok && (c.Status == CertStatusIssued || c.Status == CertStatusPending || c.Renewing)
}

// startIssueTask is the shared implementation behind the public starters.
// placeholder=true keeps the historical "签发中" row (cert-center initiated and
// background binding issuances); false is a row-less form kept for callers that
// must not surface an attempt in the certificate list. stableID makes the
// certificate row ID derive from the domain set (see StartBindIssueTask);
// clearTombstone drops a prior deletion tombstone for that ID.
func (h *Hub) startIssueTask(identifiers []string, accountID string, ch ChallengePreference, fwd *HTTP01ForwardSpec, placeholder bool, stableID bool, clearTombstone bool, remark string, onStored func(newCert *Certificate, clog *certLogger)) (*IssueTask, *Certificate, error) {
	clean := make([]string, 0, len(identifiers))
	for _, d := range identifiers {
		d = strings.TrimSpace(strings.ToLower(d))
		if d != "" {
			clean = append(clean, d)
		}
	}
	if len(clean) == 0 {
		return nil, nil, fmt.Errorf("至少需要一个域名或 IP")
	}

	acc, accNote, accErr := h.resolveAccountForIdentifiers(accountID, clean)
	if accErr != nil {
		return nil, nil, accErr
	}

	// 提前预生成证书 ID 与任务 ID，并在协程启动前立即落一条「签发中」占位
	// 记录，让用户点击申请后列表立刻可见。Detached 模式不落占位：签发失败
	// 时证书中心不会累积失败记录，成功后才由 storeResult 建行。stableID（后台
	// 域名绑定）用域名集合派生固定 ID：同一批域名的重试反复覆盖同一条记录，
	// 失败可在证书中心看到，但不会一次失败多一条。
	certID := "crt_" + randomHex(8)
	if stableID {
		// Reuse the domain-set row only when it is not issued or actively
		// running; otherwise issue into a fresh row so serving material and
		// live logs are never clobbered.
		if cand := bindCertID(clean); !h.rowActiveOrIssued(cand) {
			certID = cand
			if clearTombstone {
				h.forgetDeleted(certID)
			}
		}
	}
	if placeholder {
		if err := h.createPendingCert(certID, acc.ID, clean, ch); err != nil {
			return nil, nil, fmt.Errorf("创建证书占位记录失败: %w", err)
		}
	}

	task, err := h.CreateIssueTaskWithError(clean, acc.ID, string(ch))
	if err != nil {
		// The placeholder exists so the attempt is visible; if the task cannot
		// even be persisted, leaving it「签发中」would be a lie that never
		// resolves (the reconciler only flips it on a restart). Mark it failed
		// with the reason instead.
		if placeholder {
			h.markIssueFailed(certID, "保存签发任务失败："+err.Error())
		}
		return nil, nil, fmt.Errorf("保存签发任务失败: %w", err)
	}

	// 将任务与证书互相绑定（IssueTask.CertID 指向预生成的 certID）。Detached
	// 模式下 certID 此时还没有对应的证书行，任务保持「无 cert_id」，签发成功
	// 后才回填，避免前端拿一个不存在的证书 ID 去查询。
	if placeholder {
		_ = h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
			t.CertID = certID
		})
		task.CertID = certID
	}

	clog := newCertLogger(task.ID, h.log)
	if accNote != "" {
		clog.Logf("准备账户", "%s", accNote)
	}
	h.RegisterLiveLog(task.ID, clog)
	if placeholder {
		// 同时让证书 ID 也能实时消费（日志弹窗可直接用证书 ID 或任务 ID 查看）
		h.RegisterLiveLog(certID, clog)
	}

	go func() {
		defer h.UnregisterLiveLog(task.ID)
		if placeholder {
			defer h.UnregisterLiveLog(certID)
		}
		h.acmeMu.Lock()
		defer h.acmeMu.Unlock()
		clog.Logf("准备账户", "启动证书签发任务 [%s], 域名/IP: %s, 挑战机制: %s", task.ID, strings.Join(clean, ", "), string(ch))
		certPEM, keyPEM, notBefore, notAfter, issuer, err := h.issueACME(acc, clean, ch, clog, fwd)
		if err != nil {
			clog.Warnf("完成入库", "证书签发失败: %v", err)
			if placeholder {
				h.markIssueFailed(certID, err.Error())
				_ = h.SaveCertLog(certID, clog.String())
			}
			if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
				t.Status = TaskFailed
				t.Error = err.Error()
				t.Log = clog.String()
			}); updateErr != nil {
				h.log.Error("persist failed cert issue task state", "id", task.ID, "err", updateErr)
			}
			h.emitCertEvent(CertNotifyEvent{Kind: "issue_failed", CertID: certID, Domains: clean, Error: err.Error()})
			return
		}
		clog.Logf("完成入库", "证书获取完成，正在入库: ID=%s", certID)
		if err := h.storeResult(certID, acc.ID, clean, certPEM, keyPEM, notBefore, notAfter, issuer, true); err != nil {
			clog.Warnf("完成入库", "证书存储失败: %v", err)
			if placeholder {
				h.markIssueFailed(certID, err.Error())
				_ = h.SaveCertLog(certID, clog.String())
			}
			if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
				t.Status = TaskFailed
				if placeholder {
					t.CertID = certID
				}
				t.Error = err.Error()
				t.Log = clog.String()
			}); updateErr != nil {
				h.log.Error("persist failed cert issue task state", "id", task.ID, "err", updateErr)
			}
			h.emitCertEvent(CertNotifyEvent{Kind: "issue_failed", CertID: certID, Domains: clean, Error: err.Error()})
			return
		}
		clog.Logf("完成入库", "证书已成功入库: %s", certID)
		if remark != "" {
			h.mu.Lock()
			if c, ok := h.certs[certID]; ok {
				c.Remark = remark
				_ = h.saveCertsLocked()
			}
			h.mu.Unlock()
		}
		if onStored != nil {
			if stored, ok := h.Get(certID); ok {
				func() {
					defer func() {
						if r := recover(); r != nil {
							h.log.Warn("证书入库后置回调 panic，已忽略", "cert", certID, "panic", r)
						}
					}()
					onStored(stored, clog)
				}()
			}
		}
		h.notifyRenewed(certID)
		if err := h.SaveCertLog(certID, clog.String()); err != nil {
			h.log.Warn("persist cert issue log failed", "id", certID, "err", err)
		}
		if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
			t.Status = TaskSuccess
			t.CertID = certID
			t.Log = clog.String()
		}); updateErr != nil {
			h.log.Error("persist successful cert issue task state failed", "id", task.ID, "err", updateErr)
		}
		h.emitCertEvent(CertNotifyEvent{Kind: "issue_ok", CertID: certID, Domains: clean})
	}()

	var certCopy *Certificate
	if placeholder {
		certCopy, _ = h.Get(certID)
	}
	return task, certCopy, nil
}

// StartReissueTask re-issues an existing certificate under a new
// configuration (ACME account, domains, challenge preference) and stores
// the result back into the same record (same ID, same bindings). The old
// material keeps serving until the new issuance lands: a failed reissue
// leaves the record untouched apart from LastError (markError) — the
// domains on the record always describe the stored material, never an
// issuance that did not happen, so a failed reissue can never make
// FindByDomain/SNI match a domain the stored certificate does not cover.
// The account and challenge changes are saved on the record up front
// (they describe how the record is managed, not the material); a manual
// challenge is never persisted — it cannot run unattended.
func (h *Hub) StartReissueTask(id string, identifiers []string, accountID string, ch ChallengePreference) (*IssueTask, *Certificate, error) {
	return h.StartReissueTaskWithForward(id, identifiers, accountID, ch, nil)
}

// StartReissueTaskWithForward is StartReissueTask with a serving-host ACME
// forward spec (see StartIssueTaskWithForward): renewing an app-bound
// certificate over http-01 needs the same serving-host forward vhost —
// the domain still points at the app/gateway host, never at the panel.
func (h *Hub) StartReissueTaskWithForward(id string, identifiers []string, accountID string, ch ChallengePreference, fwd *HTTP01ForwardSpec) (*IssueTask, *Certificate, error) {
	clean := make([]string, 0, len(identifiers))
	for _, d := range identifiers {
		d = strings.TrimSpace(strings.ToLower(d))
		if d != "" {
			clean = append(clean, d)
		}
	}
	if len(clean) == 0 {
		return nil, nil, fmt.Errorf("至少需要一个域名或 IP")
	}
	// Reissuing for bare IPs while the panel is bound to a domain would mint
	// material nobody can serve (strict domain restriction 403s direct IP
	// access). Records whose identifiers are edited to hostnames stay
	// re-issuable — the guard matches the requested identifiers, not the
	// stored record.
	if isIPIdentifiers(clean) && h.panelDomainOrDefault() != "" {
		return nil, nil, fmt.Errorf("面板已绑定域名，IP 证书不再适用；如不再需要可在证书中心删除该证书，或解绑面板域名后重新申请")
	}

	acc, accNote, accErr := h.resolveAccountForIdentifiers(accountID, clean)
	if accErr != nil {
		return nil, nil, accErr
	}

	h.mu.Lock()
	cur, ok := h.certs[id]
	if !ok {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("certificate %s not found", id)
	}
	if cur.Status == CertStatusPending {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: 该证书正在签发中，请等待签发完成后再申请", ErrCertificateBeingIssued)
	}
	if cur.Renewing {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("该证书正在续期中，请等待续期完成后再重新签发")
	}
	// The edit does not touch auto-renew: preserve the record's setting.
	autoRenew := cur.AutoRenew
	cur.Renewing = true
	cur.LastError = ""
	cur.AccountID = acc.ID
	if ch != ChallengeDNS01Manual {
		cur.Challenge = ch
	}
	_ = h.saveCertsLocked()
	h.mu.Unlock()

	task, err := h.CreateIssueTaskWithError(clean, acc.ID, string(ch))
	if err != nil {
		// Roll the in-flight marker back so the record is not stuck.
		h.mu.Lock()
		if c, ok := h.certs[id]; ok {
			c.Renewing = false
			_ = h.saveCertsLocked()
		}
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("保存签发任务失败: %w", err)
	}

	// Bind the task to the existing record (not a fresh id).
	_ = h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
		t.CertID = id
	})
	task.CertID = id

	clog := newCertLogger(task.ID, h.log)
	if accNote != "" {
		clog.Logf("准备账户", "%s", accNote)
	}
	h.RegisterLiveLog(task.ID, clog)
	h.RegisterLiveLog(id, clog)

	go func() {
		defer h.UnregisterLiveLog(task.ID)
		defer h.UnregisterLiveLog(id)
		h.acmeMu.Lock()
		defer h.acmeMu.Unlock()
		clog.Logf("准备账户", "启动证书重新签发任务 [%s], 域名/IP: %s, 挑战机制: %s", task.ID, strings.Join(clean, ", "), string(ch))
		certPEM, keyPEM, notBefore, notAfter, issuer, err := h.issueACME(acc, clean, ch, clog, fwd)
		if err != nil {
			clog.Warnf("完成入库", "证书重新签发失败: %v", err)
			h.markError(id, err.Error())
			_ = h.SaveCertLog(id, clog.String())
			if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
				t.Status = TaskFailed
				t.Error = err.Error()
				t.Log = clog.String()
			}); updateErr != nil {
				h.log.Error("persist failed cert reissue task state", "id", task.ID, "err", updateErr)
			}
			h.emitCertEvent(CertNotifyEvent{Kind: "issue_failed", CertID: id, Domains: clean, Error: err.Error()})
			return
		}
		clog.Logf("完成入库", "证书获取完成，正在入库: ID=%s", id)
		if err := h.storeResult(id, acc.ID, clean, certPEM, keyPEM, notBefore, notAfter, issuer, autoRenew); err != nil {
			clog.Warnf("完成入库", "证书存储失败: %v", err)
			h.markError(id, err.Error())
			_ = h.SaveCertLog(id, clog.String())
			if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
				t.Status = TaskFailed
				t.CertID = id
				t.Error = err.Error()
				t.Log = clog.String()
			}); updateErr != nil {
				h.log.Error("persist failed cert reissue task state", "id", task.ID, "err", updateErr)
			}
			h.emitCertEvent(CertNotifyEvent{Kind: "issue_failed", CertID: id, Domains: clean, Error: err.Error()})
			return
		}
		clog.Logf("完成入库", "证书已成功入库: %s", id)
		h.notifyRenewed(id)
		if err := h.SaveCertLog(id, clog.String()); err != nil {
			h.log.Warn("persist cert reissue log failed", "id", id, "err", err)
		}
		if updateErr := h.UpdateIssueTaskWithError(task.ID, func(t *IssueTask) {
			t.Status = TaskSuccess
			t.CertID = id
			t.Log = clog.String()
		}); updateErr != nil {
			h.log.Error("persist successful cert reissue task state failed", "id", task.ID, "err", updateErr)
		}
		h.emitCertEvent(CertNotifyEvent{Kind: "issue_ok", CertID: id, Domains: clean})
	}()

	certCopy, _ := h.Get(id)
	return task, certCopy, nil
}

// Import stores a user-supplied certificate (issued through another channel,
// e.g. manually uploaded PEM) in the hub so it shows up in the issued list
// and can be selected wherever the panel or apps need a certificate. The PEM
// pair is validated (parseable leaf, key matches the certificate) before
// storing. Imported certificates do not auto-renew via ACME (AutoRenew is
// false); an explicit Renew on one attempts a fresh ACME issuance for the
// same identifiers.
func (h *Hub) Import(certPEM, keyPEM []byte) (*Certificate, error) {
	certPEM = bytes.TrimSpace(certPEM)
	keyPEM = bytes.TrimSpace(keyPEM)
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return nil, fmt.Errorf("证书 PEM 与私钥 PEM 均不能为空")
	}
	keyPair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("证书与私钥不匹配或 PEM 格式错误: %w", err)
	}
	if len(keyPair.Certificate) == 0 {
		return nil, fmt.Errorf("证书 PEM 中没有有效的证书")
	}
	leaf, err := x509.ParseCertificate(keyPair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("解析证书失败: %w", err)
	}
	domains := make([]string, 0, len(leaf.DNSNames)+len(leaf.IPAddresses))
	domains = append(domains, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		domains = append(domains, ip.String())
	}
	if len(domains) == 0 && leaf.Subject.CommonName != "" {
		domains = append(domains, leaf.Subject.CommonName)
	}
	issuer := leaf.Issuer.CommonName
	if issuer == "" {
		issuer = leaf.Issuer.String()
	}
	id := "crt_" + randomHex(8)
	// Manually managed: never auto-renew an imported certificate via ACME.
	if err := h.storeResult(id, "", domains, certPEM, keyPEM, leaf.NotBefore, leaf.NotAfter, issuer, false); err != nil {
		return nil, err
	}
	h.notifyRenewed(id)
	c, _ := h.Get(id)
	return c, nil
}

// Renew re-issues an existing certificate using its original ACME account.
func (h *Hub) Renew(id string) (*Certificate, error) {
	c, clog, err := h.prepareRenew(id)
	if err != nil {
		return nil, err
	}
	return h.finishRenew(id, c, clog)
}

// StartRenew synchronously validates guards, marks the certificate renewing, and
// registers its live log before launching the ACME renewal in the background.
func (h *Hub) StartRenew(id string) error {
	c, clog, err := h.prepareRenew(id)
	if err != nil {
		return err
	}
	go func() {
		if _, err := h.finishRenew(id, c, clog); err != nil {
			h.log.Warn("certificate renewal failed", "id", id, "err", err)
		}
	}()
	return nil
}

func (h *Hub) prepareRenew(id string) (*Certificate, *certLogger, error) {
	// Decide both guards inside one h.mu critical section, against the
	// current h.certs[id]. Read the provider outside the lock:
	// panelDomainOrDefault takes h.mu itself.
	panelDomain := h.panelDomainOrDefault()
	h.mu.Lock()
	cur, ok := h.certs[id]
	if !ok {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: %s", ErrCertNotFound, id)
	}
	if cur.Status == CertStatusPending {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: 该证书正在签发中，请等待签发完成后再申请", ErrCertificateBeingIssued)
	}
	if cur.Renewing {
		h.mu.Unlock()
		return nil, nil, ErrCertRenewing
	}
	if cur.IsIPOnly() && panelDomain != "" {
		h.mu.Unlock()
		return nil, nil, ErrCertOrphanedIP
	}
	cur.Renewing = true
	cur.LastError = ""
	_ = h.saveCertsLocked()
	cp := *cur
	h.mu.Unlock()

	clog := newCertLogger(id, h.log)
	h.RegisterLiveLog(id, clog)
	return &cp, clog, nil
}

// renewIdentifiers applies the injected serving filter to a certificate's
// stored identifiers. ok=false means nothing is served any more: an order over
// an empty set can never succeed, so the caller must stop instead.
func (h *Hub) renewIdentifiers(domains []string, clog *certLogger) (kept []string, ok bool) {
	h.mu.RLock()
	fn := h.servingDomainsFilter
	h.mu.RUnlock()
	if fn == nil {
		return domains, true
	}
	out := fn(domains)
	if len(out) == 0 {
		return nil, false
	}
	if len(out) != len(domains) {
		clog.Logf("准备账户", "已剔除不再绑定任何应用的域名，证书本次只覆盖：%s", strings.Join(out, ", "))
	}
	return out, true
}

// pauseOrphanedRenewal clears the renewing flag, turns auto-renew off and
// records why. The record and its material are kept so the operator can still
// delete it deliberately; re-issuing a fresh certificate is the way back.
func (h *Hub) pauseOrphanedRenewal(id, note string) {
	h.mu.Lock()
	if c, ok := h.certs[id]; ok {
		c.Renewing = false
		c.AutoRenew = false
		c.LastError = note
		_ = h.saveCertsLocked()
	}
	h.mu.Unlock()
	h.appendCertLogNote(id, note)
}

func (h *Hub) finishRenew(id string, c *Certificate, clog *certLogger) (*Certificate, error) {
	defer h.UnregisterLiveLog(id)
	h.acmeMu.Lock()
	defer h.acmeMu.Unlock()

	clog.Logf("准备账户", "开始证书续期: %s (%s)", id, strings.Join(c.Domains, ", "))
	domains, ok := h.renewIdentifiers(c.Domains, clog)
	if !ok {
		// Every identifier lost its binding: re-issuing would produce a
		// certificate nobody serves, so pause instead of retrying forever.
		note := "证书中的域名都已不再绑定任何应用或面板，已跳过续期并暂停自动续期；如不再使用请删除该证书"
		clog.Warnf("准备账户", "%s", note)
		_ = h.SaveCertLog(id, clog.String())
		h.pauseOrphanedRenewal(id, note)
		return nil, fmt.Errorf("%s", note)
	}

	var acc *ACMEAccount
	if c.AccountID != "" {
		if got, ok := h.GetAccount(c.AccountID); ok {
			acc = got
		}
	}
	if acc == nil {
		got, err := h.GetDefaultAccount()
		if err != nil {
			clog.Warnf("准备账户", "获取默认 ACME 账户失败: %v", err)
			_ = h.SaveCertLog(id, clog.String())
			h.markError(id, err.Error())
			return nil, err
		}
		acc = got
	}

	// Renewal runs without a request context, so the serving host for http-01
	// comes from the injected factory (domain → app binding → app/gateway
	// host). Nothing found (unbound domains, panel-domain certs, IP certs)
	// keeps panel-local validation.
	ch := c.effectiveChallenge()
	var fwd *HTTP01ForwardSpec
	if ch == ChallengeAuto || ch == ChallengeHTTP01 {
		fwd = h.forwardSpecForDomains(domains)
	}
	certPEM, keyPEM, notBefore, notAfter, issuer, err := h.issueACME(acc, domains, ch, clog, fwd)
	if err != nil {
		clog.Warnf("完成入库", "证书续期失败: %v", err)
		_ = h.SaveCertLog(id, clog.String())
		h.markError(id, err.Error())
		return nil, err
	}
	if err := h.storeResult(id, acc.ID, domains, certPEM, keyPEM, notBefore, notAfter, issuer, true); err != nil {
		clog.Warnf("完成入库", "证书更新存储失败: %v", err)
		_ = h.SaveCertLog(id, clog.String())
		h.markError(id, err.Error())
		return nil, err
	}
	clog.Logf("完成入库", "证书续期成功，更新完成: ID=%s, 有效期至 %s", id, notAfter.Format("2006-01-02 15:04:05"))
	h.notifyRenewed(id)
	_ = h.SaveCertLog(id, clog.String())
	updated, _ := h.Get(id)
	return updated, nil
}

// orphanedIPCert reports whether an IP-only certificate's only possible
// consumer — the panel — has moved to a bound domain: strict domain
// restriction then 403s direct IP access, so the record can no longer be
// served to anyone. The provider is re-read on purpose so a domain bound
// mid-scan is honored immediately for the remaining candidates.
func (h *Hub) orphanedIPCert(c *Certificate) bool {
	return c.IsIPOnly() && h.panelDomainOrDefault() != ""
}

// PauseOrphanedIPCerts turns off auto-renew on every orphaned IP-only
// certificate. Binding a panel domain clears security.panel_ssl_cert_id but
// leaves the cert-center record untouched — and each successful Renew resets
// auto_renew back to true — so without this reconciliation the loop would
// keep re-issuing the dead certificate roughly every other day (IP
// certificates live ~6 days, so the 1/3-validity threshold fires early)
// forever. The record itself is kept: the operator can delete it at any
// time (the panel delete guard no longer references it), and issuing a
// fresh IP certificate after unbinding the domain restores auto-renew.
// Unbinding does not resume a paused record on purpose — by then it has long
// expired; re-issuing is the documented path. Idempotent: nothing is
// written when no certificate qualifies.
func (h *Hub) PauseOrphanedIPCerts() {
	domain := h.panelDomainOrDefault()
	if domain == "" {
		return
	}
	for _, c := range h.List() {
		// Placeholders carry no material and are never renewal candidates.
		if !c.AutoRenew || c.Status == CertStatusPending || c.Status == CertStatusFailed {
			continue
		}
		if !c.IsIPOnly() {
			continue
		}
		paused := false
		h.mu.Lock()
		if cur, ok := h.certs[c.ID]; ok && cur.AutoRenew && cur.IsIPOnly() {
			cur.AutoRenew = false
			paused = true
			if err := h.saveCertsLocked(); err != nil {
				// Persist failure is not fatal: the renewal filter below
				// independently skips orphaned IP certs, and the next scan
				// retries the flip.
				h.log.Warn("failed persisting auto-renew pause for orphaned IP certificate", "cert", c.ID, "err", err)
			} else {
				h.log.Warn("panel domain bound; orphaned IP certificate auto-renew paused",
					"cert", c.ID, "domains", c.Domains, "panel_domain", domain)
			}
		}
		h.mu.Unlock()
		if paused {
			// appendCertLogNote takes h.mu (via SaveCertLog), so it must stay
			// outside the critical section above.
			h.appendCertLogNote(c.ID, "面板已绑定域名，IP 证书不再有可用入口，自动续期已自动暂停；如不再需要可删除该证书，解绑面板域名后可重新申请")
		}
	}
}

// RunRenewalLoop periodically renews expiring certificates.
func (h *Hub) RunRenewalLoop(stop <-chan struct{}) {
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		// Scan shortly after startup instead of waiting a full 6-hour tick: a
		// panel that was down across the renewal window (or restarted right
		// before it) would otherwise leave an expiring certificate untouched
		// for hours. The delay keeps startup clear of listener/agent wiring.
		initial := time.NewTimer(time.Minute)
		defer initial.Stop()
		select {
		case <-stop:
			return
		case <-initial.C:
			h.renewExpiring()
		}
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				h.renewExpiring()
			}
		}
	}()
}

// defaultRenewBeforeDays is the built-in auto-renew lead time (days) used
// when no provider is injected. Mirrors settings.DefaultCertRenewDays.
const defaultRenewBeforeDays = 30

func (h *Hub) renewExpiring() {
	// Reconcile first: renewals only ever happen inside this loop, so pausing
	// orphans before the filter guarantees that binding a domain stops every
	// IP certificate from ever renewing again, starting with the very next
	// scan after the change.
	h.PauseOrphanedIPCerts()
	renewBefore := time.Duration(h.renewBeforeDaysOrDefault()) * 24 * time.Hour
	for _, c := range h.List() {
		if !c.AutoRenew || c.Renewing {
			continue
		}
		// Only genuinely issued certificates are renewal candidates. A
		// pending placeholder has no validity window (zero NotAfter) and a
		// failed placeholder never gains one, so without this guard both
		// would qualify forever: the pending row would double-issue once
		// the in-flight task finishes, and the failed row would retry
		// every 6h indefinitely. Empty status is a legacy issued record
		// (predates the Status field) and stays renewable.
		if c.Status == CertStatusPending || c.Status == CertStatusFailed {
			continue
		}
		// Defense in depth against a domain binding landing mid-scan: the
		// reconciliation above already flipped the orphans it saw, but this
		// snapshot may race a concurrent SetMany.
		if h.orphanedIPCert(c) {
			continue
		}
		// Renewal threshold scales with validity: renewBefore days for classic
		// 90-day certificates, but short-lived certificates (e.g. Let's
		// Encrypt IP certificates, ~6 days) renew at 1/3 of validity.
		threshold := renewBefore
		if validity := c.NotAfter.Sub(c.NotBefore); validity > 0 {
			if third := validity / 3; third < threshold {
				threshold = third
			}
		}
		if time.Until(c.NotAfter) > threshold {
			continue
		}
		h.log.Info("renewing certificate", "id", c.ID, "domains", c.Domains, "not_after", c.NotAfter)
		if _, err := h.Renew(c.ID); err != nil {
			h.log.Warn("certificate renewal failed", "id", c.ID, "err", err)
			h.emitCertEvent(CertNotifyEvent{Kind: "renew_failed", CertID: c.ID, Domains: c.Domains, Error: err.Error()})
		} else {
			h.emitCertEvent(CertNotifyEvent{Kind: "renew_ok", CertID: c.ID, Domains: c.Domains})
		}
	}
}

// acmeAccountURLPath is where the registered ACME account URL (the RFC 8555
// kid) is cached for an account id. The key file next to it holds the account
// private key; the URL is the piece that lets later issuances skip
// newAccount — and with it the EAB credential, which GTS expires after 7 days.
func (h *Hub) acmeAccountURLPath(accountID string) string {
	name := "acme-account.account.json"
	if accountID != "" {
		name = "acme-account-" + accountID + ".account.json"
	}
	return filepath.Join(h.dir, name)
}

// acmeAccountURL is the on-disk shape of the cache: the URL is only valid for
// the CA directory it was registered at, so the directory is stored alongside
// it and re-checked on every load (an account pointed at another CA must not
// reuse the old kid).
type acmeAccountURL struct {
	DirectoryURL string `json:"directory_url"`
	AccountURL   string `json:"account_url"`
}

// loadAccountURL returns the cached account URL and, when it is not usable, a
// short human-readable reason. The reason is logged by the issuance path: a
// silent cache miss is indistinguishable from "this account was never
// registered", which is exactly the ambiguity that made an EAB re-registration
// look inexplicable in the field.
func (h *Hub) loadAccountURL(accountID, directoryURL string) (url, reason string) {
	path := h.acmeAccountURLPath(accountID)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "本机没有该机构账户的 kid 缓存"
		}
		return "", fmt.Sprintf("读取 kid 缓存失败: %v", err)
	}
	var cached acmeAccountURL
	if err := json.Unmarshal(b, &cached); err != nil {
		return "", fmt.Sprintf("kid 缓存解析失败: %v", err)
	}
	if !strings.HasPrefix(cached.AccountURL, "https://") && !strings.HasPrefix(cached.AccountURL, "http://") {
		return "", "kid 缓存中的账户 URL 不是合法地址"
	}
	if NormalizeDirectoryURL(cached.DirectoryURL) != NormalizeDirectoryURL(directoryURL) {
		return "", fmt.Sprintf("kid 缓存属于另一个 Directory（缓存=%s，当前=%s）", cached.DirectoryURL, directoryURL)
	}
	return cached.AccountURL, ""
}

// saveAccountURL caches the account URL after a successful locate/register so
// the next issuance can reuse it without EAB.
func (h *Hub) saveAccountURL(accountID, directoryURL, accountURL string) error {
	if accountURL == "" {
		return nil
	}
	b, err := marshalJSON(acmeAccountURL{DirectoryURL: NormalizeDirectoryURL(directoryURL), AccountURL: accountURL})
	if err != nil {
		return err
	}
	path := h.acmeAccountURLPath(accountID)
	tmp := path + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadOrCreateAccountKey maintains a private key per ACME account.
// Existing unreadable or unparseable key files are never silently overwritten,
// so a transient I/O issue or corrupt file cannot invalidate an already-registered
// ACME account (whose EAB key may already have expired).
func (h *Hub) loadOrCreateAccountKey(accountID string) (crypto.Signer, error) {
	keyName := "acme-account.key"
	if accountID != "" {
		keyName = "acme-account-" + accountID + ".key"
	}
	path := filepath.Join(h.dir, keyName)
	b, err := os.ReadFile(path)
	if err == nil {
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("ACME 账户密钥 %s 格式损坏（非有效 PEM），拒绝自动覆盖", keyName)
		}
		key, perr := x509.ParseECPrivateKey(block.Bytes)
		if perr != nil {
			return nil, fmt.Errorf("解析 ACME 账户密钥 %s 失败（%v），拒绝自动覆盖", keyName, perr)
		}
		return key, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取 ACME 账户密钥 %s 失败: %w", keyName, err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	tmp := path + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	if err := os.WriteFile(tmp, pemBytes, 0600); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	_ = os.Remove(h.acmeAccountURLPath(accountID))
	return key, nil
}
