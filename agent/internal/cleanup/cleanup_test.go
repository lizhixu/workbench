package cleanup

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"watchman/proto/agentpb"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"123", 123, true},
		{"1.5K", 1536, true},
		{"2M", 2 * 1024 * 1024, true},
		{"500M", 500 * 1024 * 1024, true},
		{"1.2G", 1288490188, true},
		{"1T", 1024 * 1024 * 1024 * 1024, true},
		{"1.2GB", 1288490188, true},
		{"abc", 0, false},
		{"", 0, false},
		{"12X", 0, false},
	}
	for _, tc := range cases {
		got, err := parseSize(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("parseSize(%q) = %d, %v, 想要 %d", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("parseSize(%q) 应失败，实际 %d", tc.in, got)
		}
	}
}

func TestParseJournalUsage(t *testing.T) {
	got, err := parseJournalUsage("Archived and active journals take up 1.2G in the file system.\n")
	if err != nil || got != 1288490188 {
		t.Errorf("parseJournalUsage = %d, %v, 想要 1288490188", got, err)
	}
	got, err = parseJournalUsage("Archived and active journals take up 456M in the file system.")
	if err != nil || got != 456*1024*1024 {
		t.Errorf("parseJournalUsage = %d, %v, 想要 %d", got, err, 456*1024*1024)
	}
	if _, err := parseJournalUsage("no journals here"); err == nil {
		t.Error("parseJournalUsage 对无用量输出应失败")
	}
}

func TestDetectFamily(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{"ID=debian\nVERSION_ID=\"12\"\n", familyDebian},
		{"ID=ubuntu\nID_LIKE=debian\n", familyDebian},
		{"ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", familyDebian},
		{"ID=centos\nID_LIKE=\"rhel fedora\"\nVERSION_ID=\"7\"\n", familyRHEL},
		{"ID=rhel\nVERSION_ID=\"9.4\"\n", familyRHEL},
		{"ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", familyRHEL},
		{"ID=almalinux\nID_LIKE=\"rhel centos fedora\"\n", familyRHEL},
		{"ID=fedora\nVERSION_ID=41\n", familyRHEL},
		{"ID=alinux\nID_LIKE=\"centos\"\n", familyRHEL},
		{"ID=amzn\nID_LIKE=\"fedora\"\n", familyRHEL},
		{"ID=euleros\nID_LIKE=\"rhel fedora\"\n", familyRHEL},
		{"ID=arch\n", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := detectFamily(tc.body); got != tc.want {
			t.Errorf("detectFamily(%q) = %q, 想要 %q", tc.body, got, tc.want)
		}
	}
	if got := osID("ID=ubuntu\nID_LIKE=debian\n"); got != "ubuntu" {
		t.Errorf("osID = %q, 想要 ubuntu", got)
	}
}

