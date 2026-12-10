package apps

import (
	"strings"
	"testing"
)

// The one-click Docker installer must not depend on get.docker.com alone:
// mainland-China hosts routinely cannot resolve that name, which turned the
// button into a guaranteed failure. Keep all three mirrors and the official
// script in the script, and make auto dispatch on the host's region instead of
// a hardcoded priority (a fixed "mirrors first" order made every overseas
// install wait through three guaranteed timeouts).
func TestDockerInstallScriptAutoByRegion(t *testing.T) {
	cn := buildDockerInstallScript(dockerInstallSourceAuto, dockerInstallRegionCN)
	intl := buildDockerInstallScript(dockerInstallSourceAuto, dockerInstallRegionIntl)
	unknown := dockerInstallScript

	for name, script := range map[string]string{"cn": cn, "intl": intl, "unknown": unknown} {
		for _, mirror := range []string{
			"https://mirrors.aliyun.com/docker-ce",
			"https://mirrors.huaweicloud.com/docker-ce",
			"https://mirrors.tuna.tsinghua.edu.cn/docker-ce",
		} {
			if !strings.Contains(script, mirror) {
				t.Errorf("%s script is missing the mirror %s", name, mirror)
			}
		}
		if !strings.Contains(script, "get.docker.com") {
			t.Errorf("%s script lost the official fallback", name)
		}
		if !strings.Contains(script, `case "$DOCKER_INSTALL_REGION" in`) {
			t.Errorf("%s script has no region dispatcher; auto must branch on where the host is", name)
		}
		if strings.Contains(script, "{{") {
			t.Errorf("%s script has an unreplaced placeholder", name)
		}
	}

	if !strings.Contains(cn, `DOCKER_INSTALL_REGION="cn"`) {
		t.Error("mainland script did not carry the cn region")
	}
	if !strings.Contains(intl, `DOCKER_INSTALL_REGION="intl"`) {
		t.Error("overseas script did not carry the intl region")
	}
	if !strings.Contains(unknown, `DOCKER_INSTALL_REGION="unknown"`) {
		t.Error("default script must leave the region unknown, not pretend to know it")
	}

	// Mainland goes straight to the mirror set; overseas goes straight to the
	// official script. Neither may try the other path first.
	cnBranch := cn[strings.Index(cn, "cn)\n"):]
	cnBranch = cnBranch[:strings.Index(cnBranch, ";;")]
	if strings.Index(cnBranch, "install_from_mirrors") > strings.Index(cnBranch, "install_from_official") {
		t.Error("mainland hosts must try the domestic mirrors before the official script")
	}
	intlBranch := intl[strings.Index(intl, "intl)\n"):]
	intlBranch = intlBranch[:strings.Index(intlBranch, ";;")]
	if strings.Index(intlBranch, "install_from_official") > strings.Index(intlBranch, "install_from_mirrors") {
		t.Error("overseas hosts must try the official script before the domestic mirrors")
	}
	// Both paths still fall back to the other one when the chosen installer
	// itself fails, otherwise a host with a stale geo record has no recovery.
	if strings.Count(cn, "falling back to the official script") < 1 ||
		strings.Count(intl, "falling back to the domestic mirrors") < 1 {
		t.Error("auto must fall back across paths when the chosen one fails")
	}
}

// The region decides the auto path, so the classification table is pinned:
// only a recognized mainland province/country is domestic, everything else
// (overseas region, SAR, empty geo lookup) is not.
func TestDockerInstallRegionOf(t *testing.T) {
	cases := map[string]dockerInstallRegion{
		"浙江省-杭州市":        dockerInstallRegionCN,
		"浙江 杭州":          dockerInstallRegionCN,
		"Zhejiang-杭州":    dockerInstallRegionCN,
		"Inner Mongolia": dockerInstallRegionCN,
		"广东省深圳市":         dockerInstallRegionCN,
		"中国":             dockerInstallRegionCN,
		"中国大陆":           dockerInstallRegionCN,
		"Tokyo":          dockerInstallRegionIntl,
		"东京":             dockerInstallRegionIntl,
		"Singapore":      dockerInstallRegionIntl,
		"香港":             dockerInstallRegionIntl,
		"中国香港":           dockerInstallRegionIntl,
		"":               dockerInstallRegionUnknown,
		"   ":            dockerInstallRegionUnknown,
	}
	for location, want := range cases {
		if got := dockerInstallRegionOf(location); got != want {
			t.Errorf("dockerInstallRegionOf(%q) = %q, want %q", location, got, want)
		}
	}
}

