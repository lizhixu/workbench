package sysinfo

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"time"
)

type winLocalUser struct {
	Name        string          `json:"Name"`
	Enabled     *bool           `json:"Enabled"`
	Disabled    *bool           `json:"Disabled"`
	SID         json.RawMessage `json:"SID"`
	Description string          `json:"Description"`
}

func extractSIDString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Value string `json:"Value"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.Value)
	}
	return ""
}

func isWindowsSystemAccount(name, sid string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "guest", "defaultaccount", "wdagutilityaccount", "krbtgt":
		return true
	}
	for _, suffix := range []string{"-501", "-503", "-504"} {
		if strings.HasSuffix(sid, suffix) {
			return true
		}
	}
	return false
}

// parseWindowsUsersJSON parses PowerShell Get-LocalUser / Win32_UserAccount JSON
// output (handling both single-object and array outputs) into structured User rows.
func parseWindowsUsersJSON(raw string) []User {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var items []winLocalUser
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil
		}
	} else if strings.HasPrefix(trimmed, "{") {
		var single winLocalUser
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil
		}
		items = []winLocalUser{single}
	} else {
		return nil
	}

	out := make([]User, 0, len(items))
	for _, it := range items {
		name := strings.TrimSpace(it.Name)
		if name == "" {
			continue
		}
		sid := extractSIDString(it.SID)
		loginOK := true
		if it.Enabled != nil {
			loginOK = *it.Enabled
		} else if it.Disabled != nil {
			loginOK = !*it.Disabled
		}
		shell := strings.TrimSpace(it.Description)
		if shell == "" {
			if loginOK {
				shell = "PowerShell"
			} else {
				shell = "Disabled"
			}
		}
		out = append(out, User{
			Name:     name,
			UID:      sid,
			GID:      "-",
			Home:     `C:\Users\` + name,
			Shell:    shell,
			LoginOK:  loginOK,
			IsSystem: isWindowsSystemAccount(name, sid),
		})
	}
	return out
}

type winLoginEvent struct {
	User      string `json:"user"`
	From      string `json:"from"`
	LogonType string `json:"logon_type"`
	Started   string `json:"started"`
}

// parseWindowsLoginsJSON parses PowerShell Security Event 4624 JSON output
// (handling both single-object and array outputs) into loginEntry rows.
func parseWindowsLoginsJSON(raw string) []loginEntry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var items []winLoginEvent
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil
		}
	} else if strings.HasPrefix(trimmed, "{") {
		var single winLoginEvent
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil
		}
		items = []winLoginEvent{single}
	} else {
		return nil
	}

	out := make([]loginEntry, 0, len(items))
	for _, it := range items {
		user := strings.TrimSpace(it.User)
		if user == "" {
			continue
		}
		from := strings.TrimSpace(it.From)
		if from == "" || from == "-" {
			from = "local"
		}
		tty := "Console"
		if strings.TrimSpace(it.LogonType) == "10" {
			tty = "RDP"
		}
		out = append(out, loginEntry{
			Type:    "session",
			User:    user,
			Tty:     tty,
			From:    from,
			Started: strings.TrimSpace(it.Started),
		})
	}
	return out
}

func runPowerShellJSON(timeout time.Duration, script string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	wrapped := "[Console]::OutputEncoding=[System.Text.Encoding]::UTF8; " + script
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", wrapped)
	cmd.WaitDelay = 2 * time.Second
	return cmd.Output()
}

func collectWindowsUsers() ([]byte, error) {
	script := `$u = $null; if (Get-Command Get-LocalUser -ErrorAction SilentlyContinue) { $u = Get-LocalUser | Select-Object Name,Enabled,@{n='SID';e={$_.SID.Value}},Description } else { $u = Get-CimInstance Win32_UserAccount -Filter 'LocalAccount=True' | Select-Object Name,Disabled,SID,Description }; if ($null -eq $u) { '[]' } else { $u | ConvertTo-Json -Compress }`
	out, err := runPowerShellJSON(8*time.Second, script)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(string(out))
	users := parseWindowsUsersJSON(raw)
	if users == nil {
		users = []User{}
	}
	return json.Marshal(map[string]any{
		"entries": users,
		"raw":     raw,
	})
}

func collectWindowsLogins() ([]byte, error) {
	script := `$ev = @(Get-WinEvent -FilterHashtable @{LogName='Security';Id=4624} -MaxEvents 120 -ErrorAction SilentlyContinue | ForEach-Object { $x = [xml]$_.ToXml(); $d = @{}; foreach ($n in $x.Event.EventData.Data) { $d[$n.Name] = $n.'#text' }; if ($d['LogonType'] -in @('2','10','11') -and $d['TargetUserName'] -notmatch '\$$') { [pscustomobject]@{ user=$d['TargetUserName']; from=$d['IpAddress']; logon_type=$d['LogonType']; started=$_.TimeCreated.ToString('yyyy-MM-dd HH:mm:ss') } } } | Select-Object -First 30); if ($ev.Count -eq 0) { '[]' } else { $ev | ConvertTo-Json -Compress }`
	out, err := runPowerShellJSON(10*time.Second, script)
	if err != nil {
		return json.Marshal(map[string]any{"entries": []loginEntry{}, "raw": ""})
	}
	entries := parseWindowsLoginsJSON(string(out))
	if entries == nil {
		entries = []loginEntry{}
	}
	return json.Marshal(map[string]any{
		"entries": entries,
		"raw":     "",
	})
}