func TestExecuteArgv(t *testing.T) {
	ctx := context.Background()
	fr := &fakeRunner{}
	cases := []struct {
		family string
		name   string
		want   string
	}{
		{familyDebian, "apt_cache", "apt-get clean"},
		{familyRHEL, "apt_cache", "dnf clean all"},
		{familyDebian, "journal", "journalctl --vacuum-size=500M --vacuum-time=7d"},
		{familyDebian, "logs_old", "find /var/log -type f -name *.gz -mtime +30 -delete"},
	}
	for _, tc := range cases {
		argv, err := executeArgv(ctx, fr.run, tc.family, tc.name)
		if err != nil {
			t.Errorf("executeArgv(%q, %q) 应被接受：%v", tc.family, tc.name, err)
			continue
		}
		if strings.Join(argv, " ") != tc.want {
			t.Errorf("executeArgv(%q, %q) = %q, 想要 %q", tc.family, tc.name, strings.Join(argv, " "), tc.want)
		}
	}
	// 无 dnf 的老 RHEL（CentOS 7）回退 yum。
	yumOnly := &fakeRunner{fail: map[string]error{"test -x /usr/bin/dnf": errors.New("exit status 1")}}
	argv, err := executeArgv(ctx, yumOnly.run, familyRHEL, "apt_cache")
	if err != nil || strings.Join(argv, " ") != "yum clean all" {
		t.Errorf("仅 yum 时应回退 yum clean all，实际 %q, %v", strings.Join(argv, " "), err)
	}
	// 两个包管理器都没有：明确失败，不猜命令。
	none := &fakeRunner{fail: map[string]error{
		"test -x /usr/bin/dnf": errors.New("exit status 1"),
		"test -x /usr/bin/yum": errors.New("exit status 1"),
	}}
	if _, err := executeArgv(ctx, none.run, familyRHEL, "apt_cache"); err == nil {
		t.Error("dnf/yum 都不存在时应失败")
	}
	// tmp_stale 的 argv 含 systemd 私有目录排除，单独断言关键片段。
	argv, err = executeArgv(ctx, fr.run, familyRHEL, "tmp_stale")
	if err != nil {
		t.Fatal("executeArgv(tmp_stale) 应被接受")
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{
		"find /tmp /var/tmp -type f -atime +10",
		"-not -path /tmp/systemd-private-*",
		"-not -path /var/tmp/systemd-private-*",
		"-delete",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("executeArgv(tmp_stale) = %q, 缺少 %q", joined, want)
		}
	}
	if _, err := executeArgv(ctx, fr.run, familyDebian, "autoremove"); err == nil {
		t.Error("executeArgv(autoremove) 不应在 v1 类别里")
	}
}

// fakeRunner 按命令分发 canned 输出；队列式，同一命令多次调用依次出队。
type fakeRunner struct {
	calls []string
	seq   map[string][][]byte
	fail  map[string]error
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, key)
	if err, ok := f.fail[key]; ok {
		return nil, err
	}
	q := f.seq[key]
	if len(q) == 0 {
		return []byte{}, nil
	}
	out := q[0]
	f.seq[key] = q[1:]
	return out, nil
}

func TestMeasureReclaimable(t *testing.T) {
	fr := &fakeRunner{seq: map[string][][]byte{
		"du -sb /var/cache/apt/archives": {[]byte("12345\t/var/cache/apt/archives\n")},
		"journalctl --disk-usage": {
			[]byte("Archived and active journals take up 1.2G in the file system.\n"),
			[]byte("Archived and active journals take up 100M in the file system.\n"),
		},
	}}
	ctx := context.Background()
	if got, err := measureReclaimable(ctx, fr.run, familyDebian, "apt_cache"); err != nil || got != 12345 {
		t.Errorf("apt_cache = %d, %v, 想要 12345", got, err)
	}
	// journal 预览是下界：1.2G - 500M。
	if got, err := measureReclaimable(ctx, fr.run, familyDebian, "journal"); err != nil || got != 1288490188-500*1024*1024 {
		t.Errorf("journal = %d, %v, 想要 %d", got, err, 1288490188-500*1024*1024)
	}
	// 100M 低于 500M 上限，可回收为 0。
	if got, err := measureReclaimable(ctx, fr.run, familyDebian, "journal"); err != nil || got != 0 {
		t.Errorf("journal 小用量 = %d, %v, 想要 0", got, err)
	}
	if _, err := measureReclaimable(ctx, fr.run, familyDebian, "nope"); err == nil {
		t.Error("未知类别应失败")
	}
}

func TestMeasureTmpAndLogs(t *testing.T) {
	fr := &fakeRunner{seq: map[string][][]byte{}}
	ctx := context.Background()
	// find 的 -printf 输出按行求和；空输出为 0。
	fr.seq[strings.Join(tmpFindArgs("-printf", "%s\n"), " ")] = [][]byte{[]byte("100\n200\n")}
	if got, err := measureCurrent(ctx, fr.run, familyDebian, "tmp_stale"); err != nil || got != 300 {
		t.Errorf("tmp_stale = %d, %v, 想要 300", got, err)
	}
	fr.seq[strings.Join(logsFindArgs("-printf", "%s\n"), " ")] = [][]byte{[]byte("")}
	if got, err := measureCurrent(ctx, fr.run, familyDebian, "logs_old"); err != nil || got != 0 {
		t.Errorf("logs_old 空 = %d, %v, 想要 0", got, err)
	}
}

