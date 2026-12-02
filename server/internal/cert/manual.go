package cert

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DNSRecord is one TXT record the administrator must provision manually at
// their DNS provider before the CA can validate the DNS-01 challenge.
type DNSRecord struct {
	Domain string `json:"domain"` // identifier value, e.g. "example.com" or "*.example.com"
	Host   string `json:"host"`   // "_acme-challenge.example.com"
	Type   string `json:"type"`   // always "TXT"
	Value  string `json:"value"`  // base64url(sha256(keyAuthorization))
}

// pendingAuthz tracks one authorization of a manual DNS-01 order. The
// challenge has been issued by the CA but not yet triggered; triggering
// happens when the administrator confirms the TXT records are in place.
type pendingAuthz struct {
	URL             string `json:"url"`
	IdentifierType  string `json:"identifier_type"`
	IdentifierValue string `json:"identifier_value"`
	Wildcard        bool   `json:"wildcard,omitempty"`
	ExpectedTXT     string `json:"expected_txt,omitempty"`
	ChallengeURL    string `json:"challenge_url"`
	Token           string `json:"token"`
}

var (
	ErrManualOrderNotFound     = errors.New("手动签发任务不存在或已过期")
	ErrManualOrderVerifying    = errors.New("任务正在验证中，请勿重复确认")
	ErrManualOrderInvalidState = errors.New("任务当前不可确认验证")
)

// Pending-order lifecycle states.
const (
	ManualOrderAwaitingDNS = "awaiting_dns" // records shown, waiting for the admin to provision them
	ManualOrderVerifying   = "verifying"    // admin confirmed; CA validation in progress
	ManualOrderDone        = "done"         // certificate issued
	// ManualOrderError means the attempt failed. Whether the same order may
	// be confirmed again is tracked by PendingOrder.Terminal: a local
	// pre-check failure (nothing sent to the CA) is retryable, while a CA
	// terminal verdict (authorization invalid/expired) kills the order and
	// the administrator must start a new one.
	ManualOrderError = "error"
)

// manualOrderTTL bounds how long a pending order is kept. ACME
// authorizations stay pending only for a limited time server-side, so an
// order nobody confirms within the TTL is discarded.
const manualOrderTTL = 2 * time.Hour

// PendingOrder is a manual DNS-01 issuance: the CA order exists, the DNS-01
// challenges are known, and the flow pauses until the administrator adds the
// TXT records at their DNS provider and confirms.
type PendingOrder struct {
	ID          string         `json:"id"`
	AccountID   string         `json:"account_id"`
	Identifiers []string       `json:"identifiers"`
	Records     []DNSRecord    `json:"records"`
	OrderURL    string         `json:"-"`
	FinalizeURL string         `json:"-"`
	Authz       []pendingAuthz `json:"-"`
	Status      string         `json:"status"`
	CertID      string         `json:"cert_id,omitempty"`
	Error       string         `json:"error,omitempty"`
	// Terminal marks an error state that must not be retried on the same
	// order: the CA already reached a terminal verdict (authorization
	// invalid/expired), so the administrator has to start a new order.
	// A non-terminal error (local pre-check, network blip, timeout) is safe
	// to confirm again — the TXT records are unchanged.
	Terminal  bool      `json:"terminal,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// persistedPendingOrder is the on-disk form of a PendingOrder. The ACME
// order URLs and challenge tokens must survive restarts (the confirm phase
// needs them) but must never be exposed over REST, so persistence uses this
// separate shape instead of the json:"-" tags on PendingOrder.
type persistedPendingOrder struct {
	ID          string         `json:"id"`
	AccountID   string         `json:"account_id"`
	Identifiers []string       `json:"identifiers"`
	Records     []DNSRecord    `json:"records"`
	OrderURL    string         `json:"order_url"`
	FinalizeURL string         `json:"finalize_url"`
	Authz       []pendingAuthz `json:"authz"`
	Status      string         `json:"status"`
	CertID      string         `json:"cert_id,omitempty"`
	Error       string         `json:"error,omitempty"`
	Terminal    bool           `json:"terminal,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	ExpiresAt   time.Time      `json:"expires_at"`
}

