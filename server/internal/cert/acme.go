package cert

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// marshalJSON/unmarshalJSON are tiny indirections so the hub file does not
// import encoding/json twice with different needs; kept here for symmetry.
func marshalJSON(v any) ([]byte, error)   { return json.MarshalIndent(v, "", "  ") }
func unmarshalJSON(b []byte, v any) error { return json.Unmarshal(b, v) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	const hexDigits = "0123456789abcdef"
	out := make([]byte, 0, n*2)
	for _, v := range b {
		out = append(out, hexDigits[v>>4], hexDigits[v&0x0f])
	}
	return string(out)
}

// identifierType classifies an ACME identifier per RFC 8738: IP literals use
// the "ip" type, everything else is a "dns" name.
func identifierType(v string) string {
	if net.ParseIP(strings.TrimSpace(v)) != nil {
		return "ip"
	}
	return "dns"
}

// acmeError extracts the error detail from an RFC 8555 problem JSON response.
func acmeError(action string, status int, body []byte) error {
	var prob struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &prob) == nil && prob.Detail != "" {
		if prob.Type != "" {
			return fmt.Errorf("%s: status %d (%s): %s", action, status, prob.Type, prob.Detail)
		}
		return fmt.Errorf("%s: status %d: %s", action, status, prob.Detail)
	}
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 300 {
		snippet = snippet[:300]
	}
	if snippet != "" {
		return fmt.Errorf("%s: status %d %s", action, status, snippet)
	}
	return fmt.Errorf("%s: status %d", action, status)
}

// http01Challenge serves ACME HTTP-01 responses for the duration of an
// issuance. Public CAs only validate http-01 on port 80, so the listener is
// bound briefly (challenge lifetime) and released afterwards; it is only
// needed for "ip" identifiers (e.g. Let's Encrypt IP certificates), which
// cannot use DNS-01 without control of reverse DNS.
type http01Challenge struct {
	mu     sync.Mutex
	values map[string]string // token -> keyAuthorization

	// addr is the listen address; defaults to ":80" (the only port public
	// CAs validate http-01 on). Tests may override it.
	addr string

	ln  net.Listener
	srv *http.Server
}

func (h *http01Challenge) start() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ln != nil {
		return nil
	}
	addr := h.addr
	if addr == "" {
		addr = ":80"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("http-01 验证需要临时监听 80 端口: %w", err)
	}
	h.values = make(map[string]string)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/acme-challenge/", func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")
		h.mu.Lock()
		v, ok := h.values[token]
		h.mu.Unlock()
		if !ok || token == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, v)
	})
	// Capture the server in a local: the Serve goroutine must not read h.srv,
	// which stop() may nil concurrently (e.g. when a pinned challenge
	// preference fails fast right after the listener was probed).
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	h.srv = srv
	h.ln = ln
	go func() {
		_ = srv.Serve(ln) // closed by stop()
	}()
	return nil
}

func (h *http01Challenge) present(token, keyAuthz string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.values == nil {
		h.values = make(map[string]string)
	}
	h.values[token] = keyAuthz
	// Also publish to the shared registry: when the panel's own :80 listener
	// answers the challenge path (start() failed because the panel holds the
	// port), it serves this token from there.
	setSharedHTTP01Token(token, keyAuthz)
}

func (h *http01Challenge) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.srv != nil {
		_ = h.srv.Close()
		h.srv = nil
	}
	h.ln = nil
	// Belt-and-suspenders for error paths that skip a per-challenge cleanup:
	// drop any token this instance left in the shared registry. Issuance flows
	// hold acmeMu for their whole run, so no concurrent issuance owns shared
	// tokens at this point.
	for token := range h.values {
		clearSharedHTTP01Token(token)
	}
	h.values = nil
}

// dnsMngChallenge implements the DNS-01 challenge by delegating TXT record
// creation/removal to a dns-mng instance (sibling project) which already
// knows which provider account owns each domain. It satisfies challengeSolver.
type dnsMngChallenge struct {
	baseURL            string
	username, password string
	http               *http.Client
	log                *slog.Logger
}

func (d *dnsMngChallenge) call(path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(d.baseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(d.username, d.password)
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("dns-mng %s: %d %s", path, resp.StatusCode, string(snippet))
	}
	return nil
}

// presentTXT creates the _acme-challenge TXT record for fqdn.
//
// It deliberately sends no ttl: dns-mng maps a zero/absent TTL to the
// provider's own default (tencentcloud 600, cloudflare 1 = auto, huaweicloud
// 300, desec 3600, ...). A hardcoded value cannot be valid for every provider
// — 300 was rejected by Tencent DNSPod with
// "LimitExceeded.RecordTtlLimit: 记录的TTL值超出了限制" because its free tier
// has a 600s floor. The CA validates against the authoritative nameserver, so
// the provider default is also safe for propagation.
func (d *dnsMngChallenge) presentTXT(fqdn, value string) error {
	return d.call("/api/acme/dns01/present", map[string]any{
		"fqdn":  fqdn,
		"value": value,
	})
}

// cleanupTXT removes the TXT record after validation.
func (d *dnsMngChallenge) cleanupTXT(fqdn, value string) error {
	return d.call("/api/acme/dns01/cleanup", map[string]any{
		"fqdn":  fqdn,
		"value": value,
	})
}

// acmeClient is a minimal RFC 8555 client supporting the DNS-01 and HTTP-01
// flows: account creation, new-order, authorization challenges, finalize,
// download. DNS identifiers use DNS-01 (delegated to dns-mng); IP
// identifiers (RFC 8738) use HTTP-01 served on port 80.
type acmeClient struct {
	directoryURL string
	email        string
	eabKeyID     string
	eabHMACKey   string
	http         *http.Client
	log          *slog.Logger
	clog         *certLogger

	// directory cache
	dir      map[string]string
	profiles map[string]struct{}
	kid      string
}

func (a *acmeClient) logStage(stage, msg string) {
	if a.clog != nil {
		a.clog.Log(stage, msg)
	}
}

