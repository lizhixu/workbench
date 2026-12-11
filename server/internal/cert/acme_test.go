package cert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func httpGet(url string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", io.EOF
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return string(b), err
}

func TestIdentifierType(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"panel.example.com", "dns"},
		{"*.example.com", "dns"},
		{"1.2.3.4", "ip"},
		{" 1.2.3.4 ", "ip"},
		{"2001:db8::1", "ip"},
		{"localhost", "dns"},
		{"", "dns"},
	}
	for _, c := range cases {
		if got := identifierType(c.in); got != c.want {
			t.Errorf("identifierType(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMakeCSRWithIP(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := makeCSR(key, []string{"203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.IPAddresses) != 1 || req.IPAddresses[0].String() != "203.0.113.10" {
		t.Errorf("IPAddresses = %v, want [203.0.113.10]", req.IPAddresses)
	}
	if len(req.DNSNames) != 0 {
		t.Errorf("DNSNames = %v, want empty", req.DNSNames)
	}
	if req.Subject.CommonName != "" {
		t.Errorf("CommonName = %q, want empty for IP-only CSR", req.Subject.CommonName)
	}
	if err := req.CheckSignature(); err != nil {
		t.Errorf("CSR signature invalid: %v", err)
	}
}

func TestMakeCSRMixed(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := makeCSR(key, []string{"panel.example.com", "203.0.113.10"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := x509.ParseCertificateRequest(der)
	if err != nil {
		t.Fatal(err)
	}
	if len(req.DNSNames) != 1 || req.DNSNames[0] != "panel.example.com" {
		t.Errorf("DNSNames = %v, want [panel.example.com]", req.DNSNames)
	}
	if len(req.IPAddresses) != 1 || req.IPAddresses[0].String() != "203.0.113.10" {
		t.Errorf("IPAddresses = %v, want [203.0.113.10]", req.IPAddresses)
	}
	if req.Subject.CommonName != "panel.example.com" {
		t.Errorf("CommonName = %q, want panel.example.com", req.Subject.CommonName)
	}
}

func TestHTTP01ChallengeServe(t *testing.T) {
	ch := &http01Challenge{addr: "127.0.0.1:0"}
	if err := ch.start(); err != nil {
		t.Skipf("cannot bind test listener: %v", err)
	}
	defer ch.stop()

	ch.present("test-token", "test-token.thumbprint")
	url := "http://" + ch.ln.Addr().String() + "/.well-known/acme-challenge/test-token"
	resp, err := httpGet(url)
	if err != nil {
		t.Fatal(err)
	}
	if resp != "test-token.thumbprint" {
		t.Errorf("challenge response = %q, want keyAuthorization", resp)
	}
	// Unknown token -> 404.
	if _, err := httpGet("http://" + ch.ln.Addr().String() + "/.well-known/acme-challenge/nope"); err == nil {
		t.Error("expected error for unknown token")
	}
}

func TestDirectoryParseSkipsMetaObject(t *testing.T) {
	// Realistic Let's Encrypt directory: "meta" is an object, not a string.
	body := `{
		"newNonce": "https://acme-v02.api.letsencrypt.org/acme/new-nonce",
		"newAccount": "https://acme-v02.api.letsencrypt.org/acme/new-acct",
		"newOrder": "https://acme-v02.api.letsencrypt.org/acme/new-order",
		"revokeCert": "https://acme-v02.api.letsencrypt.org/acme/revoke-cert",
		"keyChange": "https://acme-v02.api.letsencrypt.org/acme/key-change",
		"meta": {
			"termsOfService": "https://letsencrypt.org/documents/LE-SA-v1.4-April-3-2024.pdf",
			"website": "https://letsencrypt.org",
			"caaIdentities": ["letsencrypt.org"]
		}
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := &acmeClient{directoryURL: srv.URL, email: "test@example.com", http: srv.Client()}
	dir, err := c.directory()
	if err != nil {
		t.Fatalf("directory() = %v, want nil", err)
	}
	if dir["newOrder"] != "https://acme-v02.api.letsencrypt.org/acme/new-order" {
		t.Fatalf("newOrder = %q, want LE URL", dir["newOrder"])
	}
	if _, ok := dir["meta"]; ok {
		t.Fatalf("meta should be skipped, got %q", dir["meta"])
	}
}

func TestACMEError(t *testing.T) {
	cases := []struct {
		action string
		status int
		body   string
		want   string
	}{
		{
			action: "newOrder",
			status: 400,
			body:   `{"type":"urn:ietf:params:acme:error:rejectedIdentifier","detail":"Default profile does not permit IP address identifiers."}`,
			want:   "newOrder: status 400 (urn:ietf:params:acme:error:rejectedIdentifier): Default profile does not permit IP address identifiers.",
		},
		{
			action: "finalize",
			status: 403,
			body:   `{"detail":"Order not ready"}`,
			want:   "finalize: status 403: Order not ready",
		},
		{
			action: "poll order",
			status: 500,
			body:   `internal server error`,
			want:   "poll order: status 500 internal server error",
		},
		{
			action: "newAccount",
			status: 400,
			body:   "",
			want:   "newAccount: status 400",
		},
	}
	for _, c := range cases {
		err := acmeError(c.action, c.status, []byte(c.body))
		if err == nil || err.Error() != c.want {
			t.Errorf("acmeError(%q, %d, %q) = %v, want %q", c.action, c.status, c.body, err, c.want)
		}
	}
}

// TestSatisfyAuthorizationWildcardMessage pins the last-resort wording: when
// the CA offers only http-01 for a wildcard authorization (the dns-01 solver
// exists but the CA did not issue a dns-01 challenge), the operator gets the
// Chinese wildcard explanation instead of the generic English
// "no usable challenge". The fake CA serves the authorization object; the
// nonce endpoint only needs to hand out a Replay-Nonce header.
func TestSatisfyAuthorizationWildcardMessage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "test-nonce")
	})
	mux.HandleFunc("/authz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"pending","identifier":{"type":"dns","value":"*.example.com"},"challenges":[{"type":"http-01","url":"https://ca.example/authz/1/chal","token":"tok"}]}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &acmeClient{
		http: srv.Client(),
		dir:  map[string]string{"newNonce": srv.URL + "/nonce"},
	}
	err = c.satisfyAuthorization(srv.URL+"/authz", key, &solverSet{})
	if err == nil {
		t.Fatal("satisfyAuthorization(wildcard, http-01 only) = nil, want an error")
	}
	if !strings.Contains(err.Error(), "*.example.com") || !strings.Contains(err.Error(), "DNS-01") {
		t.Errorf("error = %q, want it to name the wildcard and DNS-01", err)
	}
	if strings.Contains(err.Error(), "no usable challenge") {
		t.Errorf("error = %q, want the Chinese wildcard wording, not the generic English one", err)
	}
}

func TestDirectoryParsesMetaProfiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"newNonce": "https://ca.example/new-nonce",
			"newAccount": "https://ca.example/new-acct",
			"newOrder": "https://ca.example/new-order",
			"meta": {
				"termsOfService": "https://ca.example/tos",
				"profiles": {
					"classic": "https://ca.example/profiles/classic",
					"shortlived": "https://ca.example/profiles/shortlived"
				}
			}
		}`)
	}))
	defer srv.Close()

	c := &acmeClient{directoryURL: srv.URL, http: srv.Client()}
	dir, err := c.directory()
	if err != nil {
		t.Fatalf("directory() = %v, want nil", err)
	}
	if _, ok := dir["meta"]; ok {
		t.Fatalf("meta should be skipped in dir map, got %q", dir["meta"])
	}
	if !c.supportsProfile("shortlived") || !c.supportsProfile("classic") || c.supportsProfile("unknown") {
		t.Fatalf("unexpected profiles parsed: %+v", c.profiles)
	}
}

