// Package apps provides application templates and Docker installation utilities.
package apps

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"watchman/proto/agentpb"
	"watchman/server/internal/rpc"
)

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Handlers manages legacy App Store read-only routes and host-level Docker utilities.
type Handlers struct {
	reg *rpc.Registry
}

// NewHandlers creates a new apps handler instance.
func NewHandlers(reg *rpc.Registry) *Handlers {
	return &Handlers{reg: reg}
}

// Register mounts read-only routes on rg and mutating routes on writeRG.
func (h *Handlers) Register(rg, writeRG *gin.RouterGroup) {
	rg.GET("/apps/catalog", h.getCatalog)
	writeRG.POST("/hosts/:id/docker/install-script", h.installDockerScript)
}

func (h *Handlers) getCatalog(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": Catalog})
}

// dockerInstallSource is the install path the caller picked:
//   - auto: decide from where the host actually is — mainland-China hosts use
//     the domestic docker-ce mirrors (get.docker.com is routinely unreachable
//     there), overseas hosts use the official convenience script (the three
//     domestic mirrors are three guaranteed timeouts from there)
//   - official: get.docker.com only
//   - mirror: domestic docker-ce mirrors only, for hosts that must not reach
//     get.docker.com
//
// The value comes from a fixed allowlist; the script text is still entirely
// server-side, so a client can choose a path but can never inject commands.
type dockerInstallSource string

const (
	dockerInstallSourceAuto     dockerInstallSource = "auto"
	dockerInstallSourceOfficial dockerInstallSource = "official"
	dockerInstallSourceMirror   dockerInstallSource = "mirror"
)

// dockerInstallRegion is where the host sits, as far as the panel can tell.
// auto dispatches on it: mainland → mirrors, overseas → official, unknown →
// the historic mirrors-then-official fallback (a host with no registration
// geo data is more often a mainland box than an overseas one, and the official
// script has never been the safer first bet there).
type dockerInstallRegion string

const (
	dockerInstallRegionCN      dockerInstallRegion = "cn"
	dockerInstallRegionIntl    dockerInstallRegion = "intl"
	dockerInstallRegionUnknown dockerInstallRegion = "unknown"
)

// dockerInstallRegionOf classifies the registration location string the agent
// stored ("浙江省-杭州市" inland, "Tokyo" overseas, "" when the geo lookup
// failed). Only a recognized mainland province/country counts as domestic —
// an unrecognized name is treated as overseas, because ip-api always answers
// with a real region name and the mainland names are a closed set.
func dockerInstallRegionOf(location string) dockerInstallRegion {
	loc := strings.TrimSpace(location)
	if loc == "" {
		return dockerInstallRegionUnknown
	}
	if rpc.IsMainlandLocation(loc) {
		return dockerInstallRegionCN
	}
	return dockerInstallRegionIntl
}

// parseDockerInstallSource normalizes the optional request value. An absent
// value keeps the auto path, so older clients and direct API callers still get
// the region-aware choice.
func parseDockerInstallSource(raw string) (dockerInstallSource, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(dockerInstallSourceAuto):
		return dockerInstallSourceAuto, nil
	case string(dockerInstallSourceOfficial):
		return dockerInstallSourceOfficial, nil
	case string(dockerInstallSourceMirror):
		return dockerInstallSourceMirror, nil
	default:
		return "", fmt.Errorf("安装源非法: %q（可选 auto / official / mirror）", raw)
	}
}

// buildDockerInstallScript returns the installer with the chosen source and
// the host region baked in. Only allowlisted keywords are substituted — never
// caller text.
func buildDockerInstallScript(src dockerInstallSource, region dockerInstallRegion) string {
	if src == "" {
		src = dockerInstallSourceAuto
	}
	if region == "" {
		region = dockerInstallRegionUnknown
	}
	r := strings.NewReplacer(
		"{{SOURCE}}", string(src),
		"{{REGION}}", string(region),
	)
	return r.Replace(dockerInstallScriptTemplate)
}

// dockerInstallScript is the default (auto, unknown region) script, kept for
// callers/tests that just want the unmodified installer text.
var dockerInstallScript = buildDockerInstallScript(dockerInstallSourceAuto, dockerInstallRegionUnknown)

