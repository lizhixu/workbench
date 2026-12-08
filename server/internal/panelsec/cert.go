package panelsec

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
}

// NewCertProvider creates a dynamic certificate provider.
func NewCertProvider(st *settings.Store, hub *cert.Hub, fallback *tls.Certificate, log *slog.Logger) *CertProvider {
	if log == nil {
		log = slog.Default()
	}
	return &CertProvider{
		settings:     st,
		certHub:      hub,
		fallbackCert: fallback,
		log:          log,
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
	if c == nil && serverName != "" {
		c, _ = cp.certHub.FindByDomain(serverName)
	}
	if c == nil && sec.PanelDomain != "" {
		c, _ = cp.certHub.FindByDomain(sec.PanelDomain)
	}
	// The arbitrary first-certificate fallback only applies when no domain
	// is bound. With a domain bound, serving an unrelated certificate would
	// make TLS fail with a hostname mismatch anyway — better to fail the
	// handshake explicitly (or use the static/self-signed fallback pair) than
	// to serve a certificate that can never validate for the bound host.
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

// HasActiveCert reports whether panel SSL is enabled with a valid, currently
// effective configured certificate (never counting the ephemeral self-signed
// fallback). Used by DomainMiddleware to keep direct IP access open in grace
// mode until a real certificate is ready.
func (cp *CertProvider) HasActiveCert() bool {
	if cp == nil || cp.settings == nil {
		return false
	}
	sec := cp.settings.PanelSecurity()
	if !sec.SSLEnabled {
		return false
	}
	key, certPEM, keyPEM, err := cp.resolveMaterial(sec, "")
	if err != nil {
		return false
	}
	_, nb, na, err := cp.loadAndCacheCert(key, certPEM, keyPEM)
	if err != nil || na.IsZero() {
		return false
	}
	now := time.Now()
	return now.After(nb) && now.Before(na)
}

func (cp *CertProvider) getOrGenerateSelfSigned(host string) (*tls.Certificate, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		host = "localhost"
	}

	now := time.Now()
	cp.mu.RLock()
	if cp.selfSignedKey == host && cp.selfSignedCert != nil && now.Add(24*time.Hour).Before(cp.selfSignedExp) {
		c := cp.selfSignedCert
		cp.mu.RUnlock()
		return c, nil
	}
	cp.mu.RUnlock()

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
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              exp,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	if ip := net.ParseIP(host); ip != nil {
		if !ip.Equal(net.ParseIP("127.0.0.1")) {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		}
	} else if !strings.EqualFold(host, "localhost") {
		tmpl.DNSNames = append(tmpl.DNSNames, host)
	}

	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("create fallback certificate: %w", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}

	cp.mu.Lock()
	cp.selfSignedKey = host
	cp.selfSignedCert = &cert
	cp.selfSignedExp = exp
	cp.mu.Unlock()

	cp.log.Info("serving ephemeral self-signed TLS fallback certificate", "host", host)
	return &cert, nil
}

func (cp *CertProvider) fallbackOrSelfSigned(panelDomain string, hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cp.fallbackCert != nil {
		return cp.fallbackCert, nil
	}
	host := strings.TrimSpace(panelDomain)
	if host == "" && hello != nil {
		host = strings.TrimSpace(hello.ServerName)
	}
	return cp.getOrGenerateSelfSigned(host)
}

// GetCertificate implements the tls.Config.GetCertificate callback.
func (cp *CertProvider) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if cp.settings == nil {
		return cp.fallbackOrSelfSigned("", hello)
	}

	sec := cp.settings.PanelSecurity()
	if !sec.SSLEnabled {
		return cp.fallbackOrSelfSigned(sec.PanelDomain, hello)
	}

	serverName := ""
	if hello != nil {
		serverName = hello.ServerName
	}
	key, certPEM, keyPEM, err := cp.resolveMaterial(sec, serverName)
	if err != nil {
		return cp.fallbackOrSelfSigned(sec.PanelDomain, hello)
	}

	parsed, _, _, err := cp.loadAndCacheCert(key, certPEM, keyPEM)
	if err != nil {
		cp.log.Error("failed to parse panel TLS certificate", "err", err)
		return cp.fallbackOrSelfSigned(sec.PanelDomain, hello)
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
		// The arbitrary first-certificate fallback only applies when no domain
		// is bound. With a domain bound, serving an unrelated certificate would
		// make TLS fail with a hostname mismatch anyway — better to fail the
		// handshake explicitly (or use the static fallback pair) than to serve
		// a certificate that can never validate for the bound host.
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
