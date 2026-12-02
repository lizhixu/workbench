package cert

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A renewal interrupted by a process restart leaves renewing=true on disk. The
// flag is in-memory coordination state, not a fact about the certificate: if
// the reload keeps it, renewExpiring skips the row forever and every manual
// renew/reissue answers 409 until the certificate simply expires.
func TestLoadCertsResetsStaleRenewing(t *testing.T) {
	dir := t.TempDir()
	hub, err := NewHub(dir, nil)
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	seedIssued(t, hub, "crt_stale", []string{"a.example.com"}, true)

	// Simulate a crash in the middle of a renewal: the row is persisted with
	// renewing=true and no goroutine is left to clear it.
	hub.mu.Lock()
	hub.certs["crt_stale"].Renewing = true
	err = hub.saveCertsLocked()
	hub.mu.Unlock()
	if err != nil {
		t.Fatalf("saveCertsLocked: %v", err)
	}

	reloaded, err := NewHub(dir, nil)
	if err != nil {
		t.Fatalf("reload NewHub: %v", err)
	}
	c, ok := reloaded.Get("crt_stale")
	if !ok || c == nil {
		t.Fatal("certificate lost across reload")
	}
	if c.Renewing {
		t.Fatal("stale renewing flag survived the restart: renewals would be skipped forever")
	}
	if !c.AutoRenew {
		t.Error("reset must not touch auto_renew")
	}
}

// RFC 8555 §6.5: badNonce is retryable and the CA has changed nothing, so the
// client must resend the identical request with a fresh nonce instead of
// failing an order over a single stale nonce.
func TestJWSRequestRetriesBadNonce(t *testing.T) {
	var posts int
	mux := http.NewServeMux()
	mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   "http://" + r.Host + "/new-nonce",
			"newAccount": "http://" + r.Host + "/new-account",
			"newOrder":   "http://" + r.Host + "/new-order",
		})
	})
	mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "fresh-nonce")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) {
		posts++
		if posts == 1 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:badNonce","detail":"stale nonce"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &acmeClient{directoryURL: srv.URL + "/directory", http: srv.Client()}
	body, _, status, err := c.jwsRequest(srv.URL+"/target", map[string]any{}, "kid-1", newTestKey(t), false)
	if err != nil {
		t.Fatalf("jwsRequest: %v", err)
	}
	if posts != 2 {
		t.Fatalf("request sent %d time(s), want 2 (original + one badNonce retry)", posts)
	}
	if status != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("retry result = %d %q, want the successful response", status, body)
	}
}

// A non-badNonce 4xx must not be retried: a rejected request is a verdict, and
// resending it only doubles the load on the CA.
func TestJWSRequestDoesNotRetryOtherErrors(t *testing.T) {
	var posts int
	mux := http.NewServeMux()
	mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   "http://" + r.Host + "/new-nonce",
			"newAccount": "http://" + r.Host + "/new-account",
			"newOrder":   "http://" + r.Host + "/new-order",
		})
	})
	mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "n")
	})
	mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) {
		posts++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:unauthorized"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &acmeClient{directoryURL: srv.URL + "/directory", http: srv.Client()}
	_, _, status, err := c.jwsRequest(srv.URL+"/target", map[string]any{}, "kid-1", newTestKey(t), false)
	if err != nil {
		t.Fatalf("jwsRequest: %v", err)
	}
	if posts != 1 || status != http.StatusForbidden {
		t.Fatalf("posts=%d status=%d, want a single attempt with the CA verdict", posts, status)
	}
}

// Failed issuance placeholders have no .crt/.key files on disk; restarting the
// hub must preserve their real failure reason rather than overwriting LastError
// with "certificate material missing on disk".
func TestLoadCertsPreservesFailedLastError(t *testing.T) {
	dir := t.TempDir()
	hub, err := NewHub(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hub.createPendingCert("crt_fail_keep", "acc_test1", []string{"fail.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	hub.markIssueFailed("crt_fail_keep", "EAB 凭据无效")

	reloaded, err := NewHub(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reloaded.Get("crt_fail_keep")
	if !ok {
		t.Fatal("failed cert lost across reload")
	}
	if c.LastError != "EAB 凭据无效" {
		t.Fatalf("LastError = %q, want %q", c.LastError, "EAB 凭据无效")
	}
}

// storeResult must check the deletion tombstone before touching disk so no
// orphan .crt/.key files are left behind for a deleted cert.
func TestStoreResultRespectsDeletedTombstoneWithoutWritingFiles(t *testing.T) {
	hub, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seedIssued(t, hub, "crt_del_tomb", []string{"del.example.com"}, true)
	if err := hub.Delete("crt_del_tomb"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := hub.storeResult("crt_del_tomb", "", []string{"del.example.com"}, []byte("cert"), []byte("key"), now, now.Add(time.Hour), "test", true); err == nil {
		t.Fatal("storeResult succeeded on deleted cert, want error")
	}
	if _, err := os.Stat(hub.certFile("crt_del_tomb")); !os.IsNotExist(err) {
		t.Fatalf("orphan cert file exists: %v", err)
	}
	if _, err := os.Stat(hub.keyFile("crt_del_tomb")); !os.IsNotExist(err) {
		t.Fatalf("orphan key file exists: %v", err)
	}
}

// loadOrCreateAccountKey must refuse to overwrite a corrupt/unreadable key file.
func TestLoadOrCreateAccountKeyDoesNotOverwriteCorruptFile(t *testing.T) {
	hub, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(hub.dir, "acme-account-acc_corrupt.key")
	corrupt := []byte("not-a-valid-pem-key")
	if err := os.WriteFile(keyPath, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.loadOrCreateAccountKey("acc_corrupt"); err == nil {
		t.Fatal("expected error for corrupt account key, got nil")
	}
	got, err := os.ReadFile(keyPath)
	if err != nil || string(got) != string(corrupt) {
		t.Fatalf("corrupt account key was modified/overwritten: %q (err=%v)", got, err)
	}
	if !strings.Contains(string(got), "not-a-valid-pem-key") {
		t.Fatalf("unexpected content: %q", got)
	}
}
