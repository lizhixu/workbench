package cert

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestForwardSpecForRequest pins the handler-side forward resolution used by
// /certs/issue (proxy_host_id from the app binding flow) and /certs/:id/reissue
// (factory fallback): http-01 with an explicit serving host builds an install
// closure carrying request-time resolved values — never the gin context, which
// is dead by the time the background task runs. Any other shape resolves nil
// and keeps the legacy panel-local semantics.
func TestForwardSpecForRequest(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hh := NewHandlers(h, nil, nil)

	var gotHost, gotBase string
	var gotDomains []string
	hh.SetHTTP01Forward(
		func(hostID, panelBase string, domains []string) (func(), error) {
			gotHost, gotBase, gotDomains = hostID, panelBase, domains
			return func() {}, nil
		},
		func(*gin.Context) string { return "http://10.0.0.9:18080" },
	)

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())

	// http-01 + explicit serving host: spec carries host, request-resolved
	// panel base and the domains.
	spec := hh.forwardSpecForRequest(c, "h_serving", []string{"a.example.com", "*.a.example.com"}, ChallengeHTTP01)
	if spec == nil || spec.Install == nil {
		t.Fatal("http-01 with an explicit serving host must build a forward spec")
	}
	if _, err := spec.Install(); err != nil {
		t.Fatal(err)
	}
	if gotHost != "h_serving" || gotBase != "http://10.0.0.9:18080" || len(gotDomains) != 2 {
		t.Fatalf("install got host=%q base=%q domains=%v", gotHost, gotBase, gotDomains)
	}

	// Auto challenge qualifies the same way (http-01 is the preferred
	// mechanism for plain DNS names).
	if spec := hh.forwardSpecForRequest(c, "h_serving", []string{"a.example.com"}, ChallengeAuto); spec == nil {
		t.Fatal("auto challenge with an explicit serving host must build a forward spec")
	}

	// Pinned dns-01 never needs the serving-host forward.
	if spec := hh.forwardSpecForRequest(c, "h_serving", []string{"a.example.com"}, ChallengeDNS01); spec != nil {
		t.Fatal("dns-01 must not resolve a forward spec")
	}

	// Manual dns-01 is a two-phase flow, never forwarded.
	if spec := hh.forwardSpecForRequest(c, "h_serving", []string{"a.example.com"}, ChallengeDNS01Manual); spec != nil {
		t.Fatal("manual dns-01 must not resolve a forward spec")
	}

	// Without an installer (feature not wired) an explicit host still
	// resolves nothing — panel-local behavior is preserved.
	bare := NewHandlers(h, nil, nil)
	if spec := bare.forwardSpecForRequest(c, "h_serving", []string{"a.example.com"}, ChallengeHTTP01); spec != nil {
		t.Fatal("unwired installer must resolve no forward spec")
	}

	// Without a host the hub factory is consulted; unwired here → nil.
	if spec := hh.forwardSpecForRequest(c, "", []string{"a.example.com"}, ChallengeHTTP01); spec != nil {
		t.Fatal("no host and no hub factory must resolve no forward spec")
	}
}

// TestForwardSpecFactoryOnRenew pins the hub-side factory resolution used by
// renew / auto-renew: a wired factory that knows a serving host produces a
// spec, an empty resolution keeps http-01 panel-local.
func TestForwardSpecFactoryOnRenew(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}

	if spec := h.forwardSpecForDomains([]string{"a.example.com"}); spec != nil {
		t.Fatal("no factory wired must resolve no forward spec")
	}

	h.SetHTTP01ForwardFactory(func(domains []string) (func() (func(), error), bool) {
		if len(domains) == 1 && domains[0] == "bound.example.com" {
			return func() (func(), error) { return func() {}, nil }, true
		}
		return nil, false
	})
	if spec := h.forwardSpecForDomains([]string{"bound.example.com"}); spec == nil || spec.Install == nil {
		t.Fatal("factory hit must resolve a forward spec")
	}
	if spec := h.forwardSpecForDomains([]string{"unbound.example.com"}); spec != nil {
		t.Fatal("factory miss must resolve no forward spec")
	}
}
