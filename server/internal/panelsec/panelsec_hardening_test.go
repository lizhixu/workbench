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
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/server/internal/settings"
)

func expiredCertPEM(t *testing.T, domain string) (string, string) {
	t.Helper()
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-48 * time.Hour),
		NotAfter:     time.Now().Add(-24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(priv)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
}

func setSys(t *testing.T, st *settings.Store, kv map[string]any) {
	t.Helper()
	items := map[string]json.RawMessage{}
	for k, v := range kv {
		items[k] = rawJSON(t, v)
	}
	if err := st.SetMany(settings.ScopeSystem, "", items); err != nil {
		t.Fatalf("SetMany: %v", err)
	}
}

// A client that connects and never sends a byte must not block Accept for
// the clients behind it.
func TestDynamicListenerSilentConnDoesNotBlockAccept(t *testing.T) {
	st := newTestSettings(t)
	cp := NewCertProvider(st, nil, nil, nil)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dl := NewDynamicListener(l, &tls.Config{GetCertificate: cp.GetCertificate}, st, nil)
	defer dl.Close()

	silent, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	time.Sleep(50 * time.Millisecond)

	active, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	_, _ = active.Write([]byte("PING"))

	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	start := time.Now()
	go func() { c, err := dl.Accept(); ch <- res{c, err} }()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Accept: %v", r.err)
		}
		defer r.c.Close()
		if el := time.Since(start); el > 800*time.Millisecond {
			t.Fatalf("Accept took %v; silent conn blocked it", el)
		}
		buf := make([]byte, 4)
		_ = r.c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadFull(r.c, buf); err != nil || string(buf) != "PING" {
			t.Fatalf("read %q err %v", buf, err)
		}
	case <-time.After(1200 * time.Millisecond):
		t.Fatal("Accept blocked by silent connection")
	}
}

// Rotating SNI must reuse a single self-signed certificate bound to the
// panel domain, including under concurrency.
func TestSelfSignedIgnoresSNIAndGeneratesOnce(t *testing.T) {
	st := newTestSettings(t)
	setSys(t, st, map[string]any{"security.panel_domain": "panel.example.com"})
	cp := NewCertProvider(st, nil, nil, nil)

	first, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: "a.attacker.test"})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	distinct := map[*tls.Certificate]bool{first: true}
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := cp.GetCertificate(&tls.ClientHelloInfo{ServerName: string(rune('a'+i%26)) + ".rotate.test"})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			distinct[c] = true
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if len(distinct) != 1 {
		t.Fatalf("generated %d self-signed certs, want 1", len(distinct))
	}
	leaf, err := x509.ParseCertificate(first.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := leaf.VerifyHostname("panel.example.com"); err != nil {
		t.Fatalf("must cover panel domain: %v", err)
	}
	if leaf.VerifyHostname("a.attacker.test") == nil {
		t.Fatal("must not cover client SNI")
	}

	// Unbound domain -> localhost only.
	cp2 := NewCertProvider(newTestSettings(t), nil, nil, nil)
	c2, _ := cp2.GetCertificate(&tls.ClientHelloInfo{ServerName: "x.test"})
	l2, _ := x509.ParseCertificate(c2.Certificate[0])
	if l2.Subject.CommonName != "localhost" || l2.VerifyHostname("x.test") == nil {
		t.Fatalf("unbound fallback CN=%q, want localhost only", l2.Subject.CommonName)
	}
}

func TestHasActiveCertVerifiesHostname(t *testing.T) {
	st := newTestSettings(t)
	setSys(t, st, map[string]any{"security.panel_domain": "panel.example.com"})
	other, otherKey := generateTestCertPEM(t, "other.example.com")
	setSys(t, st, map[string]any{
		"security.panel_ssl_enabled":  true,
		"security.panel_ssl_mode":     "custom",
		"security.panel_ssl_cert_pem": other,
		"security.panel_ssl_key_pem":  otherKey,
	})
	cp := NewCertProvider(st, nil, nil, nil)
	if cp.HasActiveCert() {
		t.Fatal("cert not covering panel domain must not be active")
	}
	good, goodKey := generateTestCertPEM(t, "panel.example.com")
	setSys(t, st, map[string]any{"security.panel_ssl_cert_pem": good, "security.panel_ssl_key_pem": goodKey})
	if !cp.HasActiveCert() {
		t.Fatal("matching cert must be active (cache must key on cert material)")
	}
}

func TestDomainGuardGraceVsConfiguredInvalid(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := newTestSettings(t)
	setSys(t, st, map[string]any{"security.panel_domain": "panel.example.com"})
	cp := NewCertProvider(st, nil, nil, nil)
	guard := NewGuard(st, nil)
	guard.SetCertStateCheck(cp.CertState)
	r := gin.New()
	r.Use(guard.DomainMiddleware())
	r.GET("/t", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	do := func() int {
		req := httptest.NewRequest("GET", "/t", nil)
		req.Host = "1.2.3.4:18789"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	// Never configured: grace keeps direct IP open.
	if cp.CertState() != CertStateNone {
		t.Fatalf("state = %v, want None", cp.CertState())
	}
	if code := do(); code != http.StatusOK {
		t.Fatalf("never configured: got %d, want 200", code)
	}

	// Configured but expired: strict, no fallback to grace.
	exp, expKey := expiredCertPEM(t, "panel.example.com")
	setSys(t, st, map[string]any{
		"security.panel_ssl_enabled":  true,
		"security.panel_ssl_mode":     "custom",
		"security.panel_ssl_cert_pem": exp,
		"security.panel_ssl_key_pem":  expKey,
	})
	if cp.CertState() != CertStateInvalid {
		t.Fatalf("state = %v, want Invalid", cp.CertState())
	}
	if code := do(); code != http.StatusForbidden {
		t.Fatalf("configured-but-expired: got %d, want 403", code)
	}

	// No classifier injected + SSL enabled: default strict.
	bare := NewGuard(st, nil)
	r2 := gin.New()
	r2.Use(bare.DomainMiddleware())
	r2.GET("/t", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	req := httptest.NewRequest("GET", "/t", nil)
	req.Host = "1.2.3.4:18789"
	w := httptest.NewRecorder()
	r2.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("no classifier: got %d, want 403", w.Code)
	}
}
