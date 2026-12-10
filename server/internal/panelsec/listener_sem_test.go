package panelsec

import (
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"

	"watchman/server/internal/cert"
)

// When the sniff worker semaphore is saturated, the accept loop must drop the
// new connection instead of spawning an unbounded number of goroutines.
func TestDynamicListenerSniffSaturatedClosesConn(t *testing.T) {
	st := newTestSettings(t)
	cp := NewCertProvider(st, nil, nil, nil)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dl := NewDynamicListener(l, &tls.Config{GetCertificate: cp.GetCertificate}, st, nil)
	defer dl.Close()

	if cap(dl.sniffSem) != 512 {
		t.Fatalf("sniffSem cap = %d, want 512", cap(dl.sniffSem))
	}
	for i := 0; i < cap(dl.sniffSem); i++ {
		dl.sniffSem <- struct{}{}
	}

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := dl.Accept(); err == nil {
			accepted <- c
		}
	}()

	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected saturated listener to close the connection")
	}

	select {
	case <-accepted:
		t.Fatal("Accept returned a connection while sniff workers were saturated")
	case <-time.After(300 * time.Millisecond):
	}

	for i := 0; i < cap(dl.sniffSem); i++ {
		<-dl.sniffSem
	}
}

// resolveMaterial must pick a certificate that can serve right now, even when
// another (unusable) certificate covering the same domain ranks higher in
// FindByDomain.
func TestResolveMaterialPrefersUsableCert(t *testing.T) {
	st := newTestSettings(t)
	setSys(t, st, map[string]any{"security.panel_domain": "panel.example.com"})

	hub, err := cert.NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	goodPEM, goodKey := generateTestCertPEM(t, "*.example.com")
	badPEM, _ := generateTestCertPEM(t, "panel.example.com")
	// Good: wildcard (ranks below the exact match) but fully usable.
	if err := hub.StoreCertForTest("crt_good", []string{"*.example.com"}, goodPEM, goodKey); err != nil {
		t.Fatalf("store good: %v", err)
	}
	// Bad: exact SAN but no private key -> unusable, yet wins FindByDomain.
	if err := hub.StoreCertForTest("crt_bad", []string{"panel.example.com"}, badPEM, ""); err != nil {
		t.Fatalf("store bad: %v", err)
	}
	if _, ok := hub.FindByDomain("panel.example.com"); !ok {
		t.Fatal("expected a covering certificate")
	}

	cp := NewCertProvider(st, hub, nil, nil)
	key, certPEM, _, err := cp.resolveMaterial(st.PanelSecurity(), "")
	if err != nil {
		t.Fatalf("resolveMaterial: %v", err)
	}
	if !strings.HasPrefix(key, "cert_center:crt_good:") {
		t.Fatalf("resolveMaterial chose %q, want crt_good", key)
	}
	if certPEM != goodPEM {
		t.Fatal("resolveMaterial returned the unusable certificate material")
	}
}
