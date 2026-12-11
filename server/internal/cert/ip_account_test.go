package cert

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func newAccountHub(t *testing.T, accounts ...*ACMEAccount) *Hub {
	t.Helper()
	h := &Hub{
		accounts: map[string]*ACMEAccount{},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for _, a := range accounts {
		h.accounts[a.ID] = a
	}
	return h
}

func TestIsGoogleTrustServices(t *testing.T) {
	cases := map[string]bool{
		"https://dv.acme-v02.api.pki.goog/directory":      true,
		"https://dv.acme-v02.test-api.pki.goog/directory": true,
		"https://acme-v02.api.letsencrypt.org/directory":  false,
		"https://acme.zerossl.com/v2/DV90":                false,
		"":                                                false,
	}
	for u, want := range cases {
		if got := IsGoogleTrustServices(u); got != want {
			t.Errorf("IsGoogleTrustServices(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestResolveAccountForIPSwitchesAwayFromGTS(t *testing.T) {
	now := time.Now()
	gts := &ACMEAccount{ID: "gts", Name: "GTS", ProviderID: "google", DirectoryURL: "https://dv.acme-v02.api.pki.goog/directory", IsDefault: true, CreatedAt: now}
	le := &ACMEAccount{ID: "le", Name: "LE", ProviderID: "letsencrypt", DirectoryURL: DefaultDirectoryURL, CreatedAt: now.Add(time.Second)}
	h := newAccountHub(t, gts, le)

	acc, note, err := h.resolveAccountForIdentifiers("", []string{"1.2.3.4"})
	if err != nil {
		t.Fatalf("resolve IP: %v", err)
	}
	if acc.ID != "le" || note == "" {
		t.Fatalf("IP order account = %s note=%q, want le with note", acc.ID, note)
	}

	acc, note, err = h.resolveAccountForIdentifiers("", []string{"example.com"})
	if err != nil || acc.ID != "gts" || note != "" {
		t.Fatalf("domain order = %v %q %v, want gts without note", acc, note, err)
	}

	acc, _, err = h.resolveAccountForIdentifiers("gts", []string{"1.2.3.4"})
	if err != nil || acc.ID != "gts" {
		t.Fatalf("explicit account must be honoured, got %v %v", acc, err)
	}
}

func TestResolveAccountForIPOnlyGTS(t *testing.T) {
	gts := &ACMEAccount{ID: "gts", Name: "GTS", DirectoryURL: "https://dv.acme-v02.api.pki.goog/directory", IsDefault: true, CreatedAt: time.Now()}
	h := newAccountHub(t, gts)

	_, _, err := h.resolveAccountForIdentifiers("", []string{"1.2.3.4"})
	if err == nil || !strings.Contains(err.Error(), "Let's Encrypt") {
		t.Fatalf("err = %v, want actionable Let's Encrypt hint", err)
	}
	acc, _, err := h.resolveAccountForIdentifiers("", []string{"example.com"})
	if err != nil || acc.ID != "gts" {
		t.Fatalf("domain order = %v %v, want gts", acc, err)
	}
}
