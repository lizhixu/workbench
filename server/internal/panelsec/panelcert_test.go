package panelsec

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"watchman/server/internal/cert"
	"watchman/server/internal/settings"
)

func newTestIssuer(t *testing.T) *settings.Store {
	t.Helper()
	st, err := settings.NewStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func rawStr(s string) json.RawMessage {
	b, _ := json.Marshal(s)
	return b
}

// Validation happens before any network call or hub use: bad modes and
// non-public IPs must be rejected synchronously.
func TestStartIssueValidation(t *testing.T) {
	st := newTestIssuer(t)
	issuer := NewPanelCertIssuer(st, nil, nil) // hub nil on purpose

	if _, err := issuer.StartIssue("bogus", "", ""); err == nil || !strings.Contains(err.Error(), "未知") {
		t.Errorf("unknown mode: got %v, want 未知签发模式", err)
	}
	if _, err := issuer.StartIssue("domain", "", ""); err == nil || !strings.Contains(err.Error(), "绑定") {
		t.Errorf("domain mode without bound domain: got %v, want 尚未绑定面板域名", err)
	}

	for _, ip := range []string{"not-an-ip", "192.168.1.1", "10.0.0.5", "127.0.0.1", "::1", "224.0.0.1"} {
		if _, err := issuer.StartIssue("ip", ip, ""); err == nil {
			t.Errorf("expected error for IP %q", ip)
		}
	}
	// Public IP passes validation while no domain is bound; nil hub is the
	// next failure.
	if _, err := issuer.StartIssue("ip", "8.8.8.8", ""); err == nil || !strings.Contains(err.Error(), "证书中心不可用") {
		t.Errorf("public IP: got %v, want 证书中心不可用", err)
	}

	if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": rawStr("panel.example.com"),
	}); err != nil {
		t.Fatal(err)
	}
	// Bound domain passes validation; nil hub is the next failure.
	if _, err := issuer.StartIssue("domain", "", ""); err == nil || !strings.Contains(err.Error(), "证书中心不可用") {
		t.Errorf("domain mode with bound domain: got %v, want 证书中心不可用", err)
	}
	// With a domain bound every IP issuance is refused up front, before IP
	// validation or public-IP detection: the panel 403s direct IP access,
	// so the certificate could never be served — issuing it would only mint
	// an orphan for the renewal loop to keep pausing.
	for _, ip := range []string{"8.8.8.8", "192.168.1.1", "not-an-ip", ""} {
		if _, err := issuer.StartIssue("ip", ip, ""); err == nil || !strings.Contains(err.Error(), "IP 证书不再适用") {
			t.Errorf("ip %q with bound domain: got %v, want IP 证书不再适用", ip, err)
		}
	}
}

func TestInspectActiveCertIncludesIPSANs(t *testing.T) {
	st := newTestIssuer(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("203.0.113.10")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalECPrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_ssl_enabled":  json.RawMessage("true"),
		"security.panel_ssl_mode":     rawStr("custom"),
		"security.panel_ssl_cert_pem": rawStr(string(certPEM)),
		"security.panel_ssl_key_pem":  rawStr(string(keyPEM)),
	}); err != nil {
		t.Fatal(err)
	}

	cp := NewCertProvider(st, nil, nil, nil)
	sum, err := cp.InspectActiveCert()
	if err != nil {
		t.Fatalf("InspectActiveCert: %v", err)
	}
	if len(sum.Domains) != 1 || sum.Domains[0] != "203.0.113.10" {
		t.Fatalf("Domains = %v, want [203.0.113.10]", sum.Domains)
	}
}

func TestPanelCertIssuerFinishErrorSetsTerminalAtomically(t *testing.T) {
	st := newTestIssuer(t)
	issuer := NewPanelCertIssuer(st, nil, nil)
	issuer.jobs["j1"] = &IssueJob{ID: "j1", Status: "running"}
	issuer.finishError("j1", "", "boom", true)
	got, ok := issuer.GetJob("j1")
	if !ok || got.Status != "error" || !got.Terminal || got.Error != "boom" {
		t.Fatalf("unexpected job state: %+v", got)
	}
}

func TestPanelCertIssuerReusesAwaitingDNSJobBeforeCreatingOrder(t *testing.T) {
	st := newTestIssuer(t)
	if err := st.SetMany(settings.ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": rawStr("panel.example.com"),
	}); err != nil {
		t.Fatal(err)
	}
	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	issuer := NewPanelCertIssuer(st, hub, nil)
	existing := &IssueJob{
		ID:        "piss_existing",
		Mode:      "domain",
		Target:    "panel.example.com",
		Challenge: string(cert.ChallengeDNS01Manual),
		Status:    "awaiting_dns",
		PendingID: "mord_0123456789abcdef",
	}
	issuer.jobs[existing.ID] = existing

	// Calling StartIssue again with manual DNS-01 must return the existing job
	// without calling StartManualDNSOrder (hub has no reachable ACME server).
	got, err := issuer.StartIssue("domain", "", string(cert.ChallengeDNS01Manual))
	if err != nil {
		t.Fatalf("StartIssue reuse: %v", err)
	}
	if got.ID != existing.ID {
		t.Fatalf("got job %q, want %q", got.ID, existing.ID)
	}
}