func (a *acmeClient) logStagef(stage, format string, args ...any) {
	if a.clog != nil {
		a.clog.Logf(stage, format, args...)
	}
}

func (a *acmeClient) warnStage(stage, msg string) {
	if a.clog != nil {
		a.clog.Warn(stage, msg)
	}
}

func (a *acmeClient) warnStagef(stage, format string, args ...any) {
	if a.clog != nil {
		a.clog.Warnf(stage, format, args...)
	}
}

type acmeAccount struct {
	Status string `json:"status"`
	Kid    string `json:"-"`
	Orders string `json:"orders"`
}

func (a *acmeClient) directory() (map[string]string, error) {
	if a.dir != nil {
		return a.dir, nil
	}
	// The directory itself is a plain GET, no signing.
	resp, err := a.http.Get(a.directoryURL)
	if err != nil {
		return nil, fmt.Errorf("acme directory: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("acme directory read: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("acme directory: status %d", resp.StatusCode)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("acme directory parse: %w", err)
	}
	// The directory may contain non-string values (e.g. the "meta" object);
	// only the endpoint URLs (strings) are needed in dir, while meta.profiles
	// tells us which ACME order profiles (e.g. "shortlived") this CA offers.
	dir := make(map[string]string, len(raw))
	for k, v := range raw {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			dir[k] = s
		}
	}
	var profiles map[string]struct{}
	if metaRaw, ok := raw["meta"]; ok {
		var meta struct {
			Profiles map[string]string `json:"profiles"`
		}
		if err := json.Unmarshal(metaRaw, &meta); err == nil && len(meta.Profiles) > 0 {
			profiles = make(map[string]struct{}, len(meta.Profiles))
			for name := range meta.Profiles {
				profiles[name] = struct{}{}
			}
		}
	}
	for _, key := range []string{"newNonce", "newAccount", "newOrder"} {
		if dir[key] == "" {
			return nil, fmt.Errorf("acme directory: missing %q endpoint", key)
		}
	}
	a.dir = dir
	a.profiles = profiles
	return dir, nil
}

func (a *acmeClient) supportsProfile(name string) bool {
	if a.profiles == nil {
		return false
	}
	_, ok := a.profiles[name]
	return ok
}

// isProfileRejectedError reports whether the CA rejected the order's profile
// field (e.g. urn:ietf:params:acme:error:invalidProfile or unrecognized/unsupported profile).
func isProfileRejectedError(body []byte) bool {
	var prob struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &prob); err == nil {
		if strings.EqualFold(prob.Type, "urn:ietf:params:acme:error:invalidProfile") {
			return true
		}
	}
	lower := strings.ToLower(string(body))
	if strings.Contains(lower, "invalidprofile") {
		return true
	}
	if !strings.Contains(lower, "profile") {
		return false
	}
	return strings.Contains(lower, "unrecognized") ||
		strings.Contains(lower, "not supported") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "invalid")
}

// isDefaultProfileRejectsIP reports whether the CA rejected an IP identifier
// because the default profile does not permit IP addresses (e.g. Let's Encrypt
// requiring profile="shortlived" when directory meta.profiles was absent).
func isDefaultProfileRejectsIP(body []byte) bool {
	var prob struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &prob); err != nil {
		return false
	}
	return strings.EqualFold(prob.Type, "urn:ietf:params:acme:error:rejectedIdentifier") &&
		strings.Contains(strings.ToLower(prob.Detail), "profile")
}

// ensureAccount locates or registers the ACME account for the account key.
//
// EAB is a one-off registration credential, not a per-request one: GTS EAB
// keys expire seven days after creation, so re-sending EAB on every issuance
// turns the first renewal of any GTS account into
// "Unknown external account binding (EAB) key" even though the account key
// itself is registered and healthy. The client therefore remembers the
// registered account URL (the RFC 8555 kid) in knownURL and verifies it with
// POST-as-GET; with no cached URL it first asks the CA whether the key is
// already registered (onlyReturnExisting, which needs no EAB) before paying
// for a registration attempt that does require a live EAB key.
func (a *acmeClient) ensureAccount(accountKey crypto.Signer, knownURL string) error {
	// Fail before the network round-trip when the CA's contact policy cannot
	// be satisfied: GTS answers "Accounts must have at least one contact."
	// which reads as an opaque CA fault to the operator.
	if err := ValidateAccountContact(a.directoryURL, a.email); err != nil {
		a.warnStagef("准备账户", "%v", err)
		return err
	}
	a.logStagef("准备账户", "正在获取 ACME 机构 Directory: %s", a.directoryURL)
	dir, err := a.directory()
	if err != nil {
		a.warnStagef("准备账户", "获取 ACME Directory 失败: %v", err)
		return err
	}
	a.logStagef("准备账户", "获取 Directory 成功 (newAccount=%s, newOrder=%s)", dir["newAccount"], dir["newOrder"])

	if knownURL != "" {
		if err := a.useKnownAccount(knownURL, accountKey); err == nil {
			return nil
		} else {
			a.warnStagef("准备账户", "已缓存的账户 URL 不可用 (%v)，改为重新定位账户", err)
		}
	}
	// Some CAs (GTS in particular) validate EAB on every newAccount call,
	// including calls that merely return an account registered earlier. Asking
	// with onlyReturnExisting carries no EAB, so an account whose EAB key has
	// since expired can still be reused instead of failing outright.
	if err := a.locateExistingAccount(accountKey); err == nil {
		return nil
	}

	payload := map[string]any{
		"termsOfServiceAgreed": true,
	}
	// RFC 8555 §7.3 makes contact optional; Let's Encrypt even rejects
	// addresses whose domain lacks a valid public suffix (the historically
	// seeded admin@watchman.local), so omit the field when no usable email is
	// configured. CAs that do require it (GTS) are rejected earlier by
	// ValidateAccountContact with an actionable message.
	if email := strings.TrimSpace(a.email); email != "" {
		payload["contact"] = []string{"mailto:" + email}
	}
	if a.eabKeyID != "" && a.eabHMACKey != "" {
		a.logStagef("准备账户", "已配置 EAB (External Account Binding) 外部绑定: KeyID=%s", a.eabKeyID)
		eabJWS, err := computeEAB(dir["newAccount"], a.eabKeyID, a.eabHMACKey, accountKey.Public())
		if err != nil {
			a.warnStagef("准备账户", "计算 EAB 签名失败: %v", err)
			return fmt.Errorf("compute EAB: %w", err)
		}
		payload["externalAccountBinding"] = eabJWS
	}
	a.logStagef("准备账户", "向 CA 注册或加载账户 (Email=%s)...", a.email)
	body, location, status, err := a.jwsRequest(dir["newAccount"], payload, "", accountKey, true)
	if err != nil {
		a.warnStagef("准备账户", "ACME 账户请求失败: %v", err)
		return err
	}
	if status/100 != 2 {
		acmeErr := acmeError("newAccount", status, body)
		a.warnStagef("准备账户", "ACME 账户请求被 CA 拒绝: %v", acmeErr)
		return explainEABError(acmeErr)
	}
	if location == "" {
		return fmt.Errorf("newAccount: missing Location")
	}
	a.kid = location
	a.logStagef("准备账户", "ACME 账户就绪 (kid=%s)", a.kid)
	return nil
}

