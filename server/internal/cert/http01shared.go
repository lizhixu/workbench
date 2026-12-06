package cert

import (
	"net/http"
	"strings"
	"sync"
)

// Shared HTTP-01 challenge answering.
//
// Public CAs only validate http-01 on port 80, so a challenge response must be
// reachable there. The panel itself never listens on :80 (the application
// reverse proxy owns it), so the panel's HTTP stack answers challenges from
// this shared registry on its primary port instead, and the CA's fetch is
// routed there by one of two paths:
//   - the default: nothing else holds :80, and the issuance flow binds its
//     own temporary listener for the challenge lifetime (http01Challenge.start);
//   - a serving host holds :80 (the reverse proxy): a temporary forward vhost
//     on that host proxies /.well-known/acme-challenge/ back to the panel
//     (http01ForwardChallenge), and the panel answers from this registry.
// The registry is the single place tokens live; which path serves them is
// decided by buildSolvers and the HTTP01ForwardFactory, never here.

var sharedHTTP01 struct {
	mu     sync.Mutex
	values map[string]string // challenge token -> key authorization
}

func setSharedHTTP01Token(token, keyAuthz string) {
	sharedHTTP01.mu.Lock()
	defer sharedHTTP01.mu.Unlock()
	if sharedHTTP01.values == nil {
		sharedHTTP01.values = make(map[string]string)
	}
	sharedHTTP01.values[token] = keyAuthz
}

func clearSharedHTTP01Token(token string) {
	sharedHTTP01.mu.Lock()
	defer sharedHTTP01.mu.Unlock()
	delete(sharedHTTP01.values, token)
}

// ServeSharedHTTP01 answers a GET /.well-known/acme-challenge/<token> request
// from the shared registry and reports whether it handled it; callers fall
// through to their normal handler otherwise. Registered by the panel's HTTP
// stack ahead of the security guards: the CA's challenge fetch is an
// infrastructure path — it is always plain HTTP and carries whatever Host the
// validated identifier resolves to (an IP literal for IP certificates), so it
// must not be domain-gated, HTTPS-redirected or hidden behind the secure
// entry. Read-only and stateless, exempt from the operation audit (§7, same
// example as agent enroll / webhooks).
func ServeSharedHTTP01(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		return false
	}
	token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")
	if token == "" || strings.Contains(token, "/") {
		return false
	}
	sharedHTTP01.mu.Lock()
	v, ok := sharedHTTP01.values[token]
	sharedHTTP01.mu.Unlock()
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(v))
	return true
}
