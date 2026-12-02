package cert

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fake ACME server: directory + newNonce + newAccount. The newAccount handler
// validates the JWS the way Boulder does: protected must carry alg ES256 and
// the signature must be raw R||S verifiable with the embedded JWK.
func TestJWSRequestNewAccountShape(t *testing.T) {
	var (
		protectedB64 string
		payloadB64   string
		sigB64       string
		jwkX, jwkY   string
	)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   srv.URL + "/new-nonce",
			"newAccount": srv.URL + "/new-account",
			"newOrder":   srv.URL + "/new-order",
		})
	})
	mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Replay-Nonce", "test-nonce-123")
	})
	mux.HandleFunc("/new-account", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Protected string `json:"protected"`
			Payload   string `json:"payload"`
			Signature string `json:"signature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode jws: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		protectedB64, payloadB64, sigB64 = body.Protected, body.Payload, body.Signature
		protJSON, _ := base64.RawURLEncoding.DecodeString(body.Protected)
		var prot map[string]any
		_ = json.Unmarshal(protJSON, &prot)
		if prot["alg"] != "ES256" {
			t.Errorf("protected alg = %v, want ES256", prot["alg"])
		}
		if prot["nonce"] != "test-nonce-123" {
			t.Errorf("protected nonce = %v", prot["nonce"])
		}
		if prot["url"] != srv.URL+"/new-account" {
			t.Errorf("protected url = %v", prot["url"])
		}
		jwk, _ := prot["jwk"].(map[string]any)
		if jwk == nil {
			t.Errorf("newAccount JWS must embed jwk, got %v", prot["jwk"])
		} else {
			jwkX, _ = jwk["x"].(string)
			jwkY, _ = jwk["y"].(string)
		}
		w.Header().Set("Location", srv.URL+"/acct/1")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})

	// Point the client at the fake directory.
	c := &acmeClient{directoryURL: srv.URL + "/directory", http: srv.Client()}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ensureAccount(key, ""); err != nil {
		t.Fatalf("ensureAccount: %v", err)
	}
	if c.kid != srv.URL+"/acct/1" {
		t.Fatalf("kid = %q", c.kid)
	}

	// The signature must be 64-byte raw R||S and verify under ES256.
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatalf("decode signature: %v", err)
	}
	if len(sig) != 64 {
		t.Fatalf("signature len = %d, want 64 (raw R||S); ASN.1 DER would be ~70-72", len(sig))
	}
	xb, _ := base64.RawURLEncoding.DecodeString(jwkX)
	yb, _ := base64.RawURLEncoding.DecodeString(jwkY)
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}
	sum := sha256.Sum256([]byte(protectedB64 + "." + payloadB64))
	if !ecdsa.Verify(pub, sum[:],
		new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("ES256 signature does not verify against the embedded JWK")
	}
}

func TestES256SignRejectsNonECDSA(t *testing.T) {
	if _, err := es256Sign(fakeSigner{}, "x"); err == nil || !strings.Contains(err.Error(), "unsupported key type") {
		t.Fatalf("want unsupported key type error, got %v", err)
	}
}

type fakeSigner struct{}

func (fakeSigner) Public() crypto.PublicKey { return nil }
func (fakeSigner) Sign(_ io.Reader, _ []byte, _ crypto.SignerOpts) ([]byte, error) {
	return nil, nil
}

// Empty contact email must omit the contact field from newAccount (RFC 8555
// makes it optional); Let's Encrypt rejects placeholder domains like
// admin@watchman.local with invalidContact 400.
func TestEnsureAccountContactOptional(t *testing.T) {
	newServer := func(t *testing.T, payloadOut *map[string]any) *httptest.Server {
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		mux.HandleFunc("/directory", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"newNonce":   srv.URL + "/new-nonce",
				"newAccount": srv.URL + "/new-account",
				"newOrder":   srv.URL + "/new-order",
			})
		})
		mux.HandleFunc("/new-nonce", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Replay-Nonce", "nonce-1")
		})
		mux.HandleFunc("/new-account", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Payload string `json:"payload"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode jws: %v", err)
			}
			raw, err := base64.RawURLEncoding.DecodeString(body.Payload)
			if err != nil {
				t.Errorf("decode payload: %v", err)
			}
			var p map[string]any
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Errorf("unmarshal payload: %v", err)
			}
			// ensureAccount probes onlyReturnExisting before registering;
			// answer "no such account" so the registration payload below is
			// the one the test inspects.
			if p["onlyReturnExisting"] == true {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:accountDoesNotExist"}`))
				return
			}
			*payloadOut = p
			w.Header().Set("Location", srv.URL+"/acct/1")
			w.WriteHeader(http.StatusCreated)
		})
		return srv
	}

	newKey := func(t *testing.T) *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}

	// Case 1: empty email -> no contact field at all.
	var p1 map[string]any
	srv1 := newServer(t, &p1)
	defer srv1.Close()
	c1 := &acmeClient{directoryURL: srv1.URL + "/directory", http: srv1.Client()}
	if err := c1.ensureAccount(newKey(t), ""); err != nil {
		t.Fatalf("ensureAccount(empty email): %v", err)
	}
	if _, ok := p1["contact"]; ok {
		t.Errorf("payload with empty email must not contain contact, got %v", p1["contact"])
	}

	// Case 2: email set -> contact carries the mailto: address.
	var p2 map[string]any
	srv2 := newServer(t, &p2)
	defer srv2.Close()
	c2 := &acmeClient{directoryURL: srv2.URL + "/directory", http: srv2.Client(), email: "ops@example.org"}
	if err := c2.ensureAccount(newKey(t), ""); err != nil {
		t.Fatalf("ensureAccount(with email): %v", err)
	}
	contacts, _ := p2["contact"].([]any)
	if len(contacts) != 1 || contacts[0] != "mailto:ops@example.org" {
		t.Errorf("contact = %v, want [mailto:ops@example.org]", p2["contact"])
	}
}

