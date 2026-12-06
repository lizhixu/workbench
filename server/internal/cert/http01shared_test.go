package cert

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestServeSharedHTTP01Scope pins the responder's contract: it only claims
// GET/HEAD requests under /.well-known/acme-challenge/ with a token that is
// actually registered; everything else falls through to the caller so the
// panel keeps serving it normally.
func TestServeSharedHTTP01Scope(t *testing.T) {
	// The shared registry is package-global; keep the test hermetic.
	t.Cleanup(func() { clearSharedHTTP01Token("tok-1") })

	setSharedHTTP01Token("tok-1", "tok-1.keyauth")

	answered := func(method, path string) (*httptest.ResponseRecorder, bool) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		return w, ServeSharedHTTP01(w, req)
	}

	if w, ok := answered(http.MethodGet, "/.well-known/acme-challenge/tok-1"); !ok {
		t.Fatal("registered token must be answered")
	} else if w.Code != http.StatusOK || w.Body.String() != "tok-1.keyauth" {
		t.Fatalf("answer = %d %q, want 200 keyauth", w.Code, w.Body.String())
	}
	if w, ok := answered(http.MethodHead, "/.well-known/acme-challenge/tok-1"); !ok || w.Code != http.StatusOK {
		t.Fatalf("HEAD handling: ok=%v code=%d", ok, w.Code)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/.well-known/acme-challenge/tok-1"},  // only GET/HEAD
		{http.MethodGet, "/.well-known/acme-challenge/"},        // empty token
		{http.MethodGet, "/.well-known/acme-challenge/a/b"},     // nested path
		{http.MethodGet, "/.well-known/acme-challenge/unknown"}, // unregistered
		{http.MethodGet, "/api/v1/certs"},                       // unrelated path
	} {
		if _, ok := answered(tc.method, tc.path); ok {
			t.Errorf("%s %q must not be claimed", tc.method, tc.path)
		}
	}

	clearSharedHTTP01Token("tok-1")
	if _, ok := answered(http.MethodGet, "/.well-known/acme-challenge/tok-1"); ok {
		t.Fatal("token must be gone after cleanup")
	}
}

// TestBuildSolversHTTP01UnavailableWhenBindFails pins buildSolvers' behavior
// when the temporary :80 bind fails: there is no shared-stack fallback (the
// panel never serves :80), so the http-01 solver stays unavailable and the
// issuance must go through a serving-host forward vhost or DNS-01.
func TestBuildSolversHTTP01UnavailableWhenBindFails(t *testing.T) {
	// Occupy the port so the temporary listener cannot bind.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot reserve test port: %v", err)
	}
	defer blocker.Close()

	oldAddr := http01ListenAddr
	http01ListenAddr = blocker.Addr().String()
	defer func() { http01ListenAddr = oldAddr }()

	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	s := h.buildSolvers(false)
	s.stop()
	if s.hasAny() {
		t.Fatal("solver set must be empty when the bind fails: no shared-stack fallback exists")
	}
}
