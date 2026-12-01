// Package cleanup implements per-host system cleanup on the agent: preview
// (reclaimable bytes per category, served through the sysinfo "cleanup"
// kind) and execution (a typed CleanupRequest, one fixed argv per category,
// before/after measurement for the reclaimed amount).
//
// Categories are fixed and validated on both ends; no user-supplied path
// ever reaches a command line. Debian-family hosts clean the apt archive
// (apt-get clean), RHEL-family hosts clean the dnf/yum cache; other systems
// report unsupported instead of running anything.
package cleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"watchman/proto/agentpb"
)

// Sender pushes agent->server messages.
type Sender interface {
	Send(msg *agentpb.AgentMessage) bool
}

// Runner executes one command and returns its stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

func readOSReleaseFile() (string, error) {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Category is one cleanable class.
type Category struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	Desc  string `json:"desc"`
}

// 支持的发行版族。
const (
	familyDebian = "debian"
	familyRHEL   = "rhel"
)

// catPkgCache 是历史 ID：语义为「各发行版的包管理器缓存」（Debian 系 apt，
// RHEL 系 dnf/yum）。改名会破坏老面板/老 Agent 的协议兼容，故保持原 ID。
const catPkgCache = "apt_cache"

func categoryNames() []string {
	return []string{catPkgCache, "journal", "tmp_stale", "logs_old"}
}

// Categories lists the categories in display order. Titles/descriptions are
// family-specific so the preview never says "APT" on a CentOS host.
func Categories(family string) []Category {
	pkgTitle, pkgDesc := "APT 缓存", "apt-get clean，清理 /var/cache/apt/archives 下的安装包缓存"
	if family == familyRHEL {
		pkgTitle, pkgDesc = "DNF/YUM 缓存", "dnf clean all（无 dnf 时 yum clean all），清理 /var/cache/dnf、/var/cache/libdnf5 或 /var/cache/yum 下的安装包缓存"
	}
	return []Category{
		{Name: catPkgCache, Title: pkgTitle, Desc: pkgDesc},
		{Name: "journal", Title: "journal 日志", Desc: "journalctl vacuum，保留最近 7 天且总量不超过 500MB"},
		{Name: "tmp_stale", Title: "临时文件", Desc: "/tmp 与 /var/tmp 中 10 天未访问的普通文件"},
		{Name: "logs_old", Title: "旧日志", Desc: "/var/log 中 30 天以上的压缩日志（.gz）"},
	}
}

func validCategory(name string) bool {
	for _, c := range categoryNames() {
		if c == name {
			return true
		}
	}
	return false
}

// Journal limits: vacuum keeps at most 7 days and 500MiB.
const (
	journalKeepSize = 500 * 1024 * 1024
)

// osReleaseKV parses the KEY=VALUE lines of /etc/os-release (values may be
// quoted; comments and blank lines are ignored).
func osReleaseKV(body string) map[string]string {
	kv := make(map[string]string)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		kv[strings.TrimSpace(parts[0])] = strings.Trim(strings.TrimSpace(parts[1]), `"'`)
	}
	return kv
}

// detectFamily classifies an /etc/os-release body into a supported family:
// familyDebian (apt), familyRHEL (dnf/yum), or "" for anything else.
// ID wins over ID_LIKE so a re-badged derivative keeps its real manager.
func detectFamily(body string) string {
	kv := osReleaseKV(body)
	id := strings.ToLower(kv["ID"])
	if id == "debian" || id == "ubuntu" {
		return familyDebian
	}
	like := strings.Fields(strings.ToLower(kv["ID_LIKE"]))
	for _, f := range like {
		if f == "debian" {
			return familyDebian
		}
	}
	switch id {
	case "rhel", "centos", "fedora", "rocky", "almalinux", "ol", "amzn",
		"alinux", "anolis", "cloudlinux", "scientific", "openeuler", "euleros", "tencentos":
		return familyRHEL
	}
	for _, f := range like {
		if f == "rhel" || f == "centos" || f == "fedora" {
			return familyRHEL
		}
	}
	return ""
}

// osID extracts the ID= value for display ("debian", "ubuntu", ...).
func osID(body string) string {
	return osReleaseKV(body)["ID"]
}

var sizeRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([KMGT]i?B?)?$`)

// parseSize parses "123", "1.5K", "500M", "1.2G" with 1024-based units,
// matching du/journalctl output.
func parseSize(s string) (int64, error) {
	m := sizeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("无法解析大小 %q", s)
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	mult := float64(1)
	u := strings.ToUpper(m[2])
	u = strings.TrimSuffix(u, "B")
	u = strings.TrimSuffix(u, "I")
	switch u {
	case "":
	case "K":
		mult = 1024
	case "M":
		mult = 1024 * 1024
	case "G":
		mult = 1024 * 1024 * 1024
	case "T":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("无法解析大小 %q", s)
	}
	return int64(f * mult), nil
}

var journalUsageRe = regexp.MustCompile(`take up ([0-9.]+[KMGT]i?B?)`)

// parseJournalUsage parses `journalctl --disk-usage` output
// ("Archived and active journals take up 1.2G in the file system.").
func parseJournalUsage(out string) (int64, error) {
	m := journalUsageRe.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("无法解析 journal 用量：%q", strings.TrimSpace(out))
	}
	return parseSize(m[1])
}

// tmpFindArgs builds the find argv shared by tmp_stale measurement and
// deletion: regular files under /tmp and /var/tmp not accessed in 10 days,
// excluding systemd private directories (live service state, never touched).
func tmpFindArgs(extra ...string) []string {
	base := []string{"find", "/tmp", "/var/tmp", "-type", "f", "-atime", "+10",
		"-not", "-path", "/tmp/systemd-private-*",
		"-not", "-path", "/tmp/systemd-private-*/*",
		"-not", "-path", "/var/tmp/systemd-private-*",
		"-not", "-path", "/var/tmp/systemd-private-*/*",
	}
	return append(base, extra...)
}

func logsFindArgs(extra ...string) []string {
	base := []string{"find", "/var/log", "-type", "f", "-name", "*.gz", "-mtime", "+30"}
	return append(base, extra...)
}

// sumFindSizes runs find -printf '%s\n' and sums the file sizes.
func sumFindSizes(ctx context.Context, run Runner, argv []string) (int64, error) {
	out, err := run(ctx, argv[0], argv[1:]...)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("find 输出无法解析：%q", line)
		}
		total += n
	}
	return total, nil
}

// pkgCachePlan is the package-manager cache clean for one host: the
// directories measured by the preview and the fixed argv that clears them.
type pkgCachePlan struct {
	dirs []string
	argv []string
}

// resolvePkgCache picks the package manager cache for a family. RHEL-family
// hosts prefer dnf and fall back to yum (CentOS/RHEL 7 era); existence is
// probed with `test` so nothing is shell-interpreted.
func resolvePkgCache(ctx context.Context, run Runner, family string) (pkgCachePlan, error) {
	switch family {
	case familyDebian:
		return pkgCachePlan{
			dirs: []string{"/var/cache/apt/archives"},
			argv: []string{"apt-get", "clean"},
		}, nil
	case familyRHEL:
		candidates := []struct {
			bin  string
			plan pkgCachePlan
		}{
			// dnf4 用 /var/cache/dnf，dnf5（RHEL 10 / Fedora 41+）用
			// /var/cache/libdnf5；两个都量，避免 dnf5 主机预览恒为 0。
			{"/usr/bin/dnf", pkgCachePlan{
				dirs: []string{"/var/cache/dnf", "/var/cache/libdnf5"},
				argv: []string{"dnf", "clean", "all"},
			}},
			{"/usr/bin/yum", pkgCachePlan{dirs: []string{"/var/cache/yum"}, argv: []string{"yum", "clean", "all"}}},
		}
		for _, c := range candidates {
			if _, err := run(ctx, "test", "-x", c.bin); err == nil {
				return c.plan, nil
			}
		}
		return pkgCachePlan{}, fmt.Errorf("未找到 dnf 或 yum")
	}
	return pkgCachePlan{}, fmt.Errorf("不支持的发行版")
}

// duBytes returns `du -sb <path>` in bytes.
func duBytes(ctx context.Context, run Runner, path string) (int64, error) {
	out, err := run(ctx, "du", "-sb", path)
	if err != nil {
		return 0, fmt.Errorf("du %s 失败: %w", path, err)
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return 0, fmt.Errorf("du 输出为空")
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("du 输出无法解析：%q", f[0])
	}
	return n, nil
}

// measureCurrent returns the current on-disk size backing one category.
func measureCurrent(ctx context.Context, run Runner, family, name string) (int64, error) {
	switch name {
	case catPkgCache:
		plan, err := resolvePkgCache(ctx, run, family)
		if err != nil {
			return 0, err
		}
		var total int64
		var found bool
		for _, dir := range plan.dirs {
			// Cache directories are optional (a fresh host may never have
			// downloaded a package): a missing directory measures as 0.
			if _, statErr := run(ctx, "test", "-d", dir); statErr != nil {
				continue
			}
			n, err := duBytes(ctx, run, dir)
			if err != nil {
				return 0, err
			}
			total += n
			found = true
		}
		if !found {
			return 0, nil
		}
		return total, nil
	case "journal":
		out, err := run(ctx, "journalctl", "--disk-usage")
		if err != nil {
			return 0, fmt.Errorf("journalctl 失败: %w", err)
		}
		return parseJournalUsage(string(out))
	case "tmp_stale":
		return sumFindSizes(ctx, run, tmpFindArgs("-printf", "%s\n"))
	case "logs_old":
		return sumFindSizes(ctx, run, logsFindArgs("-printf", "%s\n"))
	}
	return 0, fmt.Errorf("未知清理类别: %s", name)
}

// measureReclaimable returns the bytes a preview may promise for one
// category. Only journal differs from current size: vacuum applies both
// the 7-day and the 500MB cap, so the preview is a lower bound — the real
// run can free more, never less, than this number.
func measureReclaimable(ctx context.Context, run Runner, family, name string) (int64, error) {
	cur, err := measureCurrent(ctx, run, family, name)
	if err != nil {
		return 0, err
	}
	if name == "journal" && cur > journalKeepSize {
		return cur - journalKeepSize, nil
	}
	if name == "journal" {
		return 0, nil
	}
	return cur, nil
}

// executeArgv returns the fixed argv for one category: [binary, args...].
// Nothing here takes user input; categories are validated before use, and
// family only selects the package manager (apt vs dnf/yum).
func executeArgv(ctx context.Context, run Runner, family, name string) ([]string, error) {
	switch name {
	case catPkgCache:
		plan, err := resolvePkgCache(ctx, run, family)
		if err != nil {
			return nil, err
		}
		return plan.argv, nil
	case "journal":
		return []string{"journalctl", "--vacuum-size=500M", "--vacuum-time=7d"}, nil
	case "tmp_stale":
		return tmpFindArgs("-delete"), nil
	case "logs_old":
		return logsFindArgs("-delete"), nil
	}
	return nil, fmt.Errorf("未知清理类别: %s", name)
}

// stepResult is one executed category in the CleanupEvent payload.
type stepResult struct {
	Name      string `json:"name"`
	Reclaimed int64  `json:"reclaimed"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`
}

// Manager handles CleanupRequests.
type Manager struct {
	mu     sync.Mutex
	sender Sender
	log    *slog.Logger

	// run and readOS are swappable in tests.
	run    Runner
	readOS func() (string, error)
}

func NewManager(log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{log: log, run: defaultRunner, readOS: readOSReleaseFile}
}

func (m *Manager) SetSender(s Sender) {
	m.mu.Lock()
	m.sender = s
	m.mu.Unlock()
}

func (m *Manager) send(ev *agentpb.CleanupEvent) {
	m.mu.Lock()
	s := m.sender
	m.mu.Unlock()
	if s != nil {
		s.Send(&agentpb.AgentMessage{
			Payload: &agentpb.AgentMessage_Cleanup{Cleanup: ev},
		})
	}
}

// Handle processes a CleanupRequest from the server.
func (m *Manager) Handle(req *agentpb.CleanupRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ev := &agentpb.CleanupEvent{CleanupId: req.GetCleanupId()}
	steps, ok, err := m.execute(ctx, req.GetCategories())
	if !ok {
		ev.Ok = false
		ev.Error = err.Error()
		m.send(ev)
		return
	}
	payload, err := json.Marshal(map[string]any{"steps": steps})
	if err != nil {
		ev.Ok = false
		ev.Error = err.Error()
		m.send(ev)
		return
	}
	ev.Ok = true
	ev.PayloadJson = payload
	m.send(ev)
}

// execute validates the request and runs each category in order. A failed
// step does not stop the remaining steps; failures are reported per step.
func (m *Manager) execute(ctx context.Context, categories []string) ([]stepResult, bool, error) {
	if len(categories) == 0 {
		return nil, false, fmt.Errorf("未选择清理类别")
	}
	seen := map[string]bool{}
	for _, c := range categories {
		if !validCategory(c) {
			return nil, false, fmt.Errorf("未知清理类别: %s", c)
		}
		if seen[c] {
			return nil, false, fmt.Errorf("重复的清理类别: %s", c)
		}
		seen[c] = true
	}
	body, err := m.readOS()
	if err != nil {
		return nil, false, fmt.Errorf("读取系统版本失败: %w", err)
	}
	family := detectFamily(body)
	if family == "" {
		return nil, false, fmt.Errorf("当前系统（%s）不支持系统清理，仅支持 Debian/Ubuntu 与 RHEL 系（CentOS/RHEL/Fedora/Rocky/AlmaLinux 等）", osID(body))
	}
	steps := make([]stepResult, 0, len(categories))
	for _, name := range categories {
		steps = append(steps, m.runStep(ctx, family, name))
	}
	return steps, true, nil
}

func (m *Manager) runStep(ctx context.Context, family, name string) stepResult {
	before, err := measureCurrent(ctx, m.run, family, name)
	if err != nil {
		return stepResult{Name: name, OK: false, Error: err.Error()}
	}
	argv, err := executeArgv(ctx, m.run, family, name)
	if err != nil {
		return stepResult{Name: name, OK: false, Error: err.Error()}
	}
	if _, err := m.run(ctx, argv[0], argv[1:]...); err != nil {
		return stepResult{Name: name, OK: false, Error: err.Error()}
	}
	after, err := measureCurrent(ctx, m.run, family, name)
	if err != nil {
		// 清理已执行，但复核失败：回收量未知，不谎报数字。
		return stepResult{Name: name, OK: false, Error: "清理已执行，复核用量失败: " + err.Error()}
	}
	reclaimed := before - after
	if reclaimed < 0 {
		reclaimed = 0
	}
	return stepResult{Name: name, Reclaimed: reclaimed, OK: true}
}

// previewCategory is one row of the preview payload.
type previewCategory struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Desc        string `json:"desc"`
	Reclaimable int64  `json:"reclaimable"`
	Error       string `json:"error,omitempty"`
}

type previewResult struct {
	OS         string            `json:"os"`
	Supported  bool              `json:"supported"`
	Categories []previewCategory `json:"categories"`
}

// Preview computes the reclaimable bytes per category. An unsupported OS
// returns supported:false instead of an error so the UI can say so plainly;
// a per-category measurement failure is reported on that row, not fatal.
func Preview(ctx context.Context, run Runner, readOS func() (string, error)) ([]byte, error) {
	body, err := readOS()
	osName := ""
	family := ""
	if err == nil {
		osName = osID(body)
		family = detectFamily(body)
	}
	supported := family != ""
	res := previewResult{OS: osName, Supported: supported}
	for _, c := range Categories(family) {
		pc := previewCategory{Name: c.Name, Title: c.Title, Desc: c.Desc}
		if supported {
			n, err := measureReclaimable(ctx, run, family, c.Name)
			if err != nil {
				pc.Error = err.Error()
			} else {
				pc.Reclaimable = n
			}
		}
		res.Categories = append(res.Categories, pc)
	}
	return json.Marshal(res)
}

// PreviewDefault runs Preview with the live system commands (used by the
// sysinfo "cleanup" kind).
func PreviewDefault(ctx context.Context) ([]byte, error) {
	return Preview(ctx, defaultRunner, readOSReleaseFile)
}