// dockerInstallScriptTemplate is the one-click Docker installer pushed to the
// agent. The source selector and the host region at the bottom are filled in
// by buildDockerInstallScript.
//
// Domestic hosts frequently cannot even resolve get.docker.com (blocked or
// hijacked DNS); overseas hosts pay three guaranteed timeouts on the domestic
// mirrors before the attempt that works. `auto` therefore dispatches on where
// the host sits (decided by the panel from the registration geo data, not by
// a hardcoded priority): mainland → mirrors, overseas → official, unknown →
// the historic mirrors-then-official fallback. The script always runs on the
// target host, never in the browser, so the commands executed cannot be
// tampered with by clients.
var dockerInstallScriptTemplate = `#!/bin/sh
# Watchman one-click Docker installer.
set -u

# Server-substituted allowlisted values: auto | official | mirror, and the host
# region cn | intl | unknown (only read by the auto path).
DOCKER_INSTALL_SOURCE="{{SOURCE}}"
DOCKER_INSTALL_REGION="{{REGION}}"

if command -v docker >/dev/null 2>&1; then
    echo "Docker is already installed."
    docker --version
    exit 0
fi

log() { echo "[watchman] $*"; }

# fetch URL OUTFILE — curl first, wget fallback (minimal images often lack curl).
# Transient TLS resets (curl 35 "Recv failure: Connection reset by peer") are
# common on filtered links; retry in a plain POSIX loop (BusyBox wget has no
# -t flag), otherwise a single reset costs us the whole mirror/official path.
fetch() {
    _url="$1"; _out="$2"; _i=1
    while [ "$_i" -le 3 ]; do
        if command -v curl >/dev/null 2>&1; then
            curl -fsSL --connect-timeout 8 --max-time 30 "$_url" -o "$_out" && return 0
        elif command -v wget >/dev/null 2>&1; then
            wget -q -T 30 -O "$_out" "$_url" && return 0
        else
            log "neither curl nor wget is available"
            return 1
        fi
        if [ "$_i" -lt 3 ]; then
            log "download attempt $_i failed, retrying: $_url"
            sleep 1
        fi
        _i=$((_i + 1))
    done
    return 1
}

# Another apt/dpkg process (unattended-upgrades, a manual upgrade, a distro
# installer) holds the dpkg frontend lock right after boot. Report it in the
# operator's terms and hand over the exact wait command instead of echoing
# apt's raw error once per mirror.
apt_lock_hint() {
    _pids=""
    if command -v fuser >/dev/null 2>&1; then
        _pids="$(fuser /var/lib/dpkg/lock-frontend 2>/dev/null | tr -s ' ' ' ')"
        if [ -n "$_pids" ]; then
            log "the dpkg frontend lock is held by pid(s):$_pids"
        fi
        log "wait for it to finish, then retry:"
        log "  while fuser /var/lib/dpkg/lock-frontend >/dev/null 2>&1; do sleep 2; done"
    elif command -v lsof >/dev/null 2>&1; then
        lsof /var/lib/dpkg/lock-frontend 2>/dev/null | while IFS= read -r _l; do log "  $_l"; done
        log "wait for it to finish, then retry:"
        log "  while lsof /var/lib/dpkg/lock-frontend >/dev/null 2>&1; do sleep 2; done"
    else
        if command -v pgrep >/dev/null 2>&1; then
            pgrep -a 'apt|dpkg' 2>/dev/null | while IFS= read -r _l; do log "  $_l"; done
        fi
        log "wait for it to finish, then retry:"
        log "  while pgrep 'apt|dpkg' >/dev/null 2>&1; do sleep 2; done"
    fi
}

# Private per-run log files (a fixed /tmp name is shared across runs and
# writable by other local users); removed on every exit path.
APT_LOCK_FILE="$(mktemp /tmp/watchman-apt.XXXXXX 2>/dev/null)" || APT_LOCK_FILE="/tmp/watchman-apt.$$.log"
OFFICIAL_LOG="$(mktemp /tmp/watchman-official.XXXXXX 2>/dev/null)" || OFFICIAL_LOG="/tmp/watchman-official.$$.log"
trap 'rm -f "$APT_LOCK_FILE" "$OFFICIAL_LOG"' EXIT

# apt_try LOGFILE ARGS... — apt-get that waits for the dpkg lock instead of
# dying on it. A fresh host routinely has an unattended-upgrades run in flight;
# failing instantly turned one busy host into "all three mirrors failed".
apt_try() {
    _log="$1"; shift
    LC_ALL=C apt-get -o DPkg::Lock::Timeout=120 "$@" >"$_log" 2>&1
}

# Start the daemon and enable it at boot; best effort on both init systems.
start_docker() {
    if command -v systemctl >/dev/null 2>&1; then
        systemctl enable --now docker 2>/dev/null || systemctl start docker 2>/dev/null || true
    fi
    if ! docker info >/dev/null 2>&1; then
        service docker start 2>/dev/null || true
    fi
}

# Print the Debian/Ubuntu codename (e.g. bookworm, jammy).
debian_codename() {
    if [ -r /etc/os-release ]; then
        # shellcheck disable=SC1091
        . /etc/os-release
        if [ -n "${VERSION_CODENAME:-}" ]; then
            echo "$VERSION_CODENAME"
            return 0
        fi
        if [ -n "${UBUNTU_CODENAME:-}" ]; then
            echo "$UBUNTU_CODENAME"
            return 0
        fi
    fi
    return 1
}

# Package id used in docker-ce repository paths. RHEL rebuilds (Rocky, Alma,
# Alibaba Cloud Linux, Anolis) are served by the centos tree: the mirror does
# not publish those directories, while centos/$releasever/$basearch is ABI
# compatible.
docker_repo_distro() {
    case "$1" in
        ubuntu|debian|centos|rhel|fedora) echo "$1" ;;
        rocky|almalinux|alinux|anolis) echo "centos" ;;
        *) return 1 ;;
    esac
}

# install_apt MIRROR DISTRO — docker-ce from that mirror's apt repository.
install_apt() {
    mirror="$1"; distro="$2"
    code="$(debian_codename)" || { log "cannot detect $distro codename"; return 1; }
    arch="$(dpkg --print-architecture 2>/dev/null || echo amd64)"
    log "configuring apt repository: ${mirror}/linux/${distro} (${code}/${arch})"
    install -m 0755 -d /etc/apt/keyrings || return 1
    if ! fetch "${mirror}/linux/${distro}/gpg" /etc/apt/keyrings/docker.asc; then
        log "failed to fetch the GPG key from ${mirror}"
        return 1
    fi
    chmod a+r /etc/apt/keyrings/docker.asc
    echo "deb [arch=${arch} signed-by=/etc/apt/keyrings/docker.asc] ${mirror}/linux/${distro} ${code} stable" \
        > /etc/apt/sources.list.d/docker.list
    export DEBIAN_FRONTEND=noninteractive
    # A broken third-party source elsewhere in sources.list must not abort
    # the whole run; if this repo is unusable the install below fails and the
    # next mirror is tried. A dpkg lock error is different: every mirror would
    # repeat it verbatim, so stop the loop and tell the operator why.
    apt_try "$APT_LOCK_FILE" update -y
    _rc=$?
    if [ "$_rc" -ne 0 ]; then
        if grep -qi 'Could not get lock' "$APT_LOCK_FILE" 2>/dev/null; then
            log "apt-get update could not acquire the dpkg lock"
            apt_lock_hint
            return 2
        fi
    fi
    apt_try "$APT_LOCK_FILE" install -y -o Dpkg::Options::=--force-confold \
        docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
    _rc=$?
    cat "$APT_LOCK_FILE" 2>/dev/null || true
    if [ "$_rc" -eq 0 ]; then return 0; fi
    if grep -qi 'Could not get lock' "$APT_LOCK_FILE" 2>/dev/null; then
        log "apt-get install could not acquire the dpkg lock"
        apt_lock_hint
        return 2
    fi
    # Older repositories may not carry the buildx/compose plugin packages;
    # retry with the core set so the engine still gets installed.
    log "full package set unavailable, retrying with the core packages"
    apt_try "$APT_LOCK_FILE" install -y -o Dpkg::Options::=--force-confold \
        docker-ce docker-ce-cli containerd.io
    _rc=$?
    cat "$APT_LOCK_FILE" 2>/dev/null || true
    if [ "$_rc" -eq 0 ]; then return 0; fi
    if grep -qi 'Could not get lock' "$APT_LOCK_FILE" 2>/dev/null; then
        log "apt-get install could not acquire the dpkg lock"
        apt_lock_hint
        return 2
    fi
    # Leave no half-configured source behind: a broken docker.list would make
    # every later apt-get update on this host fail too.
    rm -f /etc/apt/sources.list.d/docker.list
    return 1
}

# install_rpm MIRROR DISTRO — docker-ce from that mirror's yum/dnf repository.
install_rpm() {
    mirror="$1"; distro="$2"
    log "configuring yum repository: ${mirror}/linux/${distro}"
    if ! fetch "${mirror}/linux/${distro}/docker-ce.repo" /etc/yum.repos.d/docker-ce.repo; then
        log "failed to fetch the repo file from ${mirror}"
        return 1
    fi
    # Alibaba Cloud Linux 3 reports $releasever=3 (and 4 reports 4), whereas the
    # CentOS docker-ce tree publishes ABI-compatible major versions 8 / 9. Pin
    # $releasever in the repo file directly so dnf does not 404 even when
    # dnf-plugin-releasever-adapter is absent.
    if [ "${ID:-}" = "alinux" ]; then
        case "${VERSION_ID:-}" in
            4*) sed -i 's/\$releasever/9/g' /etc/yum.repos.d/docker-ce.repo 2>/dev/null || true ;;
            *)  sed -i 's/\$releasever/8/g' /etc/yum.repos.d/docker-ce.repo 2>/dev/null || true ;;
        esac
    fi
    if command -v dnf >/dev/null 2>&1; then
        dnf install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin && return 0
    else
        yum install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin && return 0
    fi
    log "full package set unavailable, retrying with the core packages"
    if command -v dnf >/dev/null 2>&1; then
        dnf install -y docker-ce docker-ce-cli containerd.io && return 0
    else
        yum install -y docker-ce docker-ce-cli containerd.io && return 0
    fi
    rm -f /etc/yum.repos.d/docker-ce.repo
    return 1
}

install_from_mirrors() {
    if [ ! -r /etc/os-release ]; then
        log "cannot read /etc/os-release, skipping the mirror path"
        return 1
    fi
    # shellcheck disable=SC1091
    . /etc/os-release
    if [ "${ID:-}" = "alpine" ]; then
        # Alpine has no docker-ce repository; the distro package set ships the
        # engine and the compose plugin.
        log "Alpine detected, installing from the distribution repository"
        apk add --no-cache docker docker-cli-compose || return 1
        rc-update add docker default 2>/dev/null || true
        return 0
    fi
    repo_distro="$(docker_repo_distro "${ID:-}")" || {
        log "unsupported distribution: ${PRETTY_NAME:-unknown}"
        return 1
    }
    case "$(uname -m)" in
        x86_64|amd64|aarch64|arm64) ;;
        *) log "unsupported architecture: $(uname -m)"; return 1 ;;
    esac

    # Mirror order: Aliyun first (best reachability in mainland China), then
    # Huawei Cloud, then Tsinghua TUNA. The first success wins.
    #
    # Both installers overwrite these two files, so keep whatever the host
    # already had: an operator may have configured a docker-ce repo before the
    # daemon was installed, and a failed run must not delete it.
    APT_LIST=/etc/apt/sources.list.d/docker.list
    YUM_REPO=/etc/yum.repos.d/docker-ce.repo
    if [ -f "$APT_LIST" ]; then cp -p "$APT_LIST" "$APT_LIST.watchman-bak" || true; fi
    if [ -f "$YUM_REPO" ]; then cp -p "$YUM_REPO" "$YUM_REPO.watchman-bak" || true; fi
    mirror_ok() {
        rm -f "$APT_LIST.watchman-bak" "$YUM_REPO.watchman-bak"
        log "installed from $1"
        return 0
    }
    restore_repo_files() {
        if [ -f "$APT_LIST.watchman-bak" ]; then mv -f "$APT_LIST.watchman-bak" "$APT_LIST"
        else rm -f "$APT_LIST"; fi
        if [ -f "$YUM_REPO.watchman-bak" ]; then mv -f "$YUM_REPO.watchman-bak" "$YUM_REPO"
        else rm -f "$YUM_REPO"; fi
    }
    for mirror in \
        "https://mirrors.aliyun.com/docker-ce" \
        "https://mirrors.huaweicloud.com/docker-ce" \
        "https://mirrors.tuna.tsinghua.edu.cn/docker-ce"
    do
        log "trying docker-ce mirror: ${mirror}"
        case "$repo_distro" in
            ubuntu|debian) install_apt "$mirror" "$repo_distro"; _rc=$? ;;
            *) install_rpm "$mirror" "$repo_distro"; _rc=$? ;;
        esac
        if [ "$_rc" -eq 0 ]; then
            mirror_ok "$mirror"
            return 0
        fi
        if [ "$_rc" -eq 2 ]; then
            # Lock contention, not a mirror problem: another mirror cannot
            # help and neither can the official script (it runs apt too).
            restore_repo_files
            return 2
        fi
        log "mirror failed, trying the next one"
    done
    restore_repo_files
    return 1
}

install_from_official() {
    log "trying the official convenience script: https://get.docker.com"
    if ! fetch https://get.docker.com /tmp/watchman-get-docker.sh; then
        log "cannot download https://get.docker.com (DNS blocked or unreachable)"
        return 1
    fi
    LC_ALL=C sh /tmp/watchman-get-docker.sh >"$OFFICIAL_LOG" 2>&1
    _rc=$?
    cat "$OFFICIAL_LOG" 2>/dev/null || true
    rm -f /tmp/watchman-get-docker.sh
    if [ "$_rc" -eq 0 ]; then return 0; fi
    # The official script runs apt as well; a held dpkg lock is not a
    # reachability problem, so report it as lock contention (rc=2).
    if grep -qi 'Could not get lock' "$OFFICIAL_LOG" 2>/dev/null; then
        log "the official script could not acquire the dpkg lock"
        apt_lock_hint
        return 2
    fi
    return 1
}

log "starting one-click Docker installation (source: ${DOCKER_INSTALL_SOURCE})"
installed=0
lock_busy=0
case "$DOCKER_INSTALL_SOURCE" in
    official)
        log "using the official convenience script only"
        install_from_official; _rc=$?
        [ "$_rc" -eq 0 ] && installed=1
        [ "$_rc" -eq 2 ] && lock_busy=1
        ;;
    mirror)
        log "using the domestic docker-ce mirrors only"
        install_from_mirrors; _rc=$?
        [ "$_rc" -eq 0 ] && installed=1
        [ "$_rc" -eq 2 ] && lock_busy=1
        ;;
    *)
        # auto: dispatch on where this host actually is, so neither side pays
        # the other path's timeouts. Unknown region keeps the historic
        # mirrors-then-official order. A dpkg-lock hit (rc=2) skips every
        # remaining path: the official script runs apt as well.
        case "$DOCKER_INSTALL_REGION" in
            cn)
                log "auto: mainland-China host, using the domestic docker-ce mirrors"
                install_from_mirrors; _rc=$?
                [ "$_rc" -eq 0 ] && installed=1
                if [ "$_rc" -eq 2 ]; then
                    lock_busy=1
                elif [ "$installed" != "1" ]; then
                    log "the domestic mirrors failed, falling back to the official script"
                    install_from_official; _rc=$?
                    [ "$_rc" -eq 0 ] && installed=1
                    [ "$_rc" -eq 2 ] && lock_busy=1
                fi
                ;;
            intl)
                log "auto: overseas host, using the official convenience script"
                install_from_official; _rc=$?
                [ "$_rc" -eq 0 ] && installed=1
                if [ "$_rc" -eq 2 ]; then
                    lock_busy=1
                elif [ "$installed" != "1" ]; then
                    log "the official script failed, falling back to the domestic mirrors"
                    install_from_mirrors; _rc=$?
                    [ "$_rc" -eq 0 ] && installed=1
                    [ "$_rc" -eq 2 ] && lock_busy=1
                fi
                ;;
            *)
                log "auto: host region unknown, trying the domestic mirrors first"
                install_from_mirrors; _rc=$?
                [ "$_rc" -eq 0 ] && installed=1
                if [ "$_rc" -eq 2 ]; then
                    lock_busy=1
                elif [ "$installed" != "1" ]; then
                    log "all domestic mirrors were unusable, falling back to the official script"
                    install_from_official; _rc=$?
                    [ "$_rc" -eq 0 ] && installed=1
                    [ "$_rc" -eq 2 ] && lock_busy=1
                fi
                ;;
        esac
        ;;
esac

if [ "$installed" != "1" ]; then
    log "ERROR: Docker could not be installed."
    if [ "$lock_busy" = "1" ]; then
        log "Another apt/dpkg process holds the dpkg frontend lock, so no mirror or official script could install packages."
        log "Wait for it to finish, then retry the one-click install."
        apt_lock_hint
        exit 1
    fi
    case "$DOCKER_INSTALL_SOURCE" in
        official)
            log "get.docker.com was unreachable from this host. Check DNS/proxy, or retry with the domestic mirror source."
            ;;
        mirror)
            log "None of the docker-ce mirrors were reachable from this host. Retry with the official source (get.docker.com), or install Docker manually."
            ;;
        *)
            log "Neither the docker-ce mirrors nor get.docker.com were usable from this host."
            ;;
    esac
    log "Check the host DNS/proxy settings, or install Docker manually:"
    log "  https://docs.docker.com/engine/install/"
    exit 1
fi

start_docker

if ! command -v docker >/dev/null 2>&1; then
    log "ERROR: the installation step reported success but the docker command is missing"
    exit 1
fi

echo "Docker installation complete."
docker --version
`

