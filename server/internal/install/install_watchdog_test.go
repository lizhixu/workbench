package install

import (
	"strings"
	"testing"
)

func watchdogSection(t *testing.T, script string) string {
	t.Helper()
	start := strings.Index(script, "$ErrorActionPreference = 'SilentlyContinue'")
	end := strings.Index(script, "'@ -Encoding UTF8")
	if start < 0 || end < start {
		t.Fatal("watchdog body not found")
	}
	return script[start:end]
}

// A ' in a value spliced into a PowerShell single-quoted string must be
// doubled, otherwise it terminates the string and injects code.
func TestWindowsWatchdogEscapesSingleQuotes(t *testing.T) {
	script := windowsInstallScript("https://p.example", "to'k", "pk'1", "")
	wd := watchdogSection(t, script)
	if !strings.Contains(wd, `-enroll "to''k"`) {
		t.Errorf("token quote not escaped in watchdog:\n%s", wd)
	}
	if !strings.Contains(wd, `-upgrade-pubkey "pk''1"`) {
		t.Errorf("pubkey quote not escaped in watchdog:\n%s", wd)
	}
	if strings.Contains(wd, "to'k") || strings.Contains(wd, "pk'1") {
		t.Errorf("unescaped quote leaked into watchdog:\n%s", wd)
	}
}

// After registration (state.json exists) the watchdog must relaunch without
// -enroll.
func TestWindowsWatchdogSkipsEnrollAfterRegistration(t *testing.T) {
	wd := watchdogSection(t, windowsInstallScript("https://p.example", "tok123", "", ""))
	if !strings.Contains(wd, "Test-Path -LiteralPath $state") {
		t.Error("watchdog must check state.json with Test-Path")
	}
	run := wd[strings.Index(wd, "$runArgs = "):]
	run = run[:strings.Index(run, "\n")]
	if strings.Contains(run, "-enroll") {
		t.Errorf("post-registration args must not carry -enroll: %s", run)
	}
	if !strings.Contains(wd, "{ $runArgs } else { $enrollArgs }") {
		t.Error("watchdog must pick $runArgs once registered")
	}
}

// The watchdog must refresh PATH/DOCKER_HOST from the machine environment
// before launching the agent: the Task Scheduler process environment is frozen
// at boot, so changes made later (e.g. installing docker) never reach the
// agent otherwise.
func TestWindowsWatchdogRefreshesMachineEnvironment(t *testing.T) {
	wd := watchdogSection(t, windowsInstallScript("https://p.example", "tok123", "", ""))
	for _, want := range []string{
		`Session Manager\Environment`,
		`$env:Path = $menv.Path`,
		`$env:DOCKER_HOST = $menv.DOCKER_HOST`,
	} {
		if !strings.Contains(wd, want) {
			t.Errorf("watchdog must refresh machine environment, missing %q:\n%s", want, wd)
		}
	}
	if strings.Index(wd, "$menv") > strings.Index(wd, "Start-Process -FilePath $bin") {
		t.Error("environment refresh must happen before Start-Process")
	}
}

func TestWindowsWatchdogACLAndArch(t *testing.T) {
	script := windowsInstallScript("https://p.example", "tok123", "", "")
	acl := strings.Index(script, "icacls $watchdog /inheritance:r")
	if acl < 0 || acl < strings.Index(script, "'@ -Encoding UTF8") || acl > strings.Index(script, "Register-ScheduledTask") {
		t.Error("watchdog .ps1 must be ACL-restricted right after it is written")
	}
	for _, want := range []string{"*S-1-5-18:(F)", "*S-1-5-32-544:(F)", "PROCESSOR_ARCHITEW6432 -match 'ARM64'"} {
		if !strings.Contains(script, want) {
			t.Errorf("windowsInstallScript missing %q", want)
		}
	}
}