// The caller picks the install path; the substitution must stay a keyword and
// never become caller text spliced into the script.
func TestDockerInstallScriptSourceSelection(t *testing.T) {
	if !strings.Contains(dockerInstallScript, `DOCKER_INSTALL_SOURCE="auto"`) {
		t.Error("default script must default to the auto source")
	}
	if !strings.Contains(dockerInstallScript, `case "$DOCKER_INSTALL_SOURCE" in`) {
		t.Fatal("install script has no source dispatcher")
	}
	officialScript := buildDockerInstallScript(dockerInstallSourceOfficial, dockerInstallRegionUnknown)
	if !strings.Contains(officialScript, `DOCKER_INSTALL_SOURCE="official"`) {
		t.Error("official source was not substituted into the script")
	}
	if strings.Contains(officialScript, "{{SOURCE}}") || strings.Contains(officialScript, "{{REGION}}") {
		t.Error("placeholder was left unreplaced")
	}
	mirrorScript := buildDockerInstallScript(dockerInstallSourceMirror, dockerInstallRegionUnknown)
	if !strings.Contains(mirrorScript, `DOCKER_INSTALL_SOURCE="mirror"`) {
		t.Error("mirror source was not substituted into the script")
	}

	for _, raw := range []string{"", "auto", "AUTO", " official ", "mirror"} {
		if _, err := parseDockerInstallSource(raw); err != nil {
			t.Errorf("parseDockerInstallSource(%q) = %v, want it accepted", raw, err)
		}
	}
	if _, err := parseDockerInstallSource("aliyun"); err == nil {
		t.Error("unknown install source must be rejected instead of silently falling back")
	}
}

// A failed install must exit non-zero with an actionable message instead of
// reporting success (the old script could not do this: `curl | sh` with a
// DNS failure still left the shell running).
func TestDockerInstallScriptFailsLoudly(t *testing.T) {
	if !strings.Contains(dockerInstallScript, "exit 1") {
		t.Error("install script has no failure exit path")
	}
	if !strings.Contains(dockerInstallScript, "command -v docker") {
		t.Error("install script must verify the docker binary after installing")
	}
	// Both init systems are in scope: systemd on mainstream distros, sysvinit
	// elsewhere (the previous script only called systemctl/service blindly).
	if !strings.Contains(dockerInstallScript, "systemctl") || !strings.Contains(dockerInstallScript, "service docker start") {
		t.Error("install script must start the daemon on both systemd and sysvinit hosts")
	}
}

func TestDockerInstallScriptSupportsAlinux3(t *testing.T) {
	if !strings.Contains(dockerInstallScript, "alinux") {
		t.Fatal("docker_repo_distro must map alinux (Alibaba Cloud Linux 3) to the centos tree")
	}
	if !strings.Contains(dockerInstallScript, `s/\$releasever/8/g`) {
		t.Error("install_rpm must pin $releasever to 8 in docker-ce.repo on Alibaba Cloud Linux 3")
	}
}

// A host whose dpkg frontend lock is held by another apt/dpkg process (a
// boot-time unattended-upgrades run, a manual upgrade) used to fail every
// mirror with the same "Could not get lock" error: three mirrors x two package
// sets = six identical failures, then the official fallback died the same way.
// The installer must wait for the lock, and when it truly stays busy stop the
// mirror loop instead of repeating the error and tear down its own repo file.
func TestDockerInstallScriptWaitsForDpkgLock(t *testing.T) {
	for _, want := range []string{
		// apt waits instead of dying on the lock.
		"DPkg::Lock::Timeout=120",
		// Even a non-English host must emit the exact lock message we grep.
		"LC_ALL=C apt-get",
		// Lock errors are recognised, not just echoed.
		"Could not get lock",
		// No remaining path is worth trying while the lock is held.
		`[ "$_rc" -eq 2 ] && lock_busy=1`,
		"Another apt/dpkg process holds the dpkg frontend lock",
		"while fuser /var/lib/dpkg/lock-frontend",
	} {
		if !strings.Contains(dockerInstallScript, want) {
			t.Errorf("install script missing %q", want)
		}
	}
	// A lock hit must abort the mirror loop before trying the next mirror:
	// the per-mirror failure text has to come after the rc=2 branch.
	lockBranch := strings.Index(dockerInstallScript, `if [ "$_rc" -eq 2 ]; then`)
	nextMirror := strings.Index(dockerInstallScript, "mirror failed, trying the next one")
	if lockBranch < 0 || nextMirror < 0 || lockBranch > nextMirror {
		t.Error("dpkg-lock branch must precede the next-mirror retry inside the mirror loop")
	}
}