// useKnownAccount revalidates a cached account URL with POST-as-GET. A 2xx
// means the account still exists for this key, so no newAccount round-trip and
// no EAB are needed.
func (a *acmeClient) useKnownAccount(accountURL string, accountKey crypto.Signer) error {
	body, _, status, err := a.jwsRequest(accountURL, nil, accountURL, accountKey, false)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		snippet := string(body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return fmt.Errorf("status %d: %s", status, snippet)
	}
	a.kid = accountURL
	a.logStagef("准备账户", "复用已注册的 ACME 账户 (kid=%s)，本次签发无需 EAB", accountURL)
	return nil
}

// locateExistingAccount asks the CA whether this account key is already
// registered (RFC 8555 §7.3.1 onlyReturnExisting). The request carries no EAB,
// so it succeeds even after the EAB key that originally created the account
// has expired.
func (a *acmeClient) locateExistingAccount(accountKey crypto.Signer) error {
	body, location, status, err := a.jwsRequest(a.dir["newAccount"],
		map[string]any{"onlyReturnExisting": true}, "", accountKey, true)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		// 只打 status 会让「账户确实不存在」与「CA 要求每个 newAccount 都
		// 带 EAB（GTS 对 onlyReturnExisting 也如此）」两种情况在日志里长得
		// 一模一样，排查时只能靠猜。带上 CA 的 problem detail 原文。
		snippet := string(body)
		if len(snippet) > 160 {
			snippet = snippet[:160]
		}
		a.logStagef("准备账户", "账户密钥尚未在 CA 定位到 (status %d: %s)，将使用 EAB 注册新账户", status, strings.TrimSpace(snippet))
		return fmt.Errorf("account not found: status %d: %s", status, snippet)
	}
	if location == "" {
		return fmt.Errorf("onlyReturnExisting: missing Location")
	}
	a.kid = location
	a.logStagef("准备账户", "CA 上已存在该账户密钥对应的账户，直接复用 (kid=%s)，无需 EAB", location)
	return nil
}

// explainEABError turns the CA's opaque EAB rejection into operator guidance.
// GTS (and ZeroSSL) answer "Unknown external account binding (EAB) key" for
// keys that are expired, deleted, or generated in a different environment;
// GTS keys expire seven days after creation.
func explainEABError(err error) error {
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "external account binding") && !strings.Contains(msg, "eab") {
		return err
	}
	return fmt.Errorf("%w\n提示：EAB 凭据无效。Google Trust Services 的 EAB key 自创建起仅 7 天有效，过期、被删除，或与当前 Directory 环境（生产 / 测试）、Google Cloud 项目不匹配都会报此错误。请重新生成 EAB KID 与 HMAC Key 后更新该机构账户；若该账户此前已成功注册过，则无需更新 EAB —— 面板会复用已注册账户，只有首次注册才校验 EAB", err)
}

// obtainCertificate runs order -> authorizations -> finalize -> cert.
// identifiers may mix DNS names and IP literals. Each authorization is
// validated with the usable challenge solvers in preference order (HTTP-01
// first for plain DNS names, DNS-01 for wildcards, HTTP-01 only for IP
// literals). When a solver fails at the CA and another mechanism remains
// usable, the order is retried once with the remaining solvers, because a
// failed challenge poisons its authorization and a fresh order is required
// to fall back. When nothing is left to fall back to — the operator pinned
// the mechanism explicitly (the preference already narrowed the set to one
// solver), or only one mechanism was usable at all — the original failure is
// returned directly; re-ordering with an empty solver set would just burn a
// fresh CA order and bury the real validation error under a meaningless
// "no usable challenge" message.
func (a *acmeClient) obtainCertificate(accountKey crypto.Signer, identifiers []string, solvers *solverSet) (certPEM, keyPEM []byte, notBefore, notAfter time.Time, issuer string, err error) {
	excluded := ""
	for {
		certPEM, keyPEM, notBefore, notAfter, issuer, err =
			a.attemptOrder(accountKey, identifiers, solvers.excluding(excluded))
		if err == nil {
			return certPEM, keyPEM, notBefore, notAfter, issuer, nil
		}
		var cfe *challengeFailedError
		if !errors.As(err, &cfe) || excluded != "" {
			return nil, nil, time.Time{}, time.Time{}, "", err
		}
		if cfe.transient {
			a.warnStagef("挑战选择", "通知 CA 校验时网络失败（未产生 CA 侧判定），保留验证方式不重下单: %v", cfe.err)
			return nil, nil, time.Time{}, time.Time{}, "", err
		}
		if cfe.solverType == "dns-01" {
			if wildcard, ok := firstWildcard(identifiers); ok {
				a.warnStagef("挑战选择", "泛域名 %q 仅支持 DNS-01 验证，DNS-01 失败后无法回退至 HTTP-01，签发终止", wildcard)
				return nil, nil, time.Time{}, time.Time{}, "", err
			}
		}
		if !solvers.excluding(cfe.solverType).hasAny() {
			a.warnStagef("挑战选择", "验证方式 %s 失败，且没有其他可用验证方式可回退，签发终止", cfe.solverType)
			return nil, nil, time.Time{}, time.Time{}, "", err
		}
		excluded = cfe.solverType
		a.log.Warn("order attempt failed, retrying with remaining challenge solvers",
			"failed_solver", cfe.solverType, "identifier", cfe.identifier, "err", cfe.err)
		a.warnStagef("挑战选择", "验证方式 %s 失败，回退尝试剩余可用挑战方式...", cfe.solverType)
	}
}