func TestMeasurePkgCacheByFamily(t *testing.T) {
	ctx := context.Background()
	// Debian：apt archives 目录大小。
	deb := &fakeRunner{seq: map[string][][]byte{
		"du -sb /var/cache/apt/archives": {[]byte("1024\t/var/cache/apt/archives\n")},
	}}
	if got, err := measureCurrent(ctx, deb.run, familyDebian, "apt_cache"); err != nil || got != 1024 {
		t.Errorf("debian pkg cache = %d, %v, 想要 1024", got, err)
	}
	// RHEL：dnf4 的 /var/cache/dnf 与 dnf5 的 /var/cache/libdnf5 都量，求和。
	rhel := &fakeRunner{seq: map[string][][]byte{
		"du -sb /var/cache/dnf":     {[]byte("2048\t/var/cache/dnf\n")},
		"du -sb /var/cache/libdnf5": {[]byte("1024\t/var/cache/libdnf5\n")},
	}}
	if got, err := measureCurrent(ctx, rhel.run, familyRHEL, "apt_cache"); err != nil || got != 3072 {
		t.Errorf("rhel pkg cache = %d, %v, 想要 3072", got, err)
	}
	// 只有 yum 的老 RHEL：量 /var/cache/yum。
	yumOnly := &fakeRunner{
		seq:  map[string][][]byte{"du -sb /var/cache/yum": {[]byte("4096\t/var/cache/yum\n")}},
		fail: map[string]error{"test -x /usr/bin/dnf": errors.New("exit status 1")},
	}
	if got, err := measureCurrent(ctx, yumOnly.run, familyRHEL, "apt_cache"); err != nil || got != 4096 {
		t.Errorf("yum pkg cache = %d, %v, 想要 4096", got, err)
	}
	// 缓存目录不存在（新装机器从未下过包）：算 0，不报错。
	empty := &fakeRunner{
		seq: map[string][][]byte{},
		fail: map[string]error{
			"test -d /var/cache/dnf":     errors.New("exit status 1"),
			"test -d /var/cache/libdnf5": errors.New("exit status 1"),
		},
	}
	if got, err := measureCurrent(ctx, empty.run, familyRHEL, "apt_cache"); err != nil || got != 0 {
		t.Errorf("缺失缓存目录 = %d, %v, 想要 0", got, err)
	}
	// dnf/yum 都不存在：measure 直接失败（该行预览显示错误）。
	none := &fakeRunner{fail: map[string]error{
		"test -x /usr/bin/dnf": errors.New("exit status 1"),
		"test -x /usr/bin/yum": errors.New("exit status 1"),
	}}
	if _, err := measureCurrent(ctx, none.run, familyRHEL, "apt_cache"); err == nil {
		t.Error("dnf/yum 都不存在时应失败")
	}
}

type fakeSender struct {
	msgs []*agentpb.AgentMessage
}

func (f *fakeSender) Send(msg *agentpb.AgentMessage) bool {
	f.msgs = append(f.msgs, msg)
	return true
}

func newTestManager(fr *fakeRunner, osRelease string) (*Manager, *fakeSender) {
	s := &fakeSender{}
	m := &Manager{
		log: slog.Default(),
		run: fr.run,
		readOS: func() (string, error) {
			return osRelease, nil
		},
	}
	m.SetSender(s)
	return m, s
}