func (p *PendingOrder) toPersisted() *persistedPendingOrder {
	return &persistedPendingOrder{
		ID: p.ID, AccountID: p.AccountID, Identifiers: p.Identifiers,
		Records: p.Records, OrderURL: p.OrderURL, FinalizeURL: p.FinalizeURL,
		Authz: p.Authz, Status: p.Status, CertID: p.CertID, Error: p.Error,
		Terminal:  p.Terminal,
		CreatedAt: p.CreatedAt, ExpiresAt: p.ExpiresAt,
	}
}

func (pp *persistedPendingOrder) toPending() *PendingOrder {
	return &PendingOrder{
		ID: pp.ID, AccountID: pp.AccountID, Identifiers: pp.Identifiers,
		Records: pp.Records, OrderURL: pp.OrderURL, FinalizeURL: pp.FinalizeURL,
		Authz: pp.Authz, Status: pp.Status, CertID: pp.CertID, Error: pp.Error,
		Terminal:  pp.Terminal,
		CreatedAt: pp.CreatedAt, ExpiresAt: pp.ExpiresAt,
	}
}

func (h *Hub) pendingDir() string { return filepath.Join(h.dir, "pending") }

func (h *Hub) pendingPath(id string) string { return filepath.Join(h.pendingDir(), id+".json") }

// savePendingLocked persists a pending order atomically (write temp + rename).
// Callers must hold h.mu.
func (h *Hub) savePendingLocked(p *PendingOrder) error {
	if err := os.MkdirAll(h.pendingDir(), 0700); err != nil {
		return err
	}
	b, err := marshalJSON(p.toPersisted())
	if err != nil {
		return err
	}
	tmp := h.pendingPath(p.ID) + fmt.Sprintf(".tmp.%d", time.Now().UnixNano())
	written := false
	defer func() {
		if !written {
			_ = os.Remove(tmp)
		}
	}()
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, h.pendingPath(p.ID)); err != nil {
		return err
	}
	written = true
	return nil
}

func (h *Hub) loadPending(id string) (*PendingOrder, error) {
	b, err := os.ReadFile(h.pendingPath(id))
	if err != nil {
		return nil, err
	}
	var pp persistedPendingOrder
	if err := unmarshalJSON(b, &pp); err != nil {
		return nil, err
	}
	return pp.toPending(), nil
}

// recoverInterruptedPending flips orders that were mid-verification when
// the process stopped back to a retryable error: the in-flight CA round-trip
// is gone, but the TXT records are unchanged, so confirming again simply
// resumes (re-triggering challenges is idempotent; the CA reports the
// current authorization state). Without this a restart would leave orders
// stuck in "verifying" forever.
func (h *Hub) recoverInterruptedPending() {
	entries, err := os.ReadDir(h.pendingDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validPendingID(id) {
			continue
		}
		p, err := h.loadPending(id)
		if err != nil || p.Status != ManualOrderVerifying {
			continue
		}
		p.Status = ManualOrderError
		p.Error = "服务重启导致验证中断，可直接重新确认验证"
		p.Terminal = false
		if err := h.savePendingLocked(p); err != nil {
			h.log.Warn("recover interrupted manual order failed", "id", id, "err", err)
			continue
		}
		h.log.Info("recovered interrupted manual dns-01 order", "id", id)
	}
}

// pruneExpiredPending drops pending orders past their TTL.
func (h *Hub) pruneExpiredPending() {
	entries, err := os.ReadDir(h.pendingDir())
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		p, err := h.loadPending(id)
		if err != nil || now.After(p.ExpiresAt) {
			_ = os.Remove(h.pendingPath(id))
			// The order log is transient and belongs to the pending order; do
			// not leave it behind after malformed or expired order cleanup.
			_ = os.Remove(h.certLogFile(id))
		}
	}
}