// A GTS directory without a contact email must fail before any network call
// (the CA answers 400 malformed: "Accounts must have at least one contact.").
// The transport records hits and fails instantly, so a regression that drops
// the guard shows up as hits != 0 instead of a real (slow, flaky) dial to GTS.
func TestEnsureAccountRequiresContactFailsFast(t *testing.T) {
	var hits int
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		hits++
		return nil, errors.New("network disabled in test")
	})}

	c := &acmeClient{directoryURL: "https://dv.acme-v02.api.pki.goog/directory", http: client}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	err = c.ensureAccount(key, "")
	if err == nil || !strings.Contains(err.Error(), "联系邮箱") {
		t.Fatalf("ensureAccount(GTS, no email) = %v, want a contact-required error", err)
	}
	if hits != 0 {
		t.Errorf("CA was contacted %d time(s) before the contact guard", hits)
	}
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// RFC 7518 §6.2.1.2/3 requires EC JWK x and y coordinates to be fixed-length
// big-endian octet strings (32 bytes for P-256) including leading zeros.
func TestJWKJSONPadsLeadingZeroCoordinates(t *testing.T) {
	// X has 1 significant byte (31 leading zero bytes); Y has 31 significant bytes (1 leading zero byte).
	x := big.NewInt(1)
	yBytes := make([]byte, 31)
	for i := range yBytes {
		yBytes[i] = byte(i + 1)
	}
	y := new(big.Int).SetBytes(yBytes)
	priv := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     x,
			Y:     y,
		},
		D: big.NewInt(1),
	}

	jwk, err := jwkJSON(priv.Public())
	if err != nil {
		t.Fatalf("jwkJSON: %v", err)
	}
	xb, err := base64.RawURLEncoding.DecodeString(jwk["x"])
	if err != nil {
		t.Fatalf("decode x: %v", err)
	}
	yb, err := base64.RawURLEncoding.DecodeString(jwk["y"])
	if err != nil {
		t.Fatalf("decode y: %v", err)
	}
	if len(xb) != 32 {
		t.Fatalf("decoded x len = %d, want 32", len(xb))
	}
	if len(yb) != 32 {
		t.Fatalf("decoded y len = %d, want 32", len(yb))
	}
	if xb[31] != 1 || xb[0] != 0 {
		t.Fatalf("decoded x value mismatch: %x", xb)
	}
	if yb[0] != 0 || yb[1] != 1 {
		t.Fatalf("decoded y value mismatch: %x", yb)
	}

	tp, err := keyThumbprint(priv)
	if err != nil {
		t.Fatalf("keyThumbprint: %v", err)
	}
	canonical := `{"crv":"P-256","kty":"EC","x":"` + jwk["x"] + `","y":"` + jwk["y"] + `"}`
	sum := sha256.Sum256([]byte(canonical))
	wantTP := base64.RawURLEncoding.EncodeToString(sum[:])
	if tp != wantTP {
		t.Fatalf("keyThumbprint = %q, want %q", tp, wantTP)
	}
}