// installDockerScript triggers the one-click Docker installation script.
func (h *Handlers) installDockerScript(c *gin.Context) {
	hostID := c.Param("id")
	hub := h.reg.Hub(hostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent offline"})
		return
	}

	// Body is optional so older clients (which post nothing) keep working.
	var body struct {
		Source string `json:"source"`
	}
	_ = c.ShouldBindJSON(&body)
	source, err := parseDockerInstallSource(body.Source)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// auto needs to know whether this host sits in mainland China; the
	// registration geo data is the only region signal the panel owns.
	location := ""
	if agent := h.reg.GetAgent(hostID); agent != nil {
		location = agent.Location
	}
	installScript := buildDockerInstallScript(source, dockerInstallRegionOf(location))

	opID := "dk-inst-" + randomToken(4)
	resultCh := make(chan *agentpb.ExecResult, 1)
	hub.SetRespHandler(opID, func(msg *agentpb.AgentMessage) {
		if msg == nil {
			hub.SetRespHandler(opID, nil)
			resultCh <- nil
			return
		}
		if msg.GetExecResult() == nil {
			// Streaming chunk (ExecOutput): not the result; keep waiting.
			return
		}
		hub.SetRespHandler(opID, nil)
		resultCh <- msg.GetExecResult()
	})

	hub.Send(&agentpb.ServerMessage{
		Payload: &agentpb.ServerMessage_Exec{
			Exec: &agentpb.ExecRequest{
				ExecId:   opID,
				Command:  installScript,
				IsScript: true,
				// The script walks up to three mirrors plus the official
				// fallback before giving up, so a slow link can legitimately
				// take longer than the old single-source 300s budget.
				TimeoutSec: 600,
				// The install script downloads and compiles quietly for
				// long stretches; stall detection must stay off here.
				StallTimeoutSec: 0,
			},
		},
	})

	select {
	case res := <-resultCh:
		if res == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "agent disconnected"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"ok":        res.GetExitCode() == 0,
			"exit_code": res.GetExitCode(),
			"stdout":    string(res.GetStdout()),
			"stderr":    string(res.GetStderr()),
		})
	case <-c.Request.Context().Done():
		hub.SetRespHandler(opID, nil)
	}
}