// Downloads retry transient resets rather than failing the whole path on one
// curl 35. The loop lives in POSIX sh because BusyBox wget has no retry flag.
func TestDockerInstallScriptFetchRetryLoop(t *testing.T) {
	for _, want := range []string{
		`while [ "$_i" -le 3 ]`,
		"curl -fsSL --connect-timeout 8 --max-time 30",
		"wget -q -T 30",
		"sleep 1",
	} {
		if !strings.Contains(dockerInstallScript, want) {
			t.Errorf("fetch retry loop missing %q", want)
		}
	}
	for _, unwanted := range []string{"--retry 2", "-t 2"} {
		if strings.Contains(dockerInstallScript, unwanted) {
			t.Errorf("fetch still uses unsupported retry flag %q", unwanted)
		}
	}
}

// apt output goes to a private mktemp file cleaned up by trap, never a fixed
// shared /tmp name.
func TestDockerInstallScriptPrivateAptLog(t *testing.T) {
	if strings.Contains(dockerInstallScript, "APT_LOCK_FILE=/tmp/watchman-apt.log") {
		t.Error("APT_LOCK_FILE must not be a fixed /tmp path")
	}
	for _, want := range []string{
		`APT_LOCK_FILE="$(mktemp`,
		`OFFICIAL_LOG="$(mktemp`,
		`trap 'rm -f "$APT_LOCK_FILE" "$OFFICIAL_LOG"' EXIT`,
	} {
		if !strings.Contains(dockerInstallScript, want) {
			t.Errorf("install script missing %q", want)
		}
	}
}

// The official script runs apt too: its lock failure must be classified as
// lock contention in every source mode, not as "get.docker.com unreachable".
func TestDockerInstallScriptOfficialDetectsDpkgLock(t *testing.T) {
	fn := dockerInstallScript[strings.Index(dockerInstallScript, "install_from_official() {"):]
	fn = fn[:strings.Index(fn, "\n}\n")]
	for _, want := range []string{`LC_ALL=C sh /tmp/watchman-get-docker.sh`, `>"$OFFICIAL_LOG" 2>&1`, `grep -qi 'Could not get lock' "$OFFICIAL_LOG"`, "apt_lock_hint", "return 2"} {
		if !strings.Contains(fn, want) {
			t.Errorf("install_from_official missing %q", want)
		}
	}
	off := dockerInstallScript[strings.Index(dockerInstallScript, "    official)\n"):]
	off = off[:strings.Index(off, ";;")]
	if !strings.Contains(off, `[ "$_rc" -eq 2 ] && lock_busy=1`) {
		t.Error("official mode must set lock_busy on a dpkg lock hit")
	}
	intl := dockerInstallScript[strings.Index(dockerInstallScript, "intl)\n"):]
	intl = intl[:strings.Index(intl, ";;")]
	if strings.Index(intl, "lock_busy=1") < 0 || strings.Index(intl, "lock_busy=1") > strings.Index(intl, "install_from_mirrors") {
		t.Error("overseas auto must stop before the mirrors when the official script hits the dpkg lock")
	}
}

// Without fuser the lock hint still names the holder via lsof or pgrep.
func TestDockerInstallScriptLockHintFallbacks(t *testing.T) {
	for _, want := range []string{
		"command -v fuser",
		"lsof /var/lib/dpkg/lock-frontend",
		"pgrep -a 'apt|dpkg'",
	} {
		if !strings.Contains(dockerInstallScript, want) {
			t.Errorf("apt_lock_hint missing fallback %q", want)
		}
	}
}
