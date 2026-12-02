package apps

import "testing"

func TestParseContainerStatusOutput(t *testing.T) {
	cases := []struct {
		name      string
		stdout    string
		state     string
		startedAt string
	}{
		{
			name:      "plain docker inspect output",
			stdout:    "running|2026-11-30T10:00:00.123456789Z\n",
			state:     "running",
			startedAt: "2026-11-30T10:00:00.123456789Z",
		},
		{
			name:   "posix fallback missing",
			stdout: "missing\n",
			state:  "missing",
		},
		{
			// 旧版 Windows agent 把 powershell 交互 banner 与提示符混进
			// stdout：只能认最后一行合法状态，不能把 banner 当状态展示。
			name: "powershell noise around the state",
			stdout: "Windows PowerShell 5.1\r\nCopyright (C) Microsoft Corporation.\r\n" +
				"PS D:\\> if ($LASTEXITCODE -eq 0) { $out } else { \"missing\" }\r\nmissing\r\n",
			state: "missing",
		},
		{
			name:   "noise only degrades to unknown",
			stdout: "Windows PowerShell 5.1\nCopyright (C) Microsoft Corporation.\n",
			state:  "",
		},
		{
			name:      "exited keeps started_at",
			stdout:    "\r\nexited|2026-11-01T00:00:00Z\r\n",
			state:     "exited",
			startedAt: "2026-11-01T00:00:00Z",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, startedAt := parseContainerStatusOutput(c.stdout)
			if state != c.state || startedAt != c.startedAt {
				t.Fatalf("got (%q, %q), want (%q, %q)", state, startedAt, c.state, c.startedAt)
			}
		})
	}
}