// acmeOrder is the subset of an RFC 8555 order object the client uses.
type acmeOrder struct {
	Status         string          `json:"status"`
	Authorizations []string        `json:"authorizations"`
	Finalize       string          `json:"finalize"`
	Certificate    string          `json:"certificate"`
	Error          json.RawMessage `json:"error,omitempty"`
}

// authzChallenge is one challenge object offered by the CA for an authorization.
type authzChallenge struct {
	Type  string `json:"type"`
	URL   string `json:"url"`
	Token string `json:"token"`
}

// authorization is the subset of an RFC 8555 authorization object the client uses.
type authorization struct {
	Status     string `json:"status"`
	Identifier struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"identifier"`
	Wildcard   bool             `json:"wildcard,omitempty"`
	Challenges []authzChallenge `json:"challenges"`
}

// createOrder submits a new order and returns its URL and object.
func (a *acmeClient) createOrder(accountKey crypto.Signer, identifiers []string) (string, *acmeOrder, error) {
	a.logStagef("创建订单", "向 CA 提交新证书订单: 包含 %d 个标识符 (%s)", len(identifiers), strings.Join(identifiers, ", "))
	dir, err := a.directory()
	if err != nil {
		return "", nil, err
	}

	// Identifiers for the order.
	idents := make([]map[string]string, 0, len(identifiers))
	hasIP := false
	for _, d := range identifiers {
		t := identifierType(d)
		if t == "ip" {
			hasIP = true
		}
		idents = append(idents, map[string]string{"type": t, "value": d})
	}

	// 1. New order. The order URL is the Location response header, used to
	// poll status below.
	orderReq := map[string]any{
		"identifiers": idents,
	}
	usedShortlived := false
	if hasIP && a.supportsProfile("shortlived") {
		// RFC 8738 / ACME profile draft: Let's Encrypt (and CAs advertising
		// meta.profiles.shortlived) require "profile": "shortlived" for IP
		// address identifiers (see https://letsencrypt.org/docs/profiles/).
		orderReq["profile"] = "shortlived"
		usedShortlived = true
		a.logStage("创建订单", "CA 支持 shortlived profile，IP 证书订单将附带 profile=shortlived")
	}

	body, orderURL, status, err := a.jwsRequest(dir["newOrder"], orderReq, a.kid, accountKey, false)
	if err != nil {
		a.warnStagef("创建订单", "提交订单请求失败: %v", err)
		return "", nil, fmt.Errorf("newOrder: %w", err)
	}
	// Bidirectional profile fallback:
	// - If CA advertised/received shortlived but rejected it (invalidProfile / unsupported), retry without profile.
	// - If we omitted profile (e.g. directory omitted meta.profiles) and CA says default profile rejects IP, retry with shortlived.
	if status/100 != 2 && usedShortlived && isProfileRejectedError(body) {
		a.warnStage("创建订单", "CA 拒绝 shortlived profile，回退为不带 profile 重新提交订单")
		delete(orderReq, "profile")
		body, orderURL, status, err = a.jwsRequest(dir["newOrder"], orderReq, a.kid, accountKey, false)
		if err != nil {
			a.warnStagef("创建订单", "回退提交订单失败: %v", err)
			return "", nil, fmt.Errorf("newOrder: %w", err)
		}
	} else if status/100 != 2 && hasIP && !usedShortlived && isDefaultProfileRejectsIP(body) {
		a.warnStage("创建订单", "CA 默认 profile 不允许 IP 标识符，尝试附带 profile=shortlived 重新提交订单")
		orderReq["profile"] = "shortlived"
		body, orderURL, status, err = a.jwsRequest(dir["newOrder"], orderReq, a.kid, accountKey, false)
		if err != nil {
			a.warnStagef("创建订单", "回退提交订单失败: %v", err)
			return "", nil, fmt.Errorf("newOrder: %w", err)
		}
	}
	if status/100 != 2 {
		acmeErr := acmeError("newOrder", status, body)
		a.warnStagef("创建订单", "CA 拒绝创建订单: %v", acmeErr)
		return "", nil, acmeErr
	}
	var order acmeOrder
	if err := json.Unmarshal(body, &order); err != nil {
		return "", nil, fmt.Errorf("newOrder parse: %w", err)
	}
	if order.Finalize == "" || orderURL == "" {
		return "", nil, fmt.Errorf("order missing finalize/location URL")
	}
	a.logStagef("创建订单", "CA 订单创建成功: URL=%s, 待授权数量=%d", orderURL, len(order.Authorizations))
	return orderURL, &order, nil
}

// fetchAuthorization POST-as-GETs one authorization object.
func (a *acmeClient) fetchAuthorization(authzURL string, accountKey crypto.Signer) (*authorization, error) {
	body, err := a.postAsGet(authzURL, a.kid, accountKey)
	if err != nil {
		return nil, fmt.Errorf("authz fetch: %w", err)
	}
	var authz authorization
	if err := json.Unmarshal(body, &authz); err != nil {
		return nil, fmt.Errorf("authz parse: %w", err)
	}
	return &authz, nil
}

// triggerChallenge asks the CA to validate the challenge (RFC 8555 §7.5.1:
// an empty JSON object acknowledges the challenge).
// triggerChallenge notifies the CA to validate one challenge. rejected reports
// a CA-side refusal (a problem document): the challenge is spent and the
// solver is genuinely unusable. err with rejected=false is a transport-level
// failure — nothing was decided at the CA, so the caller must not treat it as
// "this challenge type does not work" and rebuild the order.
func (a *acmeClient) triggerChallenge(challengeURL string, accountKey crypto.Signer) (rejected bool, err error) {
	body, _, status, err := a.jwsRequest(challengeURL, map[string]any{}, a.kid, accountKey, false)
	if err != nil {
		return false, err
	}
	// RFC 8555 §7.5.1: a successful trigger answers 200 with the updated
	// challenge object. Anything else carries a problem document — polling
	// the authorization afterwards would just run out the clock and report
	// a generic "authorization timeout" that discards the CA's reason.
	if status/100 != 2 {
		return true, acmeError("challenge trigger", status, body)
	}
	return false, nil
}

// waitOrderReady polls the order until its status becomes "ready".
func (a *acmeClient) waitOrderReady(orderURL string, order *acmeOrder, accountKey crypto.Signer) error {
	a.logStagef("提交Finalize", "等待 CA 订单进入就绪状态 (URL=%s, 当前状态=%s)...", orderURL, order.Status)
	deadline := time.Now().Add(5 * time.Minute)
	lastStatus := order.Status
	failures := 0
	for order.Status != "ready" {
		if time.Now().After(deadline) {
			a.warnStagef("提交Finalize", "等待订单就绪超时: %s", order.Status)
			return fmt.Errorf("order timeout: %s", order.Status)
		}
		time.Sleep(3 * time.Second)
		body, _, status, err := a.jwsRequest(orderURL, nil, a.kid, accountKey, false)
		if err != nil {
			// 与 finalizeOrder 同口径：单次抖动重试，连续 5 次拿不到才放弃。
			failures++
			if failures >= 5 {
				return err
			}
			continue
		}
		if status/100 != 2 {
			return acmeError("poll order", status, body)
		}
		failures = 0
		if err := json.Unmarshal(body, order); err != nil {
			return err
		}
		if order.Status != lastStatus {
			a.logStagef("提交Finalize", "订单状态更新: %s", order.Status)
			lastStatus = order.Status
		}
		if order.Status == "invalid" {
			errMsg := "order invalid"
			if len(order.Error) > 0 {
				errMsg = fmt.Sprintf("order invalid: %s", string(order.Error))
			}
			a.warnStagef("提交Finalize", "订单已失效: %s", errMsg)
			return fmt.Errorf("%s", errMsg)
		}
	}
	a.logStage("提交Finalize", "CA 订单已就绪 (ready)，准备提交 CSR")
	return nil
}

// finalizeOrder submits the CSR, waits for the order to become valid and
// downloads the certificate chain.
func (a *acmeClient) finalizeOrder(orderURL string, order *acmeOrder, accountKey crypto.Signer, identifiers []string) (certPEM, keyPEM []byte, notBefore, notAfter time.Time, issuer string, err error) {
	a.logStage("生成CSR", "正在生成 ECDSA P-256 私钥与 PKCS#10 证书签名请求 (CSR)...")
	csrKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.warnStagef("生成CSR", "生成 ECDSA 私钥失败: %v", err)
		return nil, nil, time.Time{}, time.Time{}, "", err
	}
	csrDer, err := makeCSR(csrKey, identifiers)
	if err != nil {
		a.warnStagef("生成CSR", "构造 CSR 失败: %v", err)
		return nil, nil, time.Time{}, time.Time{}, "", err
	}
	csrB64 := base64.RawURLEncoding.EncodeToString(csrDer)
	a.logStagef("生成CSR", "CSR 构造成功，包含标识符: %s", strings.Join(identifiers, ", "))

	a.logStagef("提交Finalize", "向 CA 提交 Finalize 请求: %s", order.Finalize)
	body, _, status, err := a.jwsRequest(order.Finalize, map[string]any{"csr": csrB64}, a.kid, accountKey, false)
	if err != nil {
		a.warnStagef("提交Finalize", "Finalize 请求网络错误: %v", err)
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("finalize: %w", err)
	}
	if status/100 != 2 {
		acmeErr := acmeError("finalize", status, body)
		a.warnStagef("提交Finalize", "Finalize 请求被 CA 拒绝: %v", acmeErr)
		return nil, nil, time.Time{}, time.Time{}, "", acmeErr
	}
	var finOrder struct {
		Status      string          `json:"status"`
		Certificate string          `json:"certificate"`
		Error       json.RawMessage `json:"error,omitempty"`
	}
	_ = json.Unmarshal(body, &finOrder)

	a.logStagef("提交Finalize", "Finalize 提交成功，轮询等待证书签发 (当前状态=%s)...", finOrder.Status)
	// 预算与 waitOrderReady 对齐（同为 5 分钟）：慢 CA 在两者之间不该出现
	// 「订单等得够、证书却等不及」的断崖。
	deadline := time.Now().Add(5 * time.Minute)
	certURL := finOrder.Certificate
	lastStatus := finOrder.Status
	failures := 0
	for {
		if time.Now().After(deadline) {
			a.warnStagef("提交Finalize", "等待证书签发超时: %s", finOrder.Status)
			return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("finalize timeout: %s", finOrder.Status)
		}
		// 只有 status=valid 才是终态。processing 阶段 CA 也可能已经填好
		// certificate 字段，若以「certURL 非空」当完成条件，就会拿着一个
		// 尚未签发的 URL 去下载、或原地空转到超时。
		if certURL == "" || finOrder.Status != "valid" {
			body, _, status, err := a.jwsRequest(orderURL, nil, a.kid, accountKey, false)
			if err != nil {
				// 单次网络抖动不该废掉一个已经 finalize 的订单：连续 5 次
				// （约 15 秒）都拿不到才放弃。
				failures++
				if failures >= 5 {
					return nil, nil, time.Time{}, time.Time{}, "", err
				}
			} else if status/100 != 2 {
				return nil, nil, time.Time{}, time.Time{}, "", acmeError("poll finalize", status, body)
			} else {
				failures = 0
				_ = json.Unmarshal(body, &finOrder)
				certURL = finOrder.Certificate
			}
		}
		if finOrder.Status != lastStatus {
			a.logStagef("提交Finalize", "订单签发状态更新: %s", finOrder.Status)
			lastStatus = finOrder.Status
		}
		if certURL != "" && finOrder.Status == "valid" {
			a.logStagef("提交Finalize", "CA 签发完毕，证书下载地址已就绪: %s", certURL)
			break
		}
		if finOrder.Status == "invalid" {
			errMsg := "finalize invalid"
			if len(finOrder.Error) > 0 {
				errMsg = fmt.Sprintf("finalize invalid: %s", string(finOrder.Error))
			}
			a.warnStagef("提交Finalize", "CA 签发失败: %s", errMsg)
			return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("%s", errMsg)
		}
		time.Sleep(3 * time.Second)
	}

	a.logStagef("下载证书", "从 CA 下载证书链 (URL=%s)...", certURL)
	respBody, err := a.postAsGet(certURL, a.kid, accountKey)
	if err != nil {
		a.warnStagef("下载证书", "下载证书链失败: %v", err)
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("download cert: %w", err)
	}

	block, rest := pem.Decode(respBody)
	if block == nil || block.Type != "CERTIFICATE" {
		a.warnStage("下载证书", "下载内容非有效 PEM 证书格式")
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("cert download: not PEM")
	}
	first, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		a.warnStagef("下载证书", "解析证书公钥失败: %v", err)
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("cert parse: %w", err)
	}

	pemBytes := pem.EncodeToMemory(block)
	if len(rest) > 0 {
		pemBytes = append(pemBytes, rest...)
	}
	keyDer, err := x509.MarshalECPrivateKey(csrKey)
	if err != nil {
		return nil, nil, time.Time{}, time.Time{}, "", err
	}
	keyPem := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer})

	a.logStagef("下载证书", "证书链解析成功: 主体=%s, 颁发者=%s, 有效期=%s ~ %s",
		first.Subject.CommonName, first.Issuer.CommonName,
		first.NotBefore.Format("2006-01-02 15:04:05"), first.NotAfter.Format("2006-01-02 15:04:05"))
	return pemBytes, keyPem, first.NotBefore, first.NotAfter, first.Issuer.CommonName, nil
}

// pendingChallenge tracks a challenge that has been presented and awaits CA validation.
type pendingChallenge struct {
	authzURL   string
	identifier string
	wildcard   bool
	solverType string
	chalURL    string
	isDNS      bool
	dnsFQDN    string
	dnsTXT     string
}

// attemptOrder runs a single order -> authorizations -> finalize -> cert
// pass using the given solvers.
func (a *acmeClient) attemptOrder(accountKey crypto.Signer, identifiers []string, solvers *solverSet) (certPEM, keyPEM []byte, notBefore, notAfter time.Time, issuer string, err error) {
	orderURL, order, err := a.createOrder(accountKey, identifiers)
	if err != nil {
		return nil, nil, time.Time{}, time.Time{}, "", err
	}

	var cleanups []func()
	defer func() {
		if len(cleanups) > 0 {
			a.logStagef("清理挑战", "统一清理 %d 项挑战临时凭据...", len(cleanups))
			for _, cl := range cleanups {
				cl()
			}
		}
	}()

	var authzErr error
	cleanups, authzErr = a.satisfyAuthorizations(order.Authorizations, accountKey, solvers)
	if authzErr != nil {
		return nil, nil, time.Time{}, time.Time{}, "", fmt.Errorf("authorization: %w", authzErr)
	}

	// 3. Poll order until ready.
	if err := a.waitOrderReady(orderURL, order, accountKey); err != nil {
		return nil, nil, time.Time{}, time.Time{}, "", err
	}

	// 4-5. CSR, finalize, download.
	return a.finalizeOrder(orderURL, order, accountKey, identifiers)
}

// challengeRef is one challenge object offered by the CA for an authorization.
type challengeRef struct {
	url   string
	token string
}

// satisfyAuthorizations handles the multi-authorization batch workflow (RFC 8555 best practices):
//  1. Phase 1 & 2 (Preparation & Batch Present): Inspect each authorization, select candidate solver,
//     and call Present so all challenge responses (e.g. multiple TXT records at the same FQDN) coexist.
//  2. Phase 3 (Propagation Check): Verify DNS-01 TXT records on authoritative nameservers before contacting CA.
//  3. Phase 4 (Unified Trigger): Notify CA for all challenges in batch.
//  4. Phase 5 (Unified Poll): Poll each authorization until valid.
//
// The returned cleanups slice holds deferred cleanup functions for all presented challenges;
// the caller must ensure they are called when the order finishes or fails.
func (a *acmeClient) satisfyAuthorizations(authzURLs []string, accountKey crypto.Signer, solvers *solverSet) ([]func(), error) {
	var cleanups []func()
	var pending []*pendingChallenge

	thumbprint, err := keyThumbprint(accountKey)
	if err != nil {
		return cleanups, err
	}

	// Phase 1 & 2: Preparation and Batch Present
	for _, authzURL := range authzURLs {
		a.logStagef("挑战选择", "正在获取授权详情: %s", authzURL)
		authz, err := a.fetchAuthorization(authzURL, accountKey)
		if err != nil {
			a.warnStagef("挑战选择", "获取授权详情失败: %v", err)
			return cleanups, err
		}
		if authz.Status == "valid" {
			a.logStagef("挑战选择", "域名/IP %q 此前已验证通过 (status=valid)，无需重复挑战", authz.Identifier.Value)
			continue
		}

		offered := make(map[string]challengeRef, len(authz.Challenges))
		offeredTypes := make(map[string]bool, len(authz.Challenges))
		for _, ch := range authz.Challenges {
			if _, ok := offered[ch.Type]; !ok {
				offered[ch.Type] = challengeRef{url: ch.URL, token: ch.Token}
				offeredTypes[ch.Type] = true
			}
		}

		candidates := solvers.pickSolvers(authz.Identifier.Type, authz.Identifier.Value, authz.Wildcard, offeredTypes)
		if len(candidates) == 0 {
			var errMsg string
			if authz.Wildcard || strings.HasPrefix(authz.Identifier.Value, "*.") {
				errMsg = fmt.Sprintf("泛域名 %q 只能使用 DNS-01 验证：dns-mng 未配置/未启用，或 CA 未下发 dns-01 挑战（CA 提供: %s）",
					authz.Identifier.Value, strings.Join(sortedKeys(offeredTypes), ", "))
			} else {
				errMsg = fmt.Sprintf("no usable challenge for %s %q (CA offered: %s; available here: %s)",
					authz.Identifier.Type, authz.Identifier.Value,
					strings.Join(sortedKeys(offeredTypes), ", "),
					strings.Join(solvers.availableTypes(), ", "))
			}
			a.warnStage("挑战选择", errMsg)
			return cleanups, fmt.Errorf("%s", errMsg)
		}

		a.logStagef("挑战选择", "域名/IP %q (wildcard=%v): CA 提供挑战 [%s], 本地选用 [%s]",
			authz.Identifier.Value, authz.Wildcard,
			strings.Join(sortedKeys(offeredTypes), ", "),
			candidates[0].Type())

		var presented *pendingChallenge
		var presentErrs []string
		for _, sv := range candidates {
			ref := offered[sv.Type()]
			if ref.token == "" {
				continue
			}
			keyAuthz := ref.token + "." + thumbprint

			switch sv.Type() {
			case "http-01":
				a.logStagef("挑战呈现", "HTTP-01 验证: 注册挑战端点 /.well-known/acme-challenge/%s (80 端口)", ref.token)
			case "dns-01":
				fqdn := dns01RecordHost(authz.Identifier.Value)
				txt := dns01TXTValue(keyAuthz)
				a.logStagef("挑战呈现", "DNS-01 验证: 请求 dns-mng 添加 TXT 记录 %s = %s", fqdn, txt)
			}

			cleanup, err := sv.Present(authz.Identifier.Value, ref.token, keyAuthz)
			if err != nil {
				a.warnStagef("挑战呈现", "挑战方式 %s 呈现失败: %v", sv.Type(), err)
				presentErrs = append(presentErrs, fmt.Sprintf("%s: %v", sv.Type(), err))
				continue
			}
			a.logStagef("挑战呈现", "%s 挑战呈现就绪 (%s)", strings.ToUpper(sv.Type()), authz.Identifier.Value)
			cleanups = append(cleanups, cleanup)

			pc := &pendingChallenge{
				authzURL:   authzURL,
				identifier: authz.Identifier.Value,
				wildcard:   authz.Wildcard,
				solverType: sv.Type(),
				chalURL:    ref.url,
			}
			if sv.Type() == "dns-01" {
				pc.isDNS = true
				pc.dnsFQDN = dns01RecordHost(authz.Identifier.Value)
				pc.dnsTXT = dns01TXTValue(keyAuthz)
			}
			presented = pc
			break
		}
		if presented == nil {
			return cleanups, fmt.Errorf("all challenge solvers failed to present for %q: %s",
				authz.Identifier.Value, strings.Join(presentErrs, "; "))
		}
		pending = append(pending, presented)
	}

	// Phase 3: Authoritative propagation check for DNS-01 challenges.
	var dnsChecks []*pendingChallenge
	for _, pc := range pending {
		if pc.isDNS {
			dnsChecks = append(dnsChecks, pc)
		}
	}
	if len(dnsChecks) > 0 {
		a.logStagef("挑战呈现", "等待 DNS-01 记录在权威域名服务器生效 (共 %d 条记录)...", len(dnsChecks))
		for _, pc := range dnsChecks {
			// 每条记录一份独立预算。共用一个 ctx 时，前面记录（慢服务商、
			// 跨节点同步延迟）会把后面记录的等待窗口吃到只剩几十秒，
			// 最终报的却是「这条记录没传播」，诊断完全误导。
			// One extra interval of margin beyond the propagation budget lets the
			// polling loop always end on its diagnostic timeout message instead of
			// racing a raw context.DeadlineExceeded at the last instant.
			ctx, cancel := context.WithTimeout(context.Background(), dns01PropagationCheckTimeout+30*time.Second)
			a.logStagef("挑战呈现", "正在校验权威 NS 解析: %s TXT %s", pc.dnsFQDN, pc.dnsTXT)
			err := dns01AuthoritativeCheck(ctx, func(format string, args ...any) {
				a.logStagef("挑战呈现", format, args...)
			}, pc.dnsFQDN, pc.dnsTXT)
			cancel()
			if err != nil {
				a.warnStagef("挑战呈现", "DNS 传播校验失败: %v", err)
				// Batch present depends on the DNS backend appending values
				// for a shared FQDN. If it replaces them instead, this
				// record vanishes while a sibling batch record shows up;
				// surface that as a diagnosable hint instead of a bare
				// propagation failure.
				var siblings []string
				for _, other := range dnsChecks {
					if other != pc && other.dnsFQDN == pc.dnsFQDN && other.dnsTXT != pc.dnsTXT {
						siblings = append(siblings, other.dnsTXT)
					}
				}
				if hint := detectReplacement(pc.dnsFQDN, pc.dnsTXT, siblings, lookupAuthoritativeTXTValues); hint != "" {
					a.warnStagef("挑战呈现", "%s", hint)
					return cleanups, fmt.Errorf("DNS 传播校验失败: %w；%s", err, hint)
				}
				return cleanups, fmt.Errorf("DNS 传播校验失败: %w", err)
			}
		}
		a.logStagef("挑战呈现", "DNS-01 全部 TXT 记录已生效（权威 NS 多数命中、公共解析器可见），准备通知 CA 验证")
	}

	// Phase 4: Unified trigger.
	for _, pc := range pending {
		a.logStagef("CA验证", "通知 CA 开始校验 %s 挑战: %s (域名: %s)", strings.ToUpper(pc.solverType), pc.chalURL, pc.identifier)
		rejected, err := a.triggerChallenge(pc.chalURL, accountKey)
		if err != nil {
			a.warnStagef("CA验证", "通知 CA 触发校验失败: %v", err)
			return cleanups, &challengeFailedError{
				solverType: pc.solverType,
				identifier: pc.identifier,
				err:        fmt.Errorf("challenge notify: %w", err),
				// 网络/网关错误在 CA 侧没有产生任何判定，换个验证方式重下单
				// 只会把同一个故障再撞一次、并白白消耗一张订单。
				transient: !rejected,
			}
		}
	}

	// Phase 5: Unified poll for authorization validity.
	for _, pc := range pending {
		a.logStagef("CA验证", "正在等待 CA 确认授权有效: %s (%s)", pc.identifier, pc.authzURL)
		if err := a.pollAuthorization(pc.authzURL, accountKey); err != nil {
			a.warnStagef("CA验证", "CA 校验 %s 未通过: %v", pc.identifier, err)
			return cleanups, &challengeFailedError{
				solverType: pc.solverType,
				identifier: pc.identifier,
				err:        err,
			}
		}
		a.logStagef("CA验证", "域名/IP %q 验证成功，授权已生效", pc.identifier)
	}

	return cleanups, nil
}

// satisfyAuthorization completes one authorization. Kept for single-authorization
// operations and backwards compatibility.
func (a *acmeClient) satisfyAuthorization(authzURL string, accountKey crypto.Signer, solvers *solverSet) error {
	cleanups, err := a.satisfyAuthorizations([]string{authzURL}, accountKey, solvers)
	for _, cl := range cleanups {
		cl()
	}
	return err
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// caAuthzPollTimeout is the deadline for waiting on one CA authorization
// to become valid, shared by the automatic flow and the manual DNS-01
// flow. 10 minutes: the CA validates through its own resolvers, which
// may take minutes to see a fresh TXT record even after the panel's
// authoritative-NS propagation check confirms it (ZeroSSL took longer
// than the old 3-minute deadline on 2026-11-05 while the record was live
// on all authoritative NS — the authorization stayed pending, never
// invalid, until the poll gave up).
const caAuthzPollTimeout = 10 * time.Minute

// pollAuthorization waits until the authorization becomes valid.
func (a *acmeClient) pollAuthorization(authzURL string, accountKey crypto.Signer) error {
	return a.pollAuthorizationWithTimeout(authzURL, accountKey, caAuthzPollTimeout)
}

// pollAuthorizationWithTimeout is pollAuthorization with a custom deadline.
func (a *acmeClient) pollAuthorizationWithTimeout(authzURL string, accountKey crypto.Signer, timeout time.Duration) error {
	a.logStagef("CA验证", "轮询 CA 授权状态 (URL=%s, 最长等待=%s)...", authzURL, timeout)
	deadline := time.Now().Add(timeout)
	lastStatus := ""
	failures := 0
	var lastErr error
	for {
		if time.Now().After(deadline) {
			if failures > 0 && lastErr != nil {
				// 全程失败时把最后一次错误带上，否则只剩一行「授权超时」，
				// 分不清是 CA 一直 pending 还是本地根本连不上 CA。
				a.warnStagef("CA验证", "轮询 CA 授权超时 (%s)，期间 %d 次请求失败，最后一次: %v", timeout, failures, lastErr)
				return fmt.Errorf("authorization timeout: %w", lastErr)
			}
			a.warnStagef("CA验证", "轮询 CA 授权超时 (%s)", timeout)
			return fmt.Errorf("authorization timeout")
		}
		time.Sleep(3 * time.Second)
		body, err := a.postAsGet(authzURL, a.kid, accountKey)
		if err != nil {
			failures++
			lastErr = err
			continue
		}
		// 传输恢复后重新计数，但保留 lastErr 供超时诊断引用。
		failures = 0
		var st struct {
			Status     string `json:"status"`
			Challenges []struct {
				Type  string          `json:"type"`
				Error json.RawMessage `json:"error,omitempty"`
			} `json:"challenges"`
		}
		if json.Unmarshal(body, &st) == nil {
			if st.Status != lastStatus {
				a.logStagef("CA验证", "CA 授权状态更新: %s", st.Status)
				lastStatus = st.Status
			}
			switch st.Status {
			case "valid":
				a.logStage("CA验证", "CA 验证通过，授权状态已变更为 valid")
				return nil
			case "invalid", "expired":
				var chalErr string
				for _, ch := range st.Challenges {
					if len(ch.Error) > 0 {
						chalErr = fmt.Sprintf(" (%s: %s)", ch.Type, string(ch.Error))
						// 502 从临时 HTTP-01 转发 vhost 回来，说明应用主机的
						// Nginx 没能从控制端拿到响应，光看 CA 的 problem JSON
						// 只会看到「No response」+ 502，排查方向无从下手。
						if ch.Type == "http-01" && strings.Contains(string(ch.Error), "status code 502") {
							chalErr += "；502 = 应用主机的临时转发 vhost 访问控制端失败：请确认控制端对外地址的协议/端口/证书与面板实际监听一致、应用主机能连通该地址，且安全入口与域名限制放行 /.well-known/acme-challenge/"
						}
						break
					}
				}
				errStr := fmt.Sprintf("authorization %s%s", st.Status, chalErr)
				a.warnStagef("CA验证", "CA 校验未通过: %s", errStr)
				return fmt.Errorf("%s", errStr)
			}
		}
	}
}