func lastCleanupEvent(t *testing.T, s *fakeSender) *agentpb.CleanupEvent {
	t.Helper()
	if len(s.msgs) != 1 {
		t.Fatalf("应恰好发送 1 条消息，实际 %d", len(s.msgs))
	}
	ev := s.msgs[0].GetCleanup()
	if ev == nil {
		t.Fatal("消息不是 CleanupEvent")
	}
	return ev
}

func TestManagerHandleHappyPath(t *testing.T) {
	fr := &fakeRunner{seq: map[string][][]byte{
		"du -sb /var/cache/apt/archives": {[]byte("1000\t/var/cache/apt/archives\n"), []byte("200\t/var/cache/apt/archives\n")},
		"journalctl --disk-usage": {
			[]byte("Archived and active journals take up 600M in the file system.\n"),
			[]byte("Archived and active journals take up 500M in the file system.\n"),
		},
	}}
	tmpKey := strings.Join(tmpFindArgs("-printf", "%s\n"), " ")
	logsKey := strings.Join(logsFindArgs("-printf", "%s\n"), " ")
	fr.seq[tmpKey] = [][]byte{[]byte("300\n"), []byte("0\n")}
	fr.seq[logsKey] = [][]byte{[]byte("50\n"), []byte("50\n")}

	m, s := newTestManager(fr, "ID=debian\nVERSION_ID=\"12\"\n")
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c1", Categories: []string{"apt_cache", "journal", "tmp_stale", "logs_old"}})
	ev := lastCleanupEvent(t, s)
	if !ev.GetOk() {
		t.Fatalf("Handle 应成功，实际 error=%q", ev.GetError())
	}
	var payload struct {
		Steps []stepResult `json:"steps"`
	}
	if err := json.Unmarshal(ev.GetPayloadJson(), &payload); err != nil {
		t.Fatalf("payload 解析失败：%v", err)
	}
	if len(payload.Steps) != 4 {
		t.Fatalf("应有 4 步，实际 %d", len(payload.Steps))
	}
	want := []struct {
		name      string
		reclaimed int64
	}{
		{"apt_cache", 800},
		{"journal", 100 * 1024 * 1024},
		{"tmp_stale", 300},
		{"logs_old", 0},
	}
	for i, w := range want {
		st := payload.Steps[i]
		if st.Name != w.name || st.Reclaimed != w.reclaimed || !st.OK {
			t.Errorf("步骤 %d = %+v, 想要 name=%s reclaimed=%d ok=true", i, st, w.name, w.reclaimed)
		}
	}
	// 执行命令确实按类别下发（固定 argv，无用户输入）。
	joined := strings.Join(fr.calls, "\n")
	for _, wantCall := range []string{
		"apt-get clean",
		"journalctl --vacuum-size=500M --vacuum-time=7d",
		"-delete",
	} {
		if !strings.Contains(joined, wantCall) {
			t.Errorf("未下发 %q，调用记录：\n%s", wantCall, joined)
		}
	}
}

func TestManagerHandleRejects(t *testing.T) {
	fr := &fakeRunner{}
	m, s := newTestManager(fr, "ID=debian\n")
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c1", Categories: []string{}})
	if ev := lastCleanupEvent(t, s); ev.GetOk() || ev.GetError() == "" {
		t.Errorf("空类别应拒绝，实际 ok=%v error=%q", ev.GetOk(), ev.GetError())
	}
	s.msgs = nil
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c2", Categories: []string{"autoremove"}})
	if ev := lastCleanupEvent(t, s); ev.GetOk() {
		t.Error("未知类别应拒绝")
	}
	s.msgs = nil
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c3", Categories: []string{"apt_cache", "apt_cache"}})
	if ev := lastCleanupEvent(t, s); ev.GetOk() {
		t.Error("重复类别应拒绝")
	}
	// 非 Debian 系整个请求拒绝，不执行任何命令。
	s.msgs = nil
	mArch, sArch := newTestManager(fr, "ID=arch\n")
	mArch.Handle(&agentpb.CleanupRequest{CleanupId: "c4", Categories: []string{"apt_cache"}})
	if ev := lastCleanupEvent(t, sArch); ev.GetOk() || !strings.Contains(ev.GetError(), "不支持") {
		t.Errorf("Arch 应拒绝，实际 ok=%v error=%q", ev.GetOk(), ev.GetError())
	}
	if len(fr.calls) != 0 {
		t.Errorf("拒绝后不应执行命令，实际调用：%v", fr.calls)
	}
}

