package scan

import "testing"

func TestParseWindowsFirewallFindings(t *testing.T) {
	healthy := "Domain   True\nPrivate  True\nPublic   True\n"
	if got := parseWindowsFirewallFindings(healthy); len(got) != 0 {
		t.Fatalf("healthy firewall produced %d findings, want 0", len(got))
	}

	disabled := "Domain   True\nPrivate  False\nPublic   False\n"
	got := parseWindowsFirewallFindings(disabled)
	if len(got) != 2 {
		t.Fatalf("disabled firewall produced %d findings, want 2: %+v", len(got), got)
	}
	if got[0].Category != "firewall" || got[0].Severity != "high" {
		t.Errorf("unexpected finding metadata: %+v", got[0])
	}
}

func TestParseWindowsRDPFinding(t *testing.T) {
	if got := parseWindowsRDPFinding("1\r\n"); got != nil {
		t.Fatalf("disabled RDP produced finding: %+v", got)
	}
	if got := parseWindowsRDPFinding("0\r\n"); got == nil || got.Category != "rdp" {
		t.Fatalf("enabled RDP should produce rdp finding, got %+v", got)
	}
}

func TestParseWindowsDefenderFinding(t *testing.T) {
	if got := parseWindowsDefenderFinding("Normal"); got != nil {
		t.Fatalf("running Defender produced finding: %+v", got)
	}
	if got := parseWindowsDefenderFinding("Not Running"); got == nil || got.Category != "antivirus" {
		t.Fatalf("stopped Defender should produce antivirus finding, got %+v", got)
	}
}

func TestParseWindowsFailedLoginFinding(t *testing.T) {
	if got := parseWindowsFailedLoginFinding("10"); got != nil {
		t.Fatalf("10 failed logins should not trigger finding, got %+v", got)
	}
	if got := parseWindowsFailedLoginFinding("15\r\n"); got == nil || got.Category != "login" {
		t.Fatalf("15 failed logins should trigger login finding, got %+v", got)
	}
}