func TestCreateOrderIPProfileNegotiation(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		dirMeta      string
		orderHandler func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string)
		wantCalls    int
		wantProfiles []string // "" means absent
	}{
		{
			name:    "advertises shortlived sends profile in single call",
			dirMeta: `,"meta":{"profiles":{"shortlived":"https://ca.example/shortlived"}}`,
			orderHandler: func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string) {
				w.Header().Set("Location", baseURL+"/order/1")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"status":"pending","authorizations":[%q],"finalize":%q}`, baseURL+"/authz/1", baseURL+"/finalize/1")
			},
			wantCalls:    1,
			wantProfiles: []string{"shortlived"},
		},
		{
			name:    "omits shortlived in meta omits profile in single call",
			dirMeta: `,"meta":{"profiles":{"classic":"https://ca.example/classic"}}`,
			orderHandler: func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string) {
				w.Header().Set("Location", baseURL+"/order/1")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"status":"pending","authorizations":[%q],"finalize":%q}`, baseURL+"/authz/1", baseURL+"/finalize/1")
			},
			wantCalls:    1,
			wantProfiles: []string{""},
		},
		{
			name:    "no meta omits profile in single call",
			dirMeta: ``,
			orderHandler: func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string) {
				w.Header().Set("Location", baseURL+"/order/1")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"status":"pending","authorizations":[%q],"finalize":%q}`, baseURL+"/authz/1", baseURL+"/finalize/1")
			},
			wantCalls:    1,
			wantProfiles: []string{""},
		},
		{
			name:    "invalidProfile falls back to order without profile",
			dirMeta: `,"meta":{"profiles":{"shortlived":"https://ca.example/shortlived"}}`,
			orderHandler: func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string) {
				if calls == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"type":"urn:ietf:params:acme:error:invalidProfile","detail":"The requested profile \"shortlived\" is not supported."}`)
					return
				}
				w.Header().Set("Location", baseURL+"/order/2")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"status":"pending","authorizations":[%q],"finalize":%q}`, baseURL+"/authz/2", baseURL+"/finalize/2")
			},
			wantCalls:    2,
			wantProfiles: []string{"shortlived", ""},
		},
		{
			name:    "default profile rejects IP falls back to shortlived",
			dirMeta: ``,
			orderHandler: func(t *testing.T, calls int, payload map[string]any, w http.ResponseWriter, baseURL string) {
				if calls == 1 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"type":"urn:ietf:params:acme:error:rejectedIdentifier","detail":"Default profile does not permit IP address identifiers."}`)
					return
				}
				w.Header().Set("Location", baseURL+"/order/2")
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"status":"pending","authorizations":[%q],"finalize":%q}`, baseURL+"/authz/2", baseURL+"/finalize/2")
			},
			wantCalls:    2,
			wantProfiles: []string{"", "shortlived"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var gotProfiles []string
			var baseURL string
			mux := http.NewServeMux()
			mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"newNonce":%q,"newAccount":%q,"newOrder":%q%s}`,
					baseURL+"/new-nonce", baseURL+"/new-acct", baseURL+"/new-order", tc.dirMeta)
			})
			mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Replay-Nonce", "nonce-1")
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/new-order", func(w http.ResponseWriter, r *http.Request) {
				calls++
				payload := decodeJWSPayload(t, r)
				prof, _ := payload["profile"].(string)
				gotProfiles = append(gotProfiles, prof)
				w.Header().Set("Replay-Nonce", "nonce-2")
				tc.orderHandler(t, calls, payload, w, baseURL)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			baseURL = srv.URL

			c := &acmeClient{
				directoryURL: baseURL + "/directory",
				http:         srv.Client(),
				kid:          baseURL + "/acct/1",
			}
			orderURL, order, err := c.createOrder(key, []string{"1.2.3.4"})
			if err != nil {
				t.Fatalf("createOrder() err = %v", err)
			}
			if orderURL == "" || order == nil {
				t.Fatalf("expected non-nil order and URL")
			}
			if calls != tc.wantCalls {
				t.Fatalf("newOrder calls = %d, want %d", calls, tc.wantCalls)
			}
			if len(gotProfiles) != len(tc.wantProfiles) {
				t.Fatalf("profiles = %v, want %v", gotProfiles, tc.wantProfiles)
			}
			for i := range tc.wantProfiles {
				if gotProfiles[i] != tc.wantProfiles[i] {
					t.Errorf("call %d profile = %q, want %q", i+1, gotProfiles[i], tc.wantProfiles[i])
				}
			}
		})
	}
}