func TestManagerHandleRHEL(t *testing.T) {
	fr := &fakeRunner{
		seq: map[string][][]byte{
			"du -sb /var/cache/dnf": {[]byte("5000\t/var/cache/dnf\n"), []byte("100\t/var/cache/dnf\n")},
		},
		fail: map[string]error{"test -d /var/cache/libdnf5": errors.New("exit status 1")},
	}
	m, s := newTestManager(fr, "ID=centos\nID_LIKE=\"rhel fedora\"\nVERSION_ID=\"7\"\n")
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c1", Categories: []string{"apt_cache"}})
	ev := lastCleanupEvent(t, s)
	if !ev.GetOk() {
		t.Fatalf("RHEL 清理应成功，实际 error=%q", ev.GetError())
	}
	var payload struct {
		Steps []stepResult `json:"steps"`
	}
	if err := json.Unmarshal(ev.GetPayloadJson(), &payload); err != nil {
		t.Fatalf("payload 解析失败：%v", err)
	}
	if len(payload.Steps) != 1 || !payload.Steps[0].OK || payload.Steps[0].Reclaimed != 4900 {
		t.Errorf("RHEL 步骤结果不符合预期：%+v", payload.Steps)
	}
	if !strings.Contains(strings.Join(fr.calls, "\n"), "dnf clean all") {
		t.Errorf("应执行 dnf clean all，实际调用：\n%s", strings.Join(fr.calls, "\n"))
	}
}

func TestManagerHandleRHELWithoutPkgManager(t *testing.T) {
	fr := &fakeRunner{fail: map[string]error{
		"test -x /usr/bin/dnf": errors.New("exit status 1"),
		"test -x /usr/bin/yum": errors.New("exit status 1"),
	}}
	m, s := newTestManager(fr, "ID=rocky\n")
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c1", Categories: []string{"apt_cache"}})
	ev := lastCleanupEvent(t, s)
	if !ev.GetOk() {
		t.Fatalf("单步失败不应让整个请求失败，实际 error=%q", ev.GetError())
	}
	var payload struct {
		Steps []stepResult `json:"steps"`
	}
	if err := json.Unmarshal(ev.GetPayloadJson(), &payload); err != nil {
		t.Fatalf("payload 解析失败：%v", err)
	}
	if len(payload.Steps) != 1 || payload.Steps[0].OK {
		t.Fatalf("缺少包管理器时该步应失败：%+v", payload.Steps)
	}
	if !strings.Contains(payload.Steps[0].Error, "dnf") {
		t.Errorf("错误文案应说明 dnf/yum 缺失，实际 %q", payload.Steps[0].Error)
	}
}

func TestManagerHandleStepFailureDoesNotStopOthers(t *testing.T) {
	fr := &fakeRunner{
		seq: map[string][][]byte{
			"du -sb /var/cache/apt/archives": {[]byte("1000\t/x\n"), []byte("200\t/x\n")},
			"journalctl --disk-usage":        {[]byte("Archived and active journals take up 600M in the file system.\n")},
		},
		fail: map[string]error{
			"journalctl --vacuum-size=500M --vacuum-time=7d": errors.New("exit status 1"),
		},
	}
	m, s := newTestManager(fr, "ID=ubuntu\n")
	m.Handle(&agentpb.CleanupRequest{CleanupId: "c1", Categories: []string{"apt_cache", "journal"}})
	ev := lastCleanupEvent(t, s)
	if !ev.GetOk() {
		t.Fatalf("单步失败不应让整个请求失败，实际 error=%q", ev.GetError())
	}
	var payload struct {
		Steps []stepResult `json:"steps"`
	}
	if err := json.Unmarshal(ev.GetPayloadJson(), &payload); err != nil {
		t.Fatalf("payload 解析失败：%v", err)
	}
	if len(payload.Steps) != 2 || !payload.Steps[0].OK || payload.Steps[1].OK {
		t.Errorf("步骤结果不符合预期：%+v", payload.Steps)
	}
	if payload.Steps[1].Error == "" {
		t.Error("失败步骤应带 error")
	}
}

