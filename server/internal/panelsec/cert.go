package panelsec

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"watchman/server/internal/cert"
	"watchman/server/internal/settings"
)

// CertSummary describes metadata of an inspected SSL certificate.
type CertSummary struct {
	Subject       string    `json:"subject"`
	Domains       []string  `json:"domains"`
	Issuer        string    `json:"issuer"`
	NotBefore     time.Time `json:"not_before"`
	NotAfter      time.Time `json:"not_after"`
	DaysRemaining int       `json:"days_remaining"`
	Valid         bool      `json:"valid"`
}

// CertState classifies the panel's formal certificate for the domain guard.
type CertState int

const (
	// CertStateNone: panel SSL was never enabled — anti-lockout grace applies.
	CertStateNone CertState = iota
	// CertStateActive: SSL enabled with a valid certificate covering the domain.
	CertStateActive
	// CertStateInvalid: SSL enabled but the certificate is missing, expired,
	// not yet valid or does not cover the bound domain. Strict mode stays on.
	CertStateInvalid
)

// activeCacheTTL bounds how long a HasActiveCert verdict is reused for the
// same certificate + settings fingerprint (expiry is re-evaluated after it).
const activeCacheTTL = 10 * time.Second

// CertProvider resolves the active panel TLS certificate on demand from
// settings and the certificate hub, caching the parsed certificate in memory.
type CertProvider struct {
	settings *settings.Store
	certHub  *cert.Hub
	log      *slog.Logger

	mu              sync.RWMutex
	cacheKey        string
	cachedCert      *tls.Certificate
	cachedNotBefore time.Time
	cachedNotAfter  time.Time
	fallbackCert    *tls.Certificate
	selfSignedKey   string
	selfSignedCert  *tls.Certificate
	selfSignedExp   time.Time

	activeKey string
	activeVal bool
	activeAt  time.Time

	// genMu serialises self-signed generation so concurrent handshakes
	// produce exactly one certificate; selfSignedLogged is guarded by it.
	genMu            sync.Mutex
	selfSignedLogged map[string]bool
}

// NewCertProvider creates a dynamic certificate provider.
func NewCertProvider(st *settings.Store, hub *cert.Hub, fallback *tls.Certificate, log *slog.Logger) *CertProvider {
	if log == nil {
		log = slog.Default()
	}
	return &CertProvider{
		settings:         st,
		certHub:          hub,
		fallbackCert:     fallback,
		log:              log,
		selfSignedLogged: map[string]bool{},
	}
}

func (cp *CertProvider) resolveMaterial(sec settings.PanelSecurityConfig, serverName string) (key, certPEM, keyPEM string, err error) {
	if sec.SSLMode == "custom" {
		if sec.SSLCertPEM == "" || sec.SSLKeyPEM == "" {
			return "", "", "", errors.New("custom certificate or private key is empty")
		}
		return "custom:" + sec.SSLCertPEM + ":" + sec.SSLKeyPEM, sec.SSLCertPEM, sec.SSLKeyPEM, nil
	}
	if cp.certHub == nil {
		return "", "", "", errors.New("certificate center hub unavailable")
	}

	var c *cert.Certificate
	if sec.SSLCertID != "" {
		c, _ = cp.certHub.Get(sec.SSLCertID)
	}
	// Prefer a certificate that can actually serve right now (validity window
	// covering now + private key present) so an expired/renewal-in-progress
	// record never shadows a good sibling certificate covering the same name.
	if c == nil && serverName != "" {
		c, _ = cp.certHub.FindUsableByDomain(serverName)
	}
	if c == nil && sec.PanelDomain != "" {
		c, _ = cp.certHub.FindUsableByDomain(sec.PanelDomain)
	}
	// The arbitrary first-certificate fallback only applies when no domain
	// is bound. With a domain bound, serving an unrelated certificate would
	// make TLS fail with a hostname mismatch anyway.
	if c == nil && sec.PanelDomain == "" {
		list := cp.certHub.List()
		if len(list) > 0 {
			c, _ = cp.certHub.Get(list[0].ID)
		}
	}
	if c == nil || c.CertPEM == "" || c.KeyPEM == "" {
		return "", "", "", fmt.Errorf("no certificate found for server %q", serverName)
	}
	return "cert_center:" + c.ID + ":" + c.CertPEM + ":" + c.KeyPEM, c.CertPEM, c.KeyPEM, nil
}

