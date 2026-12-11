package settings

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func newExtraTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore(t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return st
}

func TestExtraDomainsValidationAndNormalization(t *testing.T) {
	st := newExtraTestStore(t)

	// Reject extra domains when primary domain is empty.
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_extra_domains": json.RawMessage(`"cf.example.com"`),
	}); err == nil {
		t.Fatal("expected error when binding extra domains without primary domain")
	}

	// Bind primary + extra domains with mixed case, whitespace, duplicates, and primary repeated.
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain":        json.RawMessage(`"panel.example.com"`),
		"security.panel_extra_domains": json.RawMessage(`" CF1.Example.COM , panel.example.com ; cf2.example.com\ncf1.example.com "`),
	}); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	sec := st.PanelSecurity()
	if len(sec.ExtraDomains) != 2 || sec.ExtraDomains[0] != "cf1.example.com" || sec.ExtraDomains[1] != "cf2.example.com" {
		t.Fatalf("ExtraDomains = %v, want [cf1.example.com cf2.example.com]", sec.ExtraDomains)
	}
	all := sec.AllDomains()
	if len(all) != 3 || all[0] != "panel.example.com" || all[1] != "cf1.example.com" || all[2] != "cf2.example.com" {
		t.Fatalf("AllDomains = %v", all)
	}
	if !sec.MatchesDomain("CF2.EXAMPLE.COM") || sec.MatchesDomain("other.example.com") {
		t.Fatalf("MatchesDomain unexpected results")
	}

	// Invalid extra domain shapes must be rejected.
	bad := []string{
		"1.2.3.4",
		"https://cf.example.com",
		"cf.example.com:8443",
		"localhost",
	}
	for _, b := range bad {
		raw, _ := json.Marshal(b)
		if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
			"security.panel_extra_domains": raw,
		}); err == nil {
			t.Errorf("expected error for invalid extra domain %q", b)
		}
	}

	// Over 20 domains must be rejected.
	var many []string
	for i := 1; i <= maxExtraPanelDomains+1; i++ {
		many = append(many, fmt.Sprintf("cf%d.example.com", i))
	}
	rawMany, _ := json.Marshal(strings.Join(many, ","))
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_extra_domains": rawMany,
	}); err == nil {
		t.Fatal("expected error when exceeding maxExtraPanelDomains")
	}
}

func TestExtraDomainsPreserveSSLAndClearOnUnbind(t *testing.T) {
	st := newExtraTestStore(t)
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain":        json.RawMessage(`"panel.example.com"`),
		"security.panel_ssl_enabled":   json.RawMessage("true"),
		"security.panel_ssl_mode":      json.RawMessage(`"cert_center"`),
		"security.panel_ssl_cert_id":   json.RawMessage(`"crt_123"`),
		"security.panel_extra_domains": json.RawMessage(`"cf1.example.com"`),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Editing extra domains alone must keep primary SSL binding intact.
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_extra_domains": json.RawMessage(`"cf1.example.com,cf2.example.com"`),
	}); err != nil {
		t.Fatalf("update extra: %v", err)
	}
	sec := st.PanelSecurity()
	if !sec.SSLEnabled || sec.SSLCertID != "crt_123" || len(sec.ExtraDomains) != 2 {
		t.Fatalf("SSL state unexpectedly modified: %+v", sec)
	}

	// Unbinding primary domain must clear extra domains as well.
	if err := st.SetMany(ScopeSystem, "", map[string]json.RawMessage{
		"security.panel_domain": json.RawMessage(`""`),
	}); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	sec = st.PanelSecurity()
	if sec.PanelDomain != "" || len(sec.ExtraDomains) != 0 || len(sec.AllDomains()) != 0 {
		t.Fatalf("expected extra domains cleared on unbind, got %+v", sec)
	}
}
