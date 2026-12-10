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

func certPEMWindow(t *testing.T, dns string, notBefore, notAfter time.Time) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dns},
		DNSNames:     []string{dns},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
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

func TestVerifyCustomPanelPEMValidityWindow(t *testing.T) {
	now := time.Now()

	expiredPEM, expiredKey := certPEMWindow(t, "panel.example.com", now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	if err := verifyCustomPanelPEM(expiredPEM, expiredKey, "panel.example.com"); err == nil {
		t.Fatal("expected expired certificate to be rejected")
	}

	futurePEM, futureKey := certPEMWindow(t, "panel.example.com", now.Add(24*time.Hour), now.Add(48*time.Hour))
	if err := verifyCustomPanelPEM(futurePEM, futureKey, "panel.example.com"); err == nil {
		t.Fatal("expected not-yet-valid certificate to be rejected")
	}

	validPEM, validKey := certPEMWindow(t, "panel.example.com", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err := verifyCustomPanelPEM(validPEM, validKey, "panel.example.com"); err != nil {
		t.Fatalf("valid certificate rejected: %v", err)
	}
}

// An explicit security.panel_ssl_mode must win over the inferred source, and
// the stored mode must be rewritten to match the surviving cert material.
func TestExplicitPanelSSLModeConsistency(t *testing.T) {
	coverPEM, coverKey := certPEMWindow(t, "new.example.com", time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
	verifier := func(certID, domain string) error {
		if certID == "crt_cover" && domain == "new.example.com" {
			return nil
		}
		return errors.New("证书不覆盖域名")
	}

	cases := []struct {
		name       string
		items      map[string]json.RawMessage
		wantErr    bool
		wantMode   string
		wantCertID string
		wantPEM    bool
	}{
		{
			name: "custom mode with only cert_id rejected",
			items: map[string]json.RawMessage{
				"security.panel_domain":      raw(t, "new.example.com"),
				"security.panel_ssl_mode":    raw(t, "custom"),
				"security.panel_ssl_cert_id": raw(t, "crt_cover"),
			},
			wantErr: true,
		},
		{
			name: "cert_center mode with only pem rejected",
			items: map[string]json.RawMessage{
				"security.panel_domain":       raw(t, "new.example.com"),
				"security.panel_ssl_mode":     raw(t, "cert_center"),
				"security.panel_ssl_cert_pem": raw(t, coverPEM),
				"security.panel_ssl_key_pem":  raw(t, coverKey),
			},
			wantErr: true,
		},
		{
			name: "custom mode clears cert_id",
			items: map[string]json.RawMessage{
				"security.panel_domain":       raw(t, "new.example.com"),
				"security.panel_ssl_mode":     raw(t, "custom"),
				"security.panel_ssl_cert_id":  raw(t, "crt_cover"),
				"security.panel_ssl_cert_pem": raw(t, coverPEM),
				"security.panel_ssl_key_pem":  raw(t, coverKey),
			},
			wantMode:   "custom",
			wantCertID: "",
			wantPEM:    true,
		},
		{
			name: "cert_center mode clears pem",
			items: map[string]json.RawMessage{
				"security.panel_domain":       raw(t, "new.example.com"),
				"security.panel_ssl_mode":     raw(t, "cert_center"),
				"security.panel_ssl_cert_id":  raw(t, "crt_cover"),
				"security.panel_ssl_cert_pem": raw(t, coverPEM),
				"security.panel_ssl_key_pem":  raw(t, coverKey),
			},
			wantMode:   "cert_center",
			wantCertID: "crt_cover",
			wantPEM:    false,
		},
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
				return
			}
			if err != nil {
				t.Fatalf("SetMany: %v", err)
			}
			if got.SSLMode != tc.wantMode || got.SSLCertID != tc.wantCertID || (got.SSLCertPEM != "") != tc.wantPEM {
				t.Fatalf("state mismatch: got mode=%q certID=%q pem=%t, want mode=%q certID=%q pem=%t",
					got.SSLMode, got.SSLCertID, got.SSLCertPEM != "", tc.wantMode, tc.wantCertID, tc.wantPEM)
			}
			if !got.SSLEnabled {
				t.Fatalf("explicit cert should enable SSL: %+v", got)
			}
		})
	}
}