func (cp *CertProvider) loadAndCacheCert(key, certPEM, keyPEM string) (*tls.Certificate, time.Time, time.Time, error) {
	cp.mu.RLock()
	if cp.cacheKey == key && cp.cachedCert != nil {
		c := cp.cachedCert
		nb, na := cp.cachedNotBefore, cp.cachedNotAfter
		cp.mu.RUnlock()
		return c, nb, na, nil
	}
	cp.mu.RUnlock()

	parsed, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("invalid certificate pair: %w", err)
	}
	var nb, na time.Time
	if len(parsed.Certificate) > 0 {
		if leaf, perr := x509.ParseCertificate(parsed.Certificate[0]); perr == nil {
			parsed.Leaf = leaf
			nb, na = leaf.NotBefore, leaf.NotAfter
		}
	}

	cp.mu.Lock()
	cp.cacheKey = key
	cp.cachedCert = &parsed
	cp.cachedNotBefore = nb
	cp.cachedNotAfter = na
	cp.mu.Unlock()

	return &parsed, nb, na, nil
}

// activeFingerprint identifies the inputs of a HasActiveCert verdict: the
// relevant settings plus the resolved material (which embeds the cert ID).
func activeFingerprint(sec settings.PanelSecurityConfig, materialKey string, err error) string {
	h := sha256.New()
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	fmt.Fprintf(h, "%s\x00%t\x00%s\x00%s\x00%s\x00%s",
		strings.ToLower(strings.TrimSpace(sec.PanelDomain)), sec.SSLEnabled, sec.SSLMode, sec.SSLCertID, materialKey, errStr)
	return hex.EncodeToString(h.Sum(nil))
}

// HasActiveCert reports whether panel SSL is enabled with a valid, currently
// effective configured certificate that covers the bound panel domain (never
// counting the ephemeral self-signed fallback). The verdict is cached per
// certificate + settings fingerprint for activeCacheTTL.
func (cp *CertProvider) HasActiveCert() bool {
	if cp == nil || cp.settings == nil {
		return false
	}
	sec := cp.settings.PanelSecurity()
	if !sec.SSLEnabled {
		return false
	}
	key, certPEM, keyPEM, err := cp.resolveMaterial(sec, "")
	fp := activeFingerprint(sec, key, err)

	cp.mu.RLock()
	if cp.activeKey == fp && time.Since(cp.activeAt) < activeCacheTTL {
		v := cp.activeVal
		cp.mu.RUnlock()
		return v
	}
	cp.mu.RUnlock()

	v := err == nil && cp.evalActive(sec, key, certPEM, keyPEM)

	cp.mu.Lock()
	cp.activeKey, cp.activeVal, cp.activeAt = fp, v, time.Now()
	cp.mu.Unlock()
	return v
}

func (cp *CertProvider) evalActive(sec settings.PanelSecurityConfig, key, certPEM, keyPEM string) bool {
	parsed, nb, na, err := cp.loadAndCacheCert(key, certPEM, keyPEM)
	if err != nil || na.IsZero() || parsed.Leaf == nil {
		return false
	}
	now := time.Now()
	if !now.After(nb) || !now.Before(na) {
		return false
	}
	if d := strings.TrimSpace(sec.PanelDomain); d != "" {
		if err := parsed.Leaf.VerifyHostname(d); err != nil {
			return false
		}
	}
	return true
}

// CertState classifies the formal certificate for DomainMiddleware: grace
// mode only applies while panel SSL has never been enabled; an enabled but
// broken certificate is CertStateInvalid and keeps strict mode.
func (cp *CertProvider) CertState() CertState {
	if cp == nil || cp.settings == nil {
		return CertStateInvalid
	}
	if !cp.settings.PanelSecurity().SSLEnabled {
		return CertStateNone
	}
	if cp.HasActiveCert() {
		return CertStateActive
	}
	return CertStateInvalid
}

func (cp *CertProvider) cachedSelfSigned(host string) *tls.Certificate {
	cp.mu.RLock()
	defer cp.mu.RUnlock()
	if cp.selfSignedKey == host && cp.selfSignedCert != nil && time.Now().Add(24*time.Hour).Before(cp.selfSignedExp) {
		return cp.selfSignedCert
	}
	return nil
}