// manualClient builds an authenticated ACME client for the given account,
// shared by the start and confirm phases of a manual DNS-01 order.
func (h *Hub) manualClient(accountID string, clog *certLogger) (*acmeClient, crypto.Signer, *ACMEAccount, error) {
	var acc *ACMEAccount
	if accountID != "" {
		got, ok := h.GetAccount(accountID)
		if !ok {
			return nil, nil, nil, fmt.Errorf("ACME 机构账户 %s 不存在", accountID)
		}
		acc = got
	} else {
		got, err := h.GetDefaultAccount()
		if err != nil {
			return nil, nil, nil, err
		}
		acc = got
	}
	accountKey, err := h.loadOrCreateAccountKey(acc.ID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("account key: %w", err)
	}
	dirURL := acc.DirectoryURL
	if dirURL == "" {
		dirURL = DefaultDirectoryURL
	}
	client := &acmeClient{
		directoryURL: dirURL,
		email:        acc.Email,
		eabKeyID:     acc.EABKeyID,
		eabHMACKey:   acc.EABHMACKey,
		http:         &http.Client{Timeout: 30 * time.Second},
		log:          h.log,
		clog:         clog,
	}
	knownAccountURL, cacheMiss := h.loadAccountURL(acc.ID, dirURL)
	if knownAccountURL == "" && clog != nil {
		clog.Logf("准备账户", "未使用缓存的账户 URL：%s", cacheMiss)
	}
	if err := client.ensureAccount(accountKey, knownAccountURL); err != nil {
		return nil, nil, nil, fmt.Errorf("acme account (%s): %w", acc.Name, err)
	}
	if client.kid != "" && client.kid != knownAccountURL {
		if err := h.saveAccountURL(acc.ID, dirURL, client.kid); err != nil {
			if clog != nil {
				clog.Warnf("准备账户", "缓存 ACME 账户 URL 失败（下次签发将重新定位账户）: %v", err)
			}
		}
	}
	return client, accountKey, acc, nil
}

