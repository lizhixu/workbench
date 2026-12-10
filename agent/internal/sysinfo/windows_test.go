package sysinfo

import (
	"strings"
	"testing"
)

func TestParseWindowsUsersJSON(t *testing.T) {
	arr := `[
		{"Name":"Administrator","Enabled":true,"SID":{"Value":"S-1-5-21-100-500"},"Description":"Built-in admin"},
		{"Name":"Guest","Enabled":false,"SID":"S-1-5-21-100-501","Description":""},
		{"Name":"ops","Disabled":false,"SID":"S-1-5-21-100-1001","Description":""}
	]`
	users := parseWindowsUsersJSON(arr)
	if len(users) != 3 {
		t.Fatalf("got %d users, want 3: %+v", len(users), users)
	}
	if !users[0].LoginOK || users[0].IsSystem || users[0].UID != "S-1-5-21-100-500" {
		t.Errorf("admin user mismatch: %+v", users[0])
	}
	if users[1].LoginOK || !users[1].IsSystem || users[1].Shell != "Disabled" {
		t.Errorf("guest user mismatch: %+v", users[1])
	}
	if !users[2].LoginOK || users[2].IsSystem || users[2].Shell != "PowerShell" {
		t.Errorf("ops user mismatch: %+v", users[2])
	}

	// Single object emitted by PowerShell ConvertTo-Json when count == 1.
	single := `{"Name":"Administrator","Enabled":true,"SID":"S-1-5-21-100-500","Description":""}`
	if got := parseWindowsUsersJSON(single); len(got) != 1 || got[0].Name != "Administrator" {
		t.Fatalf("single user object parse failed: %+v", got)
	}

	if got := parseWindowsUsersJSON("[]"); len(got) != 0 {
		t.Fatalf("empty array should return 0 users, got %d", len(got))
	}
}

func TestParseWindowsLoginsJSON(t *testing.T) {
	arr := `[
		{"user":"Administrator","from":"203.0.113.5","logon_type":"10","started":"2026-12-08 10:00:00"},
		{"user":"ops","from":"-","logon_type":"2","started":"2026-12-08 09:00:00"}
	]`
	entries := parseWindowsLoginsJSON(arr)
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(entries), entries)
	}
	if entries[0].Tty != "RDP" || entries[0].From != "203.0.113.5" || entries[0].Type != "session" {
		t.Errorf("RDP login mismatch: %+v", entries[0])
	}
	if entries[1].Tty != "Console" || entries[1].From != "local" {
		t.Errorf("Console login mismatch: %+v", entries[1])
	}

	single := `{"user":"Administrator","from":"","logon_type":"11","started":"2026-12-08 08:00:00"}`
	if got := parseWindowsLoginsJSON(single); len(got) != 1 || got[0].Tty != "Console" || got[0].From != "local" {
		t.Fatalf("single login object parse failed: %+v", got)
	}

	if got := parseWindowsLoginsJSON("invalid"); len(got) != 0 {
		t.Fatalf("malformed json should return 0 entries, got %d", len(got))
	}
}

// TestWindowsUsersScriptFallsBackToCIM: Get-LocalUser is missing or throws on
// some Windows builds; the script must catch it and fall back to CIM.
func TestWindowsUsersScriptFallsBackToCIM(t *testing.T) {
	for _, want := range []string{
		"try",
		"catch",
		"Get-LocalUser -ErrorAction Stop",
		"$null -eq $u",
		"Get-CimInstance Win32_UserAccount",
	} {
		if !strings.Contains(windowsUsersScript, want) {
			t.Errorf("windowsUsersScript missing %q:\n%s", want, windowsUsersScript)
		}
	}
	// PowerShell 5.1 has no -AsHashtable or null-coalescing syntax.
	for _, forbidden := range []string{"-AsHashtable", "??", "?:"} {
		if strings.Contains(windowsUsersScript, forbidden) {
			t.Errorf("windowsUsersScript uses PowerShell 7-only syntax %q", forbidden)
		}
	}
}

// TestWindowsLoginsScriptFiltersLogonTypeEarly: the event query itself must
// restrict LogonType, otherwise service/SMB logons fill MaxEvents and crowd
// out the interactive/RDP sessions operators care about.
func TestWindowsLoginsScriptFiltersLogonTypeEarly(t *testing.T) {
	for _, want := range []string{"-FilterXPath", "LogonType", `"2"`, `"7"`, `"10"`, `"11"`} {
		if !strings.Contains(windowsLoginsScript, want) {
			t.Errorf("windowsLoginsScript missing %q:\n%s", want, windowsLoginsScript)
		}
	}
	for _, forbidden := range []string{"-AsHashtable", "??", "?:"} {
		if strings.Contains(windowsLoginsScript, forbidden) {
			t.Errorf("windowsLoginsScript uses PowerShell 7-only syntax %q", forbidden)
		}
	}
}
