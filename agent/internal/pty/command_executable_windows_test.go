//go:build windows

package pty

import "testing"

// TestCommandExecutable pins how Open picks the binary it pre-checks with
// exec.LookPath: the first word of the command line, unquoted.
func TestCommandExecutable(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"blank", "   ", ""},
		{"single", "cmd.exe", "cmd.exe"},
		{"with args", "powershell.exe -NoLogo", "powershell.exe"},
		{"quoted path with spaces", `"C:\Program Files\Git\bin\bash.exe" --login`, `C:\Program Files\Git\bin\bash.exe`},
		{"missing binary", "watchman-definitely-not-a-binary-xyz", "watchman-definitely-not-a-binary-xyz"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandExecutable(tc.in); got != tc.want {
				t.Errorf("commandExecutable(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
