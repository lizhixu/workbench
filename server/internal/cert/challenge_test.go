package cert

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func stubSolverSet(httpOK, dnsOK bool) *solverSet {
	s := &solverSet{}
	if httpOK {
		s.http = &http01Challenge{}
	}
	if dnsOK {
		s.dns = &dnsMngChallenge{}
	}
	return s
}

func solverTypeNames(solvers []challengeSolver) []string {
	out := make([]string, 0, len(solvers))
	for _, s := range solvers {
		out = append(out, s.Type())
	}
	return out
}

// TestPickSolvers pins the challenge compatibility matrix: DNS-01 (dns-mng)
// and HTTP-01 (:80) are interchangeable where the ACME rules allow, with a
// fixed preference order per identifier kind.
func TestPickSolvers(t *testing.T) {
	both := map[string]bool{"http-01": true, "dns-01": true}
	dnsOfferedOnly := map[string]bool{"dns-01": true}
	cases := []struct {
		name          string
		set           *solverSet
		idType, value string
		wildcard      bool
		offered       map[string]bool
		want          []string
	}{
		{"dns prefers http-01 then dns-01", stubSolverSet(true, true), "dns", "example.com", false, both, []string{"http-01", "dns-01"}},
		{"dns without http falls back to dns-01", stubSolverSet(false, true), "dns", "example.com", false, both, []string{"dns-01"}},
		{"dns without dns-mng uses http-01", stubSolverSet(true, false), "dns", "example.com", false, both, []string{"http-01"}},
		{"wildcard by prefix requires dns-01", stubSolverSet(true, true), "dns", "*.example.com", false, both, []string{"dns-01"}},
		{"wildcard by authz flag requires dns-01", stubSolverSet(true, true), "dns", "example.com", true, both, []string{"dns-01"}},
		{"wildcard without dns-mng has no solver", stubSolverSet(true, false), "dns", "*.example.com", false, both, nil},
		{"ip requires http-01", stubSolverSet(true, true), "ip", "1.2.3.4", false, both, []string{"http-01"}},
		{"ip without http has no solver", stubSolverSet(false, true), "ip", "1.2.3.4", false, both, nil},
		{"offered challenge types filter solvers", stubSolverSet(true, true), "dns", "example.com", false, dnsOfferedOnly, []string{"dns-01"}},
		{"no solvers available", stubSolverSet(false, false), "dns", "example.com", false, both, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := solverTypeNames(tc.set.pickSolvers(tc.idType, tc.value, tc.wildcard, tc.offered))
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pickSolvers = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFirstWildcard pins the pre-flight wildcard detector: a single "*.host"
// entry (any case, any surrounding whitespace, mixed with plain names) must
// force the DNS-01 path before an ACME order is created.
func TestFirstWildcard(t *testing.T) {
	cases := []struct {
		in   []string
		want string
		ok   bool
	}{
		{[]string{"example.com", "*.example.com"}, "*.example.com", true},
		{[]string{"  *.EXAMPLE.com  "}, "*.example.com", true},
		{[]string{"www.example.com", "example.com"}, "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		got, ok := firstWildcard(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("firstWildcard(%v) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestPresentTXTLeavesTTLToProvider pins the request shape sent to dns-mng:
// no ttl field, so dns-mng applies the provider's own default. A hardcoded 300
// was rejected by Tencent DNSPod ("LimitExceeded.RecordTtlLimit: 记录的TTL值超出了限制",
// free tier floor is 600), while other providers default to 1/300/3600.
func TestPresentTXTLeavesTTLToProvider(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/acme/dns01/present" {
			t.Errorf("path = %q, want /api/acme/dns01/present", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := &dnsMngChallenge{baseURL: srv.URL, http: srv.Client()}
	if err := d.presentTXT("_acme-challenge.example.com", "txt-value"); err != nil {
		t.Fatalf("presentTXT: %v", err)
	}
	if ttl, ok := payload["ttl"]; ok {
		t.Errorf("payload must not pin ttl (provider defaults differ), got %v", ttl)
	}
	if payload["fqdn"] != "_acme-challenge.example.com" || payload["value"] != "txt-value" {
		t.Errorf("payload = %v", payload)
	}
}

// TestIssueACMEWildcardRejectsHTTP01 pins the pre-flight guard: an explicit
// HTTP-01 preference plus a wildcard identifier must fail before any solver is
// built (no :80 bind) or any ACME order is created.
func TestIssueACMEWildcardRejectsHTTP01(t *testing.T) {
	h := &Hub{}
	acc := &ACMEAccount{Name: "test", DirectoryURL: "https://acme-v02.api.letsencrypt.org/directory"}
	_, _, _, _, _, err := h.issueACME(acc, []string{"example.com", "*.example.com"}, ChallengeHTTP01, nil, nil)
	if err == nil {
		t.Fatal("issueACME(wildcard, http-01) = nil, want an error")
	}
	if !strings.Contains(err.Error(), "*.example.com") || !strings.Contains(err.Error(), "DNS-01") {
		t.Errorf("error = %q, want it to name the wildcard and DNS-01", err)
	}
}

// TestIssueACMEWildcardRequiresDNS pins the second pre-flight guard: a
// wildcard identifier in auto mode must fail before an ACME order is created
// when no DNS-01 solver is available (dns-mng not configured/enabled). The
// Hub here has no dns-mng config, so buildSolvers leaves dns nil; the error
// must point at dns-mng or the manual DNS-01 path, not at a mid-flow
// "no usable challenge".
func TestIssueACMEWildcardRequiresDNS(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	acc := &ACMEAccount{Name: "test", DirectoryURL: "https://acme-v02.api.letsencrypt.org/directory"}
	_, _, _, _, _, err = h.issueACME(acc, []string{"*.example.com"}, ChallengeAuto, nil, nil)
	if err == nil {
		t.Fatal("issueACME(wildcard, auto, no dns-mng) = nil, want an error")
	}
	if !strings.Contains(err.Error(), "*.example.com") || !strings.Contains(err.Error(), "DNS-01") {
		t.Errorf("error = %q, want it to name the wildcard and DNS-01", err)
	}
	if !strings.Contains(err.Error(), "dns-mng") && !strings.Contains(err.Error(), "手动") {
		t.Errorf("error = %q, want it to point at dns-mng or manual DNS-01", err)
	}
}

// TestSolverSetExcluding verifies the order-retry path drops exactly one
// solver type.
func TestSolverSetExcluding(t *testing.T) {
	full := stubSolverSet(true, true)
	withoutHTTP := full.excluding("http-01")
	if withoutHTTP.http != nil || withoutHTTP.dns == nil {
		t.Fatalf("excluding http-01: http=%v dns=%v", withoutHTTP.http != nil, withoutHTTP.dns != nil)
	}
	if !withoutHTTP.hasAny() {
		t.Fatal("excluding http-01 should leave dns-01")
	}
	empty := full.excluding("http-01").excluding("dns-01")
	if empty.hasAny() {
		t.Fatal("excluding both should leave no solver")
	}
	if got := empty.availableTypes(); len(got) != 0 {
		t.Fatalf("availableTypes = %v, want empty", got)
	}
}

// TestHTTP01SolverPresentCleanup exercises the HTTP-01 solver through the
// challengeSolver interface, including per-challenge cleanup.
func TestHTTP01SolverPresentCleanup(t *testing.T) {
	ch := &http01Challenge{addr: "127.0.0.1:0"}
	if err := ch.start(); err != nil {
		t.Skipf("cannot bind test listener: %v", err)
	}
	defer ch.stop()

	var sv challengeSolver = ch
	if sv.Type() != "http-01" {
		t.Fatalf("Type() = %q, want http-01", sv.Type())
	}
	cleanup, err := sv.Present("example.com", "tok123", "tok123.thumb")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ch.ln.Addr().String() + "/.well-known/acme-challenge/tok123"
	if resp, err := httpGet(url); err != nil || resp != "tok123.thumb" {
		t.Fatalf("challenge response = %q, err = %v", resp, err)
	}
	cleanup()
	if _, err := httpGet(url); err == nil {
		t.Fatal("expected 404 after cleanup")
	}
}

// TestDNSSolverType pins the dns-mng solver's challenge type without network.
func TestDNSSolverType(t *testing.T) {
	var sv challengeSolver = &dnsMngChallenge{}
	if sv.Type() != "dns-01" {
		t.Fatalf("Type() = %q, want dns-01", sv.Type())
	}
}

// TestChallengeFailedErrorUnwrap ensures the order-retry loop can detect the
// failed solver through errors.As even when wrapped.
func TestChallengeFailedErrorUnwrap(t *testing.T) {
	inner := &challengeFailedError{solverType: "http-01", identifier: "example.com", err: errors.New("boom")}
	wrapped := &wrappedErr{err: inner}
	var cfe *challengeFailedError
	if !errors.As(wrapped, &cfe) {
		t.Fatal("errors.As did not find *challengeFailedError through wrapper")
	}
	if cfe.solverType != "http-01" {
		t.Fatalf("solverType = %q, want http-01", cfe.solverType)
	}
}

// TestBuildSolversForwarded pins the forwarded flavor: with a serving-host
// forward spec the http solver is the shared-registry-only one and no local
// :80 listener is attempted (the validated domain's DNS never points at the
// panel in that topology, so a local bind would be useless).
func TestBuildSolversForwarded(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := h.buildSolvers(true)
	defer s.stop()
	if s.http == nil {
		t.Fatal("forwarded buildSolvers must provide an http solver")
	}
	if _, ok := s.http.(http01ForwardChallenge); !ok {
		t.Fatalf("http solver type = %T, want http01ForwardChallenge", s.http)
	}
	if s.http.Type() != "http-01" {
		t.Fatalf("Type() = %q, want http-01", s.http.Type())
	}
	// The forward solver serves from the shared registry, not from a local
	// listener: presenting a token and cleaning it up must round-trip through
	// ServeSharedHTTP01.
	cleanup, err := s.http.Present("app.example.com", "fwd-tok", "fwd-tok.key")
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/fwd-tok", nil)
	if !ServeSharedHTTP01(w, r) || w.Code != http.StatusOK || w.Body.String() != "fwd-tok.key" {
		t.Fatalf("ServeSharedHTTP01 after Present: ok=%v code=%d body=%q", true, w.Code, w.Body.String())
	}
	cleanup()
	w = httptest.NewRecorder()
	if ServeSharedHTTP01(w, httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/fwd-tok", nil)) {
		t.Fatal("shared registry must be empty after the challenge cleanup")
	}
	// stop() on a forward-only set must be a no-op (no local listener to tear
	// down) — it must not panic.
	s.stop()
}

// TestAllWildcard pins the skip guard for the forward install: a wildcard-only
// order can never use http-01 (every authz is dns-01 only), so the serving
// host's forward vhost would be a wasted agent round-trip.
func TestAllWildcard(t *testing.T) {
	if !allWildcard([]string{"*.a.com", "*.b.com"}) {
		t.Fatal("allWildcard must be true for wildcard-only identifiers")
	}
	for _, ids := range [][]string{{"a.com"}, {"a.com", "*.b.com"}, {"*.a.com", "1.2.3.4"}, {}} {
		if allWildcard(ids) {
			t.Fatalf("allWildcard(%v) = true, want false", ids)
		}
	}
}

type wrappedErr struct{ err error }

func (e *wrappedErr) Error() string { return "wrapped: " + e.err.Error() }
func (e *wrappedErr) Unwrap() error { return e.err }

// TestApplyPreference pins the explicit challenge selection: the UI lets the
// user pin DNS-01 (dns-mng) or HTTP-01 instead of the automatic fallback,
// and pinning an unusable mechanism fails fast with a clear error.
func TestApplyPreference(t *testing.T) {
	for _, p := range []ChallengePreference{ChallengeAuto, ChallengeHTTP01, ChallengeDNS01, ""} {
		if !p.Valid() {
			t.Fatalf("preference %q should be valid", string(p))
		}
	}
	if ChallengePreference("tls-alpn-01").Valid() {
		t.Fatal("unknown preference should be invalid")
	}

	both := stubSolverSet(true, true)
	if got, err := both.applyPreference(ChallengeAuto); err != nil || got != both {
		t.Fatalf("auto should return the set unchanged: %v %v", got, err)
	}
	if got, err := both.applyPreference(ChallengeHTTP01); err != nil || got.http == nil || got.dns != nil {
		t.Fatalf("http-01 preference should keep only http: %v %v", got, err)
	}
	if got, err := both.applyPreference(ChallengeDNS01); err != nil || got.dns == nil || got.http != nil {
		t.Fatalf("dns-01 preference should keep only dns: %v %v", got, err)
	}
	// Pinning an unavailable mechanism is a fast, explicit error (not a
	// silent fallback).
	if _, err := stubSolverSet(false, true).applyPreference(ChallengeHTTP01); err == nil {
		t.Fatal("http-01 preference without a usable :80 listener should fail")
	}
	if _, err := stubSolverSet(true, false).applyPreference(ChallengeDNS01); err == nil {
		t.Fatal("dns-01 preference without dns-mng should fail")
	}
	if _, err := both.applyPreference(ChallengePreference("bogus")); err == nil {
		t.Fatal("bogus preference should fail")
	}
}