// validPendingID rejects anything that is not a generated pending-order ID,
// so a crafted :id can never escape the pending directory via pendingPath.
func validPendingID(id string) bool {
	if !strings.HasPrefix(id, "mord_") || len(id) != len("mord_")+16 {
		return false
	}
	for _, r := range id[len("mord_"):] {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// StartManualDNSOrder creates an ACME order for a manual DNS-01 issuance and
// returns the TXT records the administrator must provision. It stops before
// triggering any challenge: the order stays pending until ConfirmManualDNSOrder
// is called. IP literals are rejected — RFC 8738 restricts them to HTTP-01.
//
// Network I/O (account setup, order creation, authorization fetch) runs
// without holding the hub lock; only the final persist takes it briefly.
func (h *Hub) StartManualDNSOrder(identifiers []string, accountID string) (*PendingOrder, error) {
	return h.startManualDNSOrder(identifiers, accountID, "")
}

// StartManualReissueOrder creates a manual DNS-01 order that, once
// confirmed, stores the issued certificate back into the existing record
// id instead of a fresh one. The record is only guarded at creation
// (not pending/renewing); no Renewing flag is held while the order waits
// for the administrator to provision TXT records — that wait is
// unbounded, and a stuck flag would brick renewals. Confirm re-checks
// the guard and holds Renewing only for the finalize itself.
func (h *Hub) StartManualReissueOrder(id string, identifiers []string, accountID string) (*PendingOrder, error) {
	if c, ok := h.Get(id); !ok {
		return nil, fmt.Errorf("certificate %s not found", id)
	} else if c.Status == CertStatusPending {
		return nil, fmt.Errorf("%w: %s", ErrCertificateBeingIssued, id)
	} else if c.Renewing {
		return nil, fmt.Errorf("该证书正在续期中，请等待续期完成后再重新签发")
	}
	return h.startManualDNSOrder(identifiers, accountID, id)
}

func (h *Hub) startManualDNSOrder(identifiers []string, accountID string, targetCertID string) (*PendingOrder, error) {
	clean := make([]string, 0, len(identifiers))
	for _, d := range identifiers {
		d = strings.TrimSpace(strings.ToLower(d))
		if d == "" {
			continue
		}
		if identifierType(d) == "ip" {
			return nil, fmt.Errorf("IP 地址 %q 仅支持 HTTP-01 验证，不能使用 DNS-01 手动验证", d)
		}
		clean = append(clean, d)
	}
	if len(clean) == 0 {
		return nil, fmt.Errorf("至少需要一个域名")
	}

	orderID := "mord_" + randomHex(8)
	clog := newCertLogger(orderID, h.log)
	h.RegisterLiveLog(orderID, clog)
	defer h.UnregisterLiveLog(orderID)

	h.acmeMu.Lock()
	defer h.acmeMu.Unlock()

	clog.Logf("准备账户", "开始创建手动 DNS-01 订单: %s", strings.Join(clean, ", "))
	client, accountKey, acc, err := h.manualClient(accountID, clog)
	if err != nil {
		return nil, err
	}
	orderURL, order, err := client.createOrder(accountKey, clean)
	if err != nil {
		return nil, err
	}
	thumbprint, err := keyThumbprint(accountKey)
	if err != nil {
		return nil, err
	}

	p := &PendingOrder{
		ID:          orderID,
		AccountID:   acc.ID,
		Identifiers: clean,
		OrderURL:    orderURL,
		FinalizeURL: order.Finalize,
		Status:      ManualOrderAwaitingDNS,
		CertID:      targetCertID,
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(manualOrderTTL),
	}
	for _, authzURL := range order.Authorizations {
		authz, err := client.fetchAuthorization(authzURL, accountKey)
		if err != nil {
			return nil, err
		}
		if authz.Status == "valid" {
			continue // already validated (e.g. reused authorization); no record needed
		}
		var dnsCh *authzChallenge
		for i := range authz.Challenges {
			if authz.Challenges[i].Type == "dns-01" {
				dnsCh = &authz.Challenges[i]
				break
			}
		}
		if dnsCh == nil {
			return nil, fmt.Errorf("CA 未为 %q 提供 dns-01 验证方式", authz.Identifier.Value)
		}
		keyAuthz := dnsCh.Token + "." + thumbprint
		txtVal := dns01TXTValue(keyAuthz)
		displayDomain := authz.Identifier.Value
		if authz.Wildcard && !strings.HasPrefix(displayDomain, "*.") {
			displayDomain = "*." + displayDomain
		}
		rec := DNSRecord{
			Domain: displayDomain,
			Host:   dns01RecordHost(authz.Identifier.Value),
			Type:   "TXT",
			Value:  txtVal,
		}
		p.Records = append(p.Records, rec)
		p.Authz = append(p.Authz, pendingAuthz{
			URL:             authzURL,
			IdentifierType:  authz.Identifier.Type,
			IdentifierValue: authz.Identifier.Value,
			Wildcard:        authz.Wildcard,
			ExpectedTXT:     txtVal,
			ChallengeURL:    dnsCh.URL,
			Token:           dnsCh.Token,
		})
		clog.Logf("挑战呈现", "已生成 DNS TXT 记录: %s -> %s", rec.Host, rec.Domain)
	}

	h.mu.Lock()
	h.pruneExpiredPending()
	persistErr := h.savePendingLocked(p)
	h.mu.Unlock()
	if persistErr != nil {
		clog.Warnf("完成入库", "保存手动 DNS-01 订单失败: %v", persistErr)
		return nil, persistErr
	}
	clog.Logf("挑战呈现", "手动 DNS-01 订单已就绪，等待管理员添加 %d 条 TXT 记录", len(p.Records))
	if err := h.SaveCertLog(p.ID, clog.String()); err != nil {
		h.log.Warn("persist manual dns-01 order log failed", "id", p.ID, "err", err)
	}
	h.log.Info("manual dns-01 order created", "id", p.ID, "identifiers", clean, "records", len(p.Records))
	cp := *p
	return &cp, nil
}

// GetPendingOrder returns a copy of the pending manual DNS-01 order.
func (h *Hub) GetPendingOrder(id string) (*PendingOrder, error) {
	if !validPendingID(id) {
		return nil, fmt.Errorf("手动签发任务不存在或已过期")
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	p, err := h.loadPending(id)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("手动签发任务不存在或已过期")
		}
		return nil, err
	}
	if time.Now().After(p.ExpiresAt) {
		return nil, fmt.Errorf("手动签发任务已过期，请重新发起")
	}
	cp := *p
	return &cp, nil
}

// checkDNSTXT is a best-effort sanity check before triggering the CA:
// verify the expected TXT value is visible for the record host. Triggering
// with missing records burns the authorization (the CA marks it invalid and
// the whole order must be recreated), so a clear local error here saves the
// administrator from a wasted round-trip.
//
// The check asks public recursive resolvers directly, the same external view
// the automatic flow's stage 2 uses: the host's stub resolver (systemd-resolved
// 127.0.0.53, dnsmasq, a provider's internal DNS) caches the NXDOMAIN it
// answered before the record existed — up to the SOA TTL — and would keep
// reporting "record not there" long after it is live everywhere. Only when no
// public resolver is reachable at all does it fall back to the system resolver,
// so an egress-restricted host is not blocked from confirming.
func checkDNSTXT(host, want string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	answered := false
	var lastErr error
	for _, server := range dns01PublicResolvers {
		txts, err := queryPublicTXTServer(ctx, server, host)
		if err != nil {
			var rcodeErr *dnsRcodeError
			if errors.As(err, &rcodeErr) {
				answered = true
			}
			lastErr = err
			continue
		}
		answered = true
		for _, t := range txts {
			if t == want {
				return nil
			}
		}
	}
	if answered {
		return fmt.Errorf("未在 %s 查到期望的 TXT 记录值（已查询公共 DNS 解析器；请确认解析已添加且已全球生效）", host)
	}

	txts, err := net.DefaultResolver.LookupTXT(ctx, host)
	if err != nil {
		if lastErr != nil {
			return fmt.Errorf("查询 %s 的 TXT 记录失败: 公共解析器不可达（%v），系统解析器也失败（%v）；请确认已添加解析并等待生效", host, lastErr, err)
		}
		return fmt.Errorf("查询 %s 的 TXT 记录失败: %v（请确认已添加解析并等待生效）", host, err)
	}
	for _, t := range txts {
		if t == want {
			return nil
		}
	}
	return fmt.Errorf("未在 %s 查到期望的 TXT 记录值（请确认已添加解析并等待其生效）", host)
}

// dnsTXTLookup is the hook ConfirmManualDNSOrder uses for the pre-trigger
// DNS sanity check. It is a variable so tests can stub it (the fake test CA
// has no real DNS).
var dnsTXTLookup = checkDNSTXT

// ConfirmManualDNSOrder triggers the DNS-01 challenges of a pending order,
// waits for the CA to validate them, finalizes the order and stores the
// certificate. It may be retried from a non-terminal error state (records are
// unchanged, so the administrator does not need to re-provision them); a
// terminal error means the CA already gave a final verdict on this order and
// a fresh order must be started instead.
func (h *Hub) ConfirmManualDNSOrder(id string) (*Certificate, error) {
	p, clog, err := h.prepareConfirmManualDNSOrder(id)
	if err != nil {
		return nil, err
	}
	return h.runConfirmManualDNSOrder(id, p, clog)
}

// StartConfirmManualDNSOrder synchronously validates and transitions the pending
// order to ManualOrderVerifying with its live log registered, then runs the CA
// validation in the background.
func (h *Hub) StartConfirmManualDNSOrder(id string) error {
	p, clog, err := h.prepareConfirmManualDNSOrder(id)
	if err != nil {
		return err
	}
	go func() {
		if _, err := h.runConfirmManualDNSOrder(id, p, clog); err != nil {
			h.log.Warn("manual dns-01 confirmation failed", "id", id, "err", err)
		}
	}()
	return nil
}

func (h *Hub) prepareConfirmManualDNSOrder(id string) (*PendingOrder, *certLogger, error) {
	if !validPendingID(id) {
		return nil, nil, ErrManualOrderNotFound
	}
	h.mu.Lock()
	p, err := h.loadPending(id)
	if err != nil {
		h.mu.Unlock()
		if os.IsNotExist(err) {
			return nil, nil, ErrManualOrderNotFound
		}
		return nil, nil, err
	}
	if time.Now().After(p.ExpiresAt) {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w：手动签发任务已过期，请重新发起", ErrManualOrderInvalidState)
	}
	if p.Status == ManualOrderVerifying {
		h.mu.Unlock()
		return nil, nil, ErrManualOrderVerifying
	}
	if p.Status != ManualOrderAwaitingDNS && p.Status != ManualOrderError {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w：任务当前状态为 %s", ErrManualOrderInvalidState, manualOrderStatusLabel(p.Status))
	}
	if p.Status == ManualOrderError && p.Terminal {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w：CA 已对该订单作出终态判定（验证不通过），请重新发起签发", ErrManualOrderInvalidState)
	}
	p.Status = ManualOrderVerifying
	p.Error = ""
	p.Terminal = false
	if err := h.savePendingLocked(p); err != nil {
		h.mu.Unlock()
		return nil, nil, err
	}
	h.mu.Unlock()

	clog := newCertLogger(id, h.log)
	h.RegisterLiveLog(id, clog)
	return p, clog, nil
}

func (h *Hub) runConfirmManualDNSOrder(id string, p *PendingOrder, clog *certLogger) (*Certificate, error) {
	defer h.UnregisterLiveLog(id)
	h.acmeMu.Lock()
	defer h.acmeMu.Unlock()

	clog.Logf("挑战呈现", "开始手动 DNS-01 验证确认: 订单ID=%s, 包含域名: %s", id, strings.Join(p.Identifiers, ", "))

	// fail records the error on the pending order. terminal=false means the
	// same order may be confirmed again (nothing was sent to the CA, or the
	// failure was transient); terminal=true means the CA already reached a
	// final verdict on this order and it must not be retried. A failed
	// reissue confirm also releases the target record's in-flight marker,
	// but only when this confirm set it (heldRenewing) — never clobber a
	// renewal that was already running when confirm was refused.
	heldRenewing := false
	fail := func(msg string, err error, terminal bool) (*Certificate, error) {
		full := msg
		if err != nil {
			full = msg + ": " + err.Error()
		}
		clog.Warnf("CA验证", "手动验证失败: %s", full)
		_ = h.SaveCertLog(id, clog.String())
		h.mu.Lock()
		if cur, lerr := h.loadPending(id); lerr == nil {
			cur.Status = ManualOrderError
			cur.Error = full
			cur.Terminal = terminal
			_ = h.savePendingLocked(cur)
		}
		if heldRenewing && p.CertID != "" {
			if c, ok := h.certs[p.CertID]; ok {
				c.Renewing = false
				_ = h.saveCertsLocked()
			}
		}
		h.mu.Unlock()
		h.log.Warn("manual dns-01 order failed", "id", id, "err", full, "terminal", terminal)
		return nil, fmt.Errorf("%s", full)
	}

	// A reissue order stores into an existing record: hold Renewing for
	// the finalize so a concurrent renewal cannot land after this one
	// and silently undo it. The flag is released by fail() on every error
	// path below and by storeResult's rebuild on success, so it can never
	// stick if the order is abandoned or the target deleted.
	if p.CertID != "" {
		h.mu.Lock()
		target, ok := h.certs[p.CertID]
		if !ok {
			h.mu.Unlock()
			return fail("目标证书已被删除，请重新发起签发", nil, true)
		}
		if target.Renewing {
			h.mu.Unlock()
			return fail("该证书正在续期中，请等待续期完成后再确认验证", nil, false)
		}
		target.Renewing = true
		heldRenewing = true
		_ = h.saveCertsLocked()
		h.mu.Unlock()
	}

	// Sanity check first: every expected TXT value must be visible before
	// any challenge is triggered. Read per-authz ExpectedTXT directly so
	// orders sharing a base domain (*.example.com + example.com) check both
	// distinct TXT values instead of overwriting one in a domain-keyed map.
	for i, az := range p.Authz {
		host := dns01RecordHost(az.IdentifierValue)
		want := az.ExpectedTXT
		if want == "" && i < len(p.Records) && p.Records[i].Host == host {
			want = p.Records[i].Value
		}
		if want == "" {
			for _, r := range p.Records {
				if r.Host == host {
					want = r.Value
					break
				}
			}
		}
		clog.Logf("挑战呈现", "执行本地 DNS TXT 解析预检: %s (期望值: %s)...", host, want)
		if err := dnsTXTLookup(host, want); err != nil {
			clog.Warnf("挑战呈现", "本地 DNS TXT 记录预检未通过: %v", err)
			return fail("DNS 预检查未通过（尚未通知 CA，不会消耗验证机会）", err, false)
		}
		clog.Logf("挑战呈现", "本地 DNS TXT 记录预检命中: %s", host)
	}

	client, accountKey, acc, err := h.manualClient(p.AccountID, clog)
	if err != nil {
		return fail("ACME 账户准备失败", err, false)
	}

	// Trigger every pending challenge, skipping authorizations already valid
	// (e.g. when retrying a multi-domain order after an earlier partial pass).
	for _, az := range p.Authz {
		if curAuthz, ferr := client.fetchAuthorization(az.URL, accountKey); ferr == nil && curAuthz.Status == "valid" {
			clog.Logf("CA验证", "域名 %q 授权已生效 (status=valid)，跳过重复触发", az.IdentifierValue)
			continue
		}
		clog.Logf("CA验证", "通知 CA 开始验证 DNS-01 挑战: %s (URL=%s)", az.IdentifierValue, az.ChallengeURL)
		_, err := client.triggerChallenge(az.ChallengeURL, accountKey)
		if err != nil {
			return fail(fmt.Sprintf("通知 CA 验证 %q 失败", az.IdentifierValue), err, false)
		}
		if err := client.pollAuthorizationWithTimeout(az.URL, accountKey, caAuthzPollTimeout); err != nil {
			// An invalid/expired authorization is a terminal CA verdict: the
			// order is dead and must be recreated. A timeout is transient —
			// the authorization may still flip to valid, so retrying is safe.
			terminal := strings.Contains(err.Error(), "authorization invalid") ||
				strings.Contains(err.Error(), "authorization expired")
			msg := fmt.Sprintf("CA 验证 %q 未通过（请检查 TXT 解析是否已全球生效）", az.IdentifierValue)
			if terminal {
				msg = fmt.Sprintf("CA 已判定 %q 验证失败，该订单不可再用，请重新发起签发", az.IdentifierValue)
			}
			return fail(msg, err, terminal)
		}
		clog.Logf("CA验证", "域名 %q CA 验证通过", az.IdentifierValue)
	}

	// Re-fetch the order, wait until ready, finalize, download.
	body, err := client.postAsGet(p.OrderURL, client.kid, accountKey)
	if err != nil {
		return fail("查询订单状态失败", err, false)
	}
	var order acmeOrder
	if err := json.Unmarshal(body, &order); err != nil {
		return fail("解析订单状态失败", err, false)
	}
	if order.Finalize == "" {
		order.Finalize = p.FinalizeURL
	}
	if err := client.waitOrderReady(p.OrderURL, &order, accountKey); err != nil {
		// The order went invalid while waiting: terminal, start over.
		return fail("等待订单就绪失败", err, true)
	}
	certPEM, keyPEM, notBefore, notAfter, issuer, err := client.finalizeOrder(p.OrderURL, &order, accountKey, p.Identifiers)
	if err != nil {
		// Finalize state is uncertain after a transport error; the safe
		// choice is a fresh order rather than guessing.
		return fail("签发证书失败", err, true)
	}
	if issuer == "" {
		issuer = acc.Name
	}
	// A reissue order stores back into its target record, preserving the
	// record's auto-renew setting (the edit never touches it). A fresh
	// manual issuance stays non-auto-renewing: the renewal loop's
	// automatic challenges are exactly what the administrator bypassed by
	// choosing the manual two-phase flow — auto-renew would only fail
	// repeatedly. Leave AutoRenew off; the alert monitor reminds before expiry.
	certID := p.CertID
	autoRenew := false
	if certID != "" {
		if c, ok := h.Get(certID); ok {
			autoRenew = c.AutoRenew
		} else {
			// The target was deleted while the order waited: never
			// resurrect it under a fresh id.
			return fail("目标证书已被删除，请重新发起签发", nil, true)
		}
	} else {
		certID = "crt_" + randomHex(8)
	}
	if err := h.storeResult(certID, acc.ID, p.Identifiers, certPEM, keyPEM, notBefore, notAfter, issuer, autoRenew); err != nil {
		// The certificate was issued but could not be stored locally; the
		// order is consumed, so a fresh order is required.
		return fail("保存证书失败", err, true)
	}
	clog.Logf("完成入库", "手动验证证书已成功入库: ID=%s, 有效期至 %s", certID, notAfter.Format("2006-01-02 15:04:05"))
	h.notifyRenewed(certID)
	_ = h.SaveCertLog(id, clog.String())
	_ = h.SaveCertLog(certID, clog.String())

	h.mu.Lock()
	if cur, lerr := h.loadPending(id); lerr == nil {
		cur.Status = ManualOrderDone
		cur.Error = ""
		cur.CertID = certID
		_ = h.savePendingLocked(cur)
	}
	h.mu.Unlock()
	h.log.Info("manual dns-01 order completed", "id", id, "cert", certID)
	c, _ := h.Get(certID)
	return c, nil
}

// CancelManualDNSOrder discards a pending order that is no longer needed.
// The CA-side order simply expires; already-provisioned TXT records can be
// removed by the administrator at their DNS provider.
func (h *Hub) CancelManualDNSOrder(id string) error {
	if !validPendingID(id) {
		return fmt.Errorf("手动签发任务不存在或已过期")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	p, err := h.loadPending(id)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("手动签发任务不存在或已过期")
		}
		return err
	}
	if p.Status == ManualOrderVerifying {
		return fmt.Errorf("任务正在验证中，请稍候")
	}
	if err := os.Remove(h.pendingPath(id)); err != nil {
		return err
	}
	_ = os.Remove(h.certLogFile(id))
	return nil
}

func manualOrderStatusLabel(status string) string {
	switch status {
	case ManualOrderAwaitingDNS:
		return "等待添加 DNS 解析"
	case ManualOrderVerifying:
		return "CA 验证中"
	case ManualOrderDone:
		return "已完成"
	case ManualOrderError:
		return "验证失败"
	default:
		return status
	}
}