// getOrGenerateSelfSigned returns the single in-process self-signed fallback
// for the bound panel domain ("localhost" when unbound). The client SNI is
// never used, so rotating SNI cannot force regeneration.
func (cp *CertProvider) getOrGenerateSelfSigned(panelDomain string) (*tls.Certificate, error) {
	host := strings.ToLower(strings.TrimSpace(panelDomain))
	if host == "" {
		host = "localhost"
	}
	if c := cp.cachedSelfSigned(host); c != nil {
		return c, nil
	}

	cp.genMu.Lock()
	defer cp.genMu.Unlock()
	if c := cp.cachedSelfSigned(host); c != nil {
		return c, nil
	}

	now := time.Now()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate fallback key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		serial = big.NewInt(now.UnixNano())
	}
	exp := now.Add(30 * 24 * time.Hour)
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              exp,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("create fallback certificate: %w", err)
	}
	c := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}

	cp.mu.Lock()
	cp.selfSignedKey = host
	cp.selfSignedCert = c
	cp.selfSignedExp = exp
	cp.mu.Unlock()

	if !cp.selfSignedLogged[host] {
		cp.selfSignedLogged[host] = true
		cp.log.Info("serving ephemeral self-signed TLS fallback certificate", "host", host)
	}
	return c, nil
}

func (cp *CertProvider) fallbackOrSelfSigned(panelDomain string) (*tls.Certificate, error) {
	if cp.fallbackCert != nil {
		return cp.fallbackCert, nil
	}
	return cp.getOrGenerateSelfSigned(panelDomain)
}

// GetCertificate implements the tls.Config.GetCertificate callback.
func (cp *CertProvider) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cp.settings == nil {
		return cp.fallbackOrSelfSigned("")
	}
	sec := cp.settings.PanelSecurity()
	if !sec.SSLEnabled {
		return cp.fallbackOrSelfSigned(sec.PanelDomain)
	}
	serverName := ""
	if hello != nil {
		serverName = hello.ServerName
	}
	key, certPEM, keyPEM, err := cp.resolveMaterial(sec, serverName)
	if err != nil {
		return cp.fallbackOrSelfSigned(sec.PanelDomain)
	}
	parsed, _, _, err := cp.loadAndCacheCert(key, certPEM, keyPEM)
	if err != nil {
		cp.log.Error("failed to parse panel TLS certificate", "err", err)
		return cp.fallbackOrSelfSigned(sec.PanelDomain)
	}
	return parsed, nil
}

// InspectActiveCert inspects and summarizes the currently configured certificate.
func (cp *CertProvider) InspectActiveCert() (*CertSummary, error) {
	if cp.settings == nil {
		return nil, errors.New("settings store not available")
	}
	sec := cp.settings.PanelSecurity()
	if !sec.SSLEnabled {
		return nil, nil
	}

	var certPEM string
	if sec.SSLMode == "custom" {
		certPEM = sec.SSLCertPEM
	} else if cp.certHub != nil {
		var c *cert.Certificate
		if sec.SSLCertID != "" {
			c, _ = cp.certHub.Get(sec.SSLCertID)
		}
		if c == nil && sec.PanelDomain != "" {
			c, _ = cp.certHub.FindByDomain(sec.PanelDomain)
		}
		if c == nil && sec.PanelDomain == "" {
			list := cp.certHub.List()
			if len(list) > 0 {
				c, _ = cp.certHub.Get(list[0].ID)
			}
		}
		if c != nil {
			certPEM = c.CertPEM
		}
	}

	if certPEM == "" {
		if sec.PanelDomain != "" && sec.SSLMode != "custom" {
			return nil, fmt.Errorf("未找到覆盖面板域名 %q 的证书，请重新签发或绑定证书", sec.PanelDomain)
		}
		return nil, errors.New("certificate content not found")
	}

	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		return nil, errors.New("invalid PEM certificate")
	}
	x509Cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse x509 certificate: %w", err)
	}

	now := time.Now()
	remaining := int(time.Until(x509Cert.NotAfter).Hours() / 24)
	valid := now.After(x509Cert.NotBefore) && now.Before(x509Cert.NotAfter)

	domains := make([]string, 0, len(x509Cert.DNSNames)+len(x509Cert.IPAddresses))
	domains = append(domains, x509Cert.DNSNames...)
	for _, ip := range x509Cert.IPAddresses {
		domains = append(domains, ip.String())
	}
	if len(domains) == 0 && x509Cert.Subject.CommonName != "" {
		domains = []string{x509Cert.Subject.CommonName}
	}

	return &CertSummary{
		Subject:       x509Cert.Subject.CommonName,
		Domains:       domains,
		Issuer:        x509Cert.Issuer.CommonName,
		NotBefore:     x509Cert.NotBefore,
		NotAfter:      x509Cert.NotAfter,
		DaysRemaining: remaining,
		Valid:         valid,
	}, nil
}