func TestPreview(t *testing.T) {
	fr := &fakeRunner{seq: map[string][][]byte{
		"du -sb /var/cache/apt/archives": {[]byte("12345\t/x\n")},
		"journalctl --disk-usage":        {[]byte("Archived and active journals take up 100M in the file system.\n")},
	}}
	tmpKey := strings.Join(tmpFindArgs("-printf", "%s\n"), " ")
	logsKey := strings.Join(logsFindArgs("-printf", "%s\n"), " ")
	fr.seq[tmpKey] = [][]byte{[]byte("300\n")}
	fr.seq[logsKey] = [][]byte{[]byte("")}
	ctx := context.Background()
	payload, err := Preview(ctx, fr.run, func() (string, error) { return "ID=debian\n", nil })
	if err != nil {
		t.Fatalf("Preview 失败：%v", err)
	}
	var res previewResult
	if err := json.Unmarshal(payload, &res); err != nil {
		t.Fatalf("Preview 解析失败：%v", err)
	}
	if !res.Supported || res.OS != "debian" || len(res.Categories) != 4 {
		t.Errorf("Preview 结构不符合预期：%+v", res)
	}
	if res.Categories[0].Reclaimable != 12345 || res.Categories[2].Reclaimable != 300 {
		t.Errorf("Preview 数值不符合预期：%+v", res.Categories)
	}
	// 非 Debian 系：supported=false，不报错，前端据此显示不支持。
	payload, err = Preview(ctx, fr.run, func() (string, error) { return "ID=arch\n", nil })
	if err != nil {
		t.Fatalf("Preview 非 Debian 不应报错：%v", err)
	}
	if err := json.Unmarshal(payload, &res); err != nil {
		t.Fatalf("Preview 解析失败：%v", err)
	}
	if res.Supported || res.OS != "arch" {
		t.Errorf("Arch Preview 应为 supported=false，实际 %+v", res)
	}
	// RHEL 系：supported=true，缓存行按 dnf/yum 口径展示。
	rhel := &fakeRunner{
		seq: map[string][][]byte{
			"du -sb /var/cache/dnf":   {[]byte("2048\t/var/cache/dnf\n")},
			"journalctl --disk-usage": {[]byte("Archived and active journals take up 100M in the file system.\n")},
		},
		fail: map[string]error{"test -d /var/cache/libdnf5": errors.New("exit status 1")},
	}
	rhel.seq[tmpKey] = [][]byte{[]byte("400\n")}
	rhel.seq[logsKey] = [][]byte{[]byte("")}
	payload, err = Preview(ctx, rhel.run, func() (string, error) {
		return "ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", nil
	})
	if err != nil {
		t.Fatalf("Preview RHEL 不应报错：%v", err)
	}
	if err := json.Unmarshal(payload, &res); err != nil {
		t.Fatalf("Preview 解析失败：%v", err)
	}
	if !res.Supported || res.OS != "rocky" {
		t.Errorf("Rocky Preview 应 supported=true，实际 %+v", res)
	}
	if res.Categories[0].Name != "apt_cache" || res.Categories[0].Title != "DNF/YUM 缓存" || res.Categories[0].Reclaimable != 2048 {
		t.Errorf("RHEL 缓存行不符合预期：%+v", res.Categories[0])
	}
}
