package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func seedIssuedDomainCert(t *testing.T, h *Hub, id string, domains []string) *Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: domains[0]},
		DNSNames:     domains,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(60 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalECPrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := h.storeResult(id, "acc_default", domains, certPEM, keyPEM, tmpl.NotBefore, tmpl.NotAfter, "Test CA", true); err != nil {
		t.Fatal(err)
	}
	c, _ := h.Get(id)
	return c
}

func TestMergeIdentifiers(t *testing.T) {
	got := MergeIdentifiers(
		[]string{" A.Example.com ", "b.example.com", ""},
		[]string{"b.example.com", "C.EXAMPLE.COM", "a.example.com"},
	)
	want := []string{"a.example.com", "b.example.com", "c.example.com"}
	if len(got) != len(want) {
		t.Fatalf("MergeIdentifiers = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("MergeIdentifiers[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestPrepareMergeValidation(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seedIssuedDomainCert(t, h, "c1", []string{"a.example.com"})
	seedIssuedDomainCert(t, h, "c2", []string{"b.example.com"})
	seedIssuedDomainCert(t, h, "c_dup", []string{"a.example.com"})
	seedIssuedDomainCert(t, h, "c_wc", []string{"*.example.com"})

	// Pending, renewing, failed, and IP-only certs.
	if err := h.createPendingCert("c_pend", "acc_default", []string{"p.example.com"}, ChallengeAuto); err != nil {
		t.Fatal(err)
	}
	seedIssuedDomainCert(t, h, "c_ren", []string{"r.example.com"})
	h.mu.Lock()
	h.certs["c_ren"].Renewing = true
	h.mu.Unlock()
	if err := h.createPendingCert("c_fail", "acc_default", []string{"f.example.com"}, ChallengeAuto); err != nil {
		t.Fatal(err)
	}
	h.markIssueFailed("c_fail", "boom")

	// IP-only cert.
	ipPEM, ipKey := makeTestCertPEM(t)
	if err := h.storeResult("c_ip", "acc_default", []string{"203.0.113.10"}, ipPEM, ipKey, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "Test CA", true); err != nil {
		t.Fatal(err)
	}

	// Over-100 SAN certs.
	var fiftyOneA, fiftyOneB []string
	for i := 0; i < 51; i++ {
		fiftyOneA = append(fiftyOneA, fmt.Sprintf("a%d.example.com", i))
		fiftyOneB = append(fiftyOneB, fmt.Sprintf("b%d.example.com", i))
	}
	seedIssuedDomainCert(t, h, "c_51a", fiftyOneA)
	seedIssuedDomainCert(t, h, "c_51b", fiftyOneB)

	tests := []struct {
		name         string
		ids          []string
		ch           ChallengePreference
		wantSub      string
		wantSentinel error
	}{
		{"fewer than 2", []string{"c1", "c1"}, ChallengeAuto, "至少需要选择 2 张", nil},
		{"missing cert", []string{"c1", "c_missing"}, ChallengeAuto, "not found", ErrCertNotFound},
		{"pending cert", []string{"c1", "c_pend"}, ChallengeAuto, "签发中", ErrCertificateBeingIssued},
		{"renewing cert", []string{"c1", "c_ren"}, ChallengeAuto, "续期", ErrCertRenewing},
		{"failed cert", []string{"c1", "c_fail"}, ChallengeAuto, "签发失败", nil},
		{"ip cert", []string{"c1", "c_ip"}, ChallengeAuto, "IP 证书", nil},
		{"duplicate domain yields <2", []string{"c1", "c_dup"}, ChallengeAuto, "不足 2 个不同域名", nil},
		{"manual dns-01 rejected", []string{"c1", "c2"}, ChallengeDNS01Manual, "不支持手动 DNS-01", nil},
		{"wildcard + http-01 rejected", []string{"c1", "c_wc"}, ChallengeHTTP01, "泛域名", nil},
		{"over 100 SANs rejected", []string{"c_51a", "c_51b"}, ChallengeAuto, "超过单张证书上限", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := h.PrepareMerge(tc.ids, tc.ch)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.wantSentinel != nil && !errors.Is(err, tc.wantSentinel) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantSentinel)
			}
		})
	}

	cleanIDs, merged, err := h.PrepareMerge([]string{"c1", "c2"}, ChallengeAuto)
	if err != nil {
		t.Fatalf("valid PrepareMerge: %v", err)
	}
	if len(cleanIDs) != 2 || len(merged) != 2 || merged[0] != "a.example.com" || merged[1] != "b.example.com" {
		t.Fatalf("unexpected PrepareMerge output: ids=%v domains=%v", cleanIDs, merged)
	}
}

func TestStartMergeTaskCallsOnMergedBeforeNotifyRenewed(t *testing.T) {
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot reserve port: %v", err)
	}
	defer blocker.Close()
	oldAddr := http01ListenAddr
	http01ListenAddr = blocker.Addr().String()
	defer func() { http01ListenAddr = oldAddr }()

	certPEM, _ := makeTestCertPEM(t)
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ServeSharedHTTP01(w, r) {
			http.NotFound(w, r)
		}
	}))
	defer panel.Close()

	fake := newFakeACME(t, certPEM, panel.Listener.Addr().String())
	defer fake.close()

	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PutAccount(&ACMEAccount{
		Name:         "fake-ca",
		DirectoryURL: fake.srv.URL + "/directory",
		IsDefault:    true,
	}); err != nil {
		t.Fatal(err)
	}
	seedIssuedDomainCert(t, h, "c1", []string{"a.example.com"})
	seedIssuedDomainCert(t, h, "c2", []string{"b.example.com"})

	var order []string
	doneCh := make(chan struct{})
	h.SetOnRenewed(func(c *Certificate) {
		order = append(order, "notifyRenewed:"+c.ID)
		close(doneCh)
	})

	task, crt, domains, err := h.StartMergeTaskWithForward(
		[]string{"c1", "c2"},
		"",
		ChallengeHTTP01,
		"合并备注",
		&HTTP01ForwardSpec{Install: func() (func(), error) { return func() {}, nil }},
		func(newCert *Certificate, logf func(stage, format string, args ...any)) {
			order = append(order, "onMerged:"+newCert.ID)
			logf("绑定迁移", "switched")
		},
	)
	if err != nil {
		t.Fatalf("StartMergeTaskWithForward: %v", err)
	}
	if len(domains) != 2 || crt == nil || task == nil {
		t.Fatalf("unexpected return: task=%v crt=%v domains=%v", task, crt, domains)
	}

	select {
	case <-doneCh:
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for merge task completion")
	}

	if len(order) != 2 || order[0] != "onMerged:"+crt.ID || order[1] != "notifyRenewed:"+crt.ID {
		t.Fatalf("callback order = %v, want [onMerged:%s notifyRenewed:%s]", order, crt.ID, crt.ID)
	}
	got, ok := h.Get(crt.ID)
	if !ok || got.Status != CertStatusIssued || got.Remark != "合并备注" {
		t.Fatalf("merged cert = %+v (ok=%v)", got, ok)
	}
	// Source certificates must remain preserved.
	if _, ok := h.Get("c1"); !ok {
		t.Fatal("source cert c1 was deleted")
	}
	if _, ok := h.Get("c2"); !ok {
		t.Fatal("source cert c2 was deleted")
	}
}

func TestMergeCertsHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// The endpoint starts a real issuance in the background; drive it against
	// a local fake CA and wait for completion. Otherwise the task keeps
	// writing into the hub dir while t.TempDir() cleans up, which shows up as
	// a sporadic "directory is not empty" failure.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot reserve port: %v", err)
	}
	defer blocker.Close()
	oldAddr := http01ListenAddr
	http01ListenAddr = blocker.Addr().String()
	defer func() { http01ListenAddr = oldAddr }()

	certPEM, _ := makeTestCertPEM(t)
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ServeSharedHTTP01(w, r) {
			http.NotFound(w, r)
		}
	}))
	defer panel.Close()
	fake := newFakeACME(t, certPEM, panel.Listener.Addr().String())
	defer fake.close()

	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.PutAccount(&ACMEAccount{
		ID:           "acc_1",
		Name:         "CA",
		DirectoryURL: fake.srv.URL + "/directory",
		IsDefault:    true,
	}); err != nil {
		t.Fatal(err)
	}
	// Answer http-01 through the (fake) serving host instead of binding :80.
	h.SetHTTP01ForwardFactory(func([]string) (func() (func(), error), bool) {
		return func() (func(), error) { return func() {}, nil }, true
	})
	seedIssuedDomainCert(t, h, "c1", []string{"a.example.com"})
	seedIssuedDomainCert(t, h, "c2", []string{"b.example.com"})

	doneCh := make(chan struct{})
	h.SetOnRenewed(func(*Certificate) { close(doneCh) })

	handlers := NewHandlers(
		h,
		func() PanelCertBinding { return PanelCertBinding{CertID: "c1", Domain: "a.example.com", Active: true} },
		func() []AppDomainRef {
			return []AppDomainRef{{ID: "app_1", Name: "web-1", Domain: "a.example.com", CertID: "c1"}}
		},
	)
	r := gin.New()
	rg := r.Group("/api/v1")
	handlers.Register(rg, rg)

	body, _ := json.Marshal(map[string]any{
		"source_cert_ids": []string{"c1", "c2"},
		"account_id":      "acc_1",
		"challenge":       "http-01",
		"remark":          "merged",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/certs/merge", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("code = %d, body = %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK           bool     `json:"ok"`
		TaskID       string   `json:"task_id"`
		CertID       string   `json:"cert_id"`
		Domains      []string `json:"domains"`
		AffectedApps []string `json:"affected_apps"`
		Warnings     []string `json:"warnings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.TaskID == "" || resp.CertID == "" || len(resp.Domains) != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if len(resp.AffectedApps) != 1 || resp.AffectedApps[0] != "web-1" {
		t.Fatalf("affected_apps = %v, want [web-1]", resp.AffectedApps)
	}
	if len(resp.Warnings) == 0 || !strings.Contains(resp.Warnings[0], "面板") {
		t.Fatalf("expected panel binding warning, got %v", resp.Warnings)
	}

	select {
	case <-doneCh:
	case <-time.After(15 * time.Second):
		t.Fatal("timeout waiting for merge issuance")
	}
}

func TestRenewIdentifiersPrunesUnserved(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.SetServingDomainsFilter(func(in []string) []string {
		var out []string
		for _, d := range in {
			if d != "gone.example.com" {
				out = append(out, d)
			}
		}
		return out
	})
	clog := newCertLogger("crt_x", h.log)
	kept, ok := h.renewIdentifiers([]string{"a.example.com", "gone.example.com"}, clog)
	if !ok || len(kept) != 1 || kept[0] != "a.example.com" {
		t.Fatalf("kept = %v ok = %v, want [a.example.com] true", kept, ok)
	}
	if !strings.Contains(clog.String(), "已剔除") {
		t.Errorf("renewal log must name the dropped identifiers: %s", clog.String())
	}
	if _, ok := h.renewIdentifiers([]string{"gone.example.com"}, clog); ok {
		t.Error("a certificate with no served identifier must not build an order")
	}
	// nil filter keeps the stored identifiers untouched (partial wiring).
	plain, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if kept, ok := plain.renewIdentifiers([]string{"gone.example.com"}, newCertLogger("crt_y", plain.log)); !ok || len(kept) != 1 {
		t.Errorf("nil filter must keep the list: kept=%v ok=%v", kept, ok)
	}
}

func TestRenewPausesWhenNothingServed(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.StoreACMECertForTest("crt_gone", "acc_1", []string{"gone.example.com"}, "cert", "key"); err != nil {
		t.Fatal(err)
	}
	h.SetServingDomainsFilter(func([]string) []string { return nil })
	if _, err := h.Renew("crt_gone"); err == nil || !strings.Contains(err.Error(), "不再绑定任何应用") {
		t.Fatalf("Renew err = %v, want the no-serving-domain error", err)
	}
	c, ok := h.Get("crt_gone")
	if !ok || c.AutoRenew || c.Renewing {
		t.Fatalf("cert after paused renewal = %+v (ok=%v)", c, ok)
	}
	if !strings.Contains(c.LastError, "暂停自动续期") {
		t.Errorf("LastError = %q, want the pause reason", c.LastError)
	}
}
