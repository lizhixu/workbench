package panelsec

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"watchman/server/internal/cert"
	"watchman/server/internal/settings"

	"github.com/gin-gonic/gin"
)

func genCertPair(t *testing.T, dnsNames ...string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: dnsNames[0]},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(30 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDer, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}))
	return certPEM, keyPEM
}

func TestDomainMiddlewareAllowsPrimaryAndExtraDomains(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := newTestSettings(t)
	certPEM, keyPEM := genCertPair(t, "panel.example.com")
	setSys(t, st, map[string]any{
		"security.panel_domain":        "panel.example.com",
		"security.panel_extra_domains": "cf1.example.com,cf2.example.com",
		"security.panel_ssl_enabled":   true,
		"security.panel_ssl_mode":      "custom",
		"security.panel_ssl_cert_pem":  certPEM,
		"security.panel_ssl_key_pem":   keyPEM,
	})
	cp := NewCertProvider(st, nil, nil, nil)
	g := NewGuard(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	g.SetCertStateCheck(cp.CertState)

	r := gin.New()
	r.Use(g.DomainMiddleware())
	r.GET("/ok", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	for _, tc := range []struct {
		host string
		want int
	}{
		{"panel.example.com:18789", http.StatusOK},
		{"cf1.example.com:18789", http.StatusOK},
		{"CF2.EXAMPLE.COM", http.StatusOK},
		{"127.0.0.1:18789", http.StatusOK},
		{"1.2.3.4:18789", http.StatusForbidden},
		{"evil.example.com", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		req.Host = tc.host
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("host %q status = %d, want %d", tc.host, w.Code, tc.want)
		}
	}
}

func TestCertProviderSNIMultiDomainAndCoverage(t *testing.T) {
	st := newTestSettings(t)
	hub, err := cert.NewHub(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	primaryPEM, primaryKey := genCertPair(t, "panel.example.com")
	cf1PEM, cf1Key := genCertPair(t, "cf1.example.com")
	cPrimary, err := hub.Import([]byte(primaryPEM), []byte(primaryKey))
	if err != nil {
		t.Fatalf("Import primary: %v", err)
	}
	cCF1, err := hub.Import([]byte(cf1PEM), []byte(cf1Key))
	if err != nil {
		t.Fatalf("Import cf1: %v", err)
	}

	if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain":        json.RawMessage(`"panel.example.com"`),
		"security.panel_extra_domains": json.RawMessage(`"cf1.example.com,cf2.example.com"`),
		"security.panel_ssl_enabled":   json.RawMessage("true"),
		"security.panel_ssl_mode":      json.RawMessage(`"cert_center"`),
		"security.panel_ssl_cert_id":   json.RawMessage(`"` + cPrimary.ID + `"`),
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	cp := NewCertProvider(st, hub, nil, nil)

	// Primary SNI -> primary cert.
	gotPrimary, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: "panel.example.com"})
	if err != nil || gotPrimary.Leaf == nil || gotPrimary.Leaf.VerifyHostname("panel.example.com") != nil {
		t.Fatalf("primary SNI failed: %v", err)
	}
	// Extra SNI covered by separate cert -> that cert.
	gotCF1, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: "cf1.example.com"})
	if err != nil || gotCF1.Leaf == nil || gotCF1.Leaf.VerifyHostname("cf1.example.com") != nil {
		t.Fatalf("cf1 SNI failed: %v", err)
	}
	// Uncovered extra SNI -> multi-SAN self-signed covering all domains.
	gotCF2, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: "cf2.example.com"})
	if err != nil {
		t.Fatalf("cf2 fallback failed: %v", err)
	}
	leafCF2, err := x509.ParseCertificate(gotCF2.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"panel.example.com", "cf1.example.com", "cf2.example.com"} {
		if err := leafCF2.VerifyHostname(d); err != nil {
			t.Errorf("self-signed fallback missing %s: %v", d, err)
		}
	}
	// Attacker SNI must never appear in fallback.
	gotAttacker, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: "attacker.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	leafAtk, _ := x509.ParseCertificate(gotAttacker.Certificate[0])
	if leafAtk.VerifyHostname("attacker.example.com") == nil {
		t.Fatal("attacker SNI leaked into self-signed fallback")
	}

	cov := cp.InspectDomainCoverage()
	if len(cov) != 3 {
		t.Fatalf("coverage len = %d, want 3", len(cov))
	}
	if !cov[0].Primary || !cov[0].Covered || cov[0].CertID != cPrimary.ID {
		t.Errorf("primary coverage = %+v", cov[0])
	}
	if cov[1].Primary || !cov[1].Covered || cov[1].CertID != cCF1.ID {
		t.Errorf("cf1 coverage = %+v", cov[1])
	}
	if cov[2].Primary || cov[2].Covered {
		t.Errorf("cf2 coverage = %+v, want uncovered", cov[2])
	}
}
