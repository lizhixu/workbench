package settings

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"
)

func selfSignedPEM(t *testing.T, dns ...string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dns[0]},
		DNSNames:     dns,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func TestPanelDomainChangeExplicitCertVerification(t *testing.T) {
	coverPEM, coverKey := selfSignedPEM(t, "new.example.com")
	otherPEM, otherKey := selfSignedPEM(t, "other.example.com")
	verifier := func(certID, domain string) error {
		if certID == "crt_cover" && domain == "new.example.com" {
			return nil
		}
		return errors.New("证书不覆盖域名")
	}
	cases := []struct {
		name        string
		items       map[string]json.RawMessage
		wantErr     bool
		wantSSL     bool
		wantMode    string
		wantCertID  string
		wantPEMKept bool
	}{
		{name: "cert_id covers", items: map[string]json.RawMessage{
			"security.panel_domain":      raw(t, "new.example.com"),
			"security.panel_ssl_cert_id": raw(t, "crt_cover"),
		}, wantSSL: true, wantMode: "cert_center", wantCertID: "crt_cover"},
		{name: "cert_id not covering", items: map[string]json.RawMessage{
			"security.panel_domain":      raw(t, "new.example.com"),
			"security.panel_ssl_cert_id": raw(t, "crt_other"),
		}, wantErr: true},
		{name: "custom pem covers", items: map[string]json.RawMessage{
			"security.panel_domain":       raw(t, "new.example.com"),
			"security.panel_ssl_cert_pem": raw(t, coverPEM),
			"security.panel_ssl_key_pem":  raw(t, coverKey),
		}, wantSSL: true, wantMode: "custom", wantPEMKept: true},
		{name: "custom pem not covering", items: map[string]json.RawMessage{
			"security.panel_domain":       raw(t, "new.example.com"),
			"security.panel_ssl_cert_pem": raw(t, otherPEM),
			"security.panel_ssl_key_pem":  raw(t, otherKey),
		}, wantErr: true},
		{name: "no cert keeps grace", items: map[string]json.RawMessage{
			"security.panel_domain": raw(t, "new.example.com"),
		}, wantSSL: false, wantMode: "cert_center"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			s.SetPanelCertVerifier(verifier)
			if err := s.SetMany(ScopeSystem, "", map[string]json.RawMessage{
				"security.panel_domain": raw(t, "old.example.com"),
			}); err != nil {
				t.Fatalf("seed: %v", err)
			}
			err := s.SetMany(ScopeSystem, "", tc.items)
			got := s.PanelSecurity()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if got.PanelDomain != "old.example.com" || got.SSLEnabled || got.SSLCertID != "" || got.SSLCertPEM != "" {
					t.Fatalf("rejected write was persisted: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetMany: %v", err)
			}
			if got.PanelDomain != "new.example.com" || got.SSLEnabled != tc.wantSSL || got.SSLMode != tc.wantMode ||
				got.SSLCertID != tc.wantCertID || (got.SSLCertPEM != "") != tc.wantPEMKept || got.ForceHTTPS {
				t.Fatalf("state mismatch: %+v", got)
			}
		})
	}
}
