package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newACMEStub serves the two endpoints every ensureAccount path needs
// (directory + nonce) and hands the test the mux for newAccount and account
// URLs. The fake nonce is constant; the stub does not verify signatures.
func newACMEStub(t *testing.T) (*httptest.Server, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   srv.URL + "/new-nonce",
			"newAccount": srv.URL + "/new-account",
			"newOrder":   srv.URL + "/new-order",
		})
	})
	mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "test-nonce")
	})
	return srv, mux
}

func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// decodeJWSPayload returns the payload object of a JWS request body.
func decodeJWSPayload(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body struct {
		Payload string `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Errorf("decode jws: %v", err)
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(body.Payload)
	if err != nil {
		t.Errorf("decode payload: %v", err)
		return nil
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Errorf("unmarshal payload: %v", err)
		return nil
	}
	return p
}

// GTS expires EAB keys after 7 days, so an account registered with a since
// expired key must still be reused through its cached URL: the renewal path
// must not call newAccount (and therefore must not send EAB) at all.
func TestEnsureAccountReusesCachedURLWithoutEAB(t *testing.T) {
	srv, mux := newACMEStub(t)
	newAccountCalls := 0
	mux.HandleFunc("/new-account", func(w http.ResponseWriter, r *http.Request) {
		newAccountCalls++
		w.WriteHeader(http.StatusForbidden)
	})
	accountURL := srv.URL + "/acct/9"
	mux.HandleFunc("/acct/9", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"valid"}`))
	})

	c := &acmeClient{
		directoryURL: srv.URL + "/directory",
		http:         srv.Client(),
		eabKeyID:     "expired-kid",
		eabHMACKey:   base64.RawURLEncoding.EncodeToString([]byte("expired-secret")),
	}
	if err := c.ensureAccount(newTestKey(t), accountURL); err != nil {
		t.Fatalf("ensureAccount(cached url): %v", err)
	}
	if newAccountCalls != 0 {
		t.Errorf("newAccount was called %d time(s) despite a valid cached account URL", newAccountCalls)
	}
	if c.kid != accountURL {
		t.Errorf("kid = %q, want %q", c.kid, accountURL)
	}
}

// Without a cached URL the client must first ask onlyReturnExisting (no EAB),
// which succeeds for accounts whose EAB key has long expired.
func TestEnsureAccountLocatesExistingWithoutEAB(t *testing.T) {
	srv, mux := newACMEStub(t)
	var payloads []map[string]any
	mux.HandleFunc("/new-account", func(w http.ResponseWriter, r *http.Request) {
		p := decodeJWSPayload(t, r)
		payloads = append(payloads, p)
		if p == nil || p["onlyReturnExisting"] != true {
			t.Errorf("registration with EAB must not be attempted while the account exists, payload = %v", p)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if _, ok := p["externalAccountBinding"]; ok {
			t.Errorf("onlyReturnExisting must not carry externalAccountBinding")
		}
		w.Header().Set("Location", srv.URL+"/acct/42")
		w.WriteHeader(http.StatusOK)
	})

	c := &acmeClient{
		directoryURL: srv.URL + "/directory",
		http:         srv.Client(),
		eabKeyID:     "kid-1",
		eabHMACKey:   base64.RawURLEncoding.EncodeToString([]byte("secret")),
	}
	if err := c.ensureAccount(newTestKey(t), ""); err != nil {
		t.Fatalf("ensureAccount(no cache): %v", err)
	}
	if len(payloads) != 1 {
		t.Errorf("newAccount called %d time(s), want exactly 1 locate attempt", len(payloads))
	}
	if c.kid != srv.URL+"/acct/42" {
		t.Errorf("kid = %q, want the located account URL", c.kid)
	}
}

// A rejected EAB key must surface GTS's 7-day lifetime, otherwise the operator
// has no way to tell an expired key from a wrong directory or a typo.
func TestEnsureAccountExplainsExpiredEABKey(t *testing.T) {
	srv, mux := newACMEStub(t)
	mux.HandleFunc("/new-account", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:unauthorized","detail":"Unknown external account binding (EAB) key. This may be due to the EAB key expiring which occurs 7 days after creation."}`))
	})

	c := &acmeClient{
		directoryURL: srv.URL + "/directory",
		http:         srv.Client(),
		eabKeyID:     "expired-kid",
		eabHMACKey:   base64.RawURLEncoding.EncodeToString([]byte("expired-secret")),
	}
	err := c.ensureAccount(newTestKey(t), "")
	if err == nil {
		t.Fatal("expired EAB key must fail registration")
	}
	if !strings.Contains(err.Error(), "7 天") {
		t.Errorf("error %q must explain the 7-day EAB lifetime", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "external account binding") {
		t.Errorf("error %q must keep the CA's original detail", err)
	}
}

// Terminals and the Cloud console both paste labels and wrapped lines around
// EAB credentials; the stored values must be the bare KID and bare base64 key.
func TestNormalizeEABInputs(t *testing.T) {
	kidCases := []struct{ in, want string }{
		{"keyId: projects/123/locations/global/externalAccountKeys/abc\r\n", "projects/123/locations/global/externalAccountKeys/abc"},
		{"  KID: projects/1/externalAccountKeys/k  ", "projects/1/externalAccountKeys/k"},
		{"projects/1/externalAccountKeys/k", "projects/1/externalAccountKeys/k"},
	}
	for _, tc := range kidCases {
		if got := NormalizeEABKeyID(tc.in); got != tc.want {
			t.Errorf("NormalizeEABKeyID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	hmacCases := []struct{ in, want string }{
		{"b64MacKey: abcdef\r\nghij\r\n", "abcdefghij"},
		{"abcdefghij", "abcdefghij"},
		// The mask marker must survive so update semantics keep the old key.
		{"••••••••", "••••••••"},
	}
	for _, tc := range hmacCases {
		if got := NormalizeEABHMACKey(tc.in); got != tc.want {
			t.Errorf("NormalizeEABHMACKey(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A cached account URL belongs to one CA directory: pointing the account at
// another directory must not reuse the old kid.
func TestAccountURLCacheIsDirectoryScoped(t *testing.T) {
	h := &Hub{dir: t.TempDir()}
	const (
		gts    = "https://dv.acme-v02.api.pki.goog/directory"
		gtsTst = "https://dv.acme-v02.test-api.pki.goog/directory"
	)
	if err := h.saveAccountURL("acc_1", gts, gts+"/acct/1"); err != nil {
		t.Fatalf("saveAccountURL: %v", err)
	}
	if got, _ := h.loadAccountURL("acc_1", gts); got != gts+"/acct/1" {
		t.Errorf("load for the same directory = %q, want the cached URL", got)
	}
	if got, reason := h.loadAccountURL("acc_1", gtsTst); got != "" || reason == "" {
		t.Errorf("load for another directory = %q (reason %q), want no cache and a reason", got, reason)
	}
	if err := h.saveAccountURL("acc_1", gtsTst, gtsTst+"/acct/2"); err != nil {
		t.Fatalf("saveAccountURL(second directory): %v", err)
	}
	if got, _ := h.loadAccountURL("acc_1", gtsTst); got != gtsTst+"/acct/2" {
		t.Errorf("load after directory switch = %q, want the new URL", got)
	}
}
