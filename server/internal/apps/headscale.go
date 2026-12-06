package apps

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// Headscale 预授权密钥（pre-auth key）生成
//
// Headscale 的 pre-auth key 不是模板参数：它在运行期由 `headscale preauthkeys
// create` 写进 Headscale 自己的 db.sqlite，模板只能渲染 config.yaml。所以面板
// 需要一条“在应用主机上执行 headscale 命令”的路径，把这个动作从手工 ssh +
// docker exec 收敛成应用详情页里的一次点击。
//
// 约定：
//   - 只在 Headscale 模板应用（source_type=template 且 template_id=headscale）上开放；
//   - 命令走 Agent exec（POSIX sh 脚本），所有外部输入都经 shellQuote 转义，
//     不接受调用方拼接的任意命令；
//   - 用户名/有效期按最小白名单校验，非法值 400，不落库也不执行；
//   - 密钥属于“这一个”实例，故写入组网预设时回传地址一致性供前端告警。
//
// 0.29.3 的 CLI 事实（决定这里的流程形状）：
//   - `headscale users create NAME` 收位置参数名；
//   - `headscale preauthkeys create --user <ID>` 的 --user 是 **uint64 用户 ID**，
//     不是用户名，传名字会直接 flag 解析失败。故生成前必须 `users list -o json`
//     按 name 精确匹配取 ID。

const (
	headscaleTemplateID    = "headscale"
	headscaleDefaultUser   = "watchman"
	headscaleDefaultExpiry = "24h"
	headscaleConfigPath    = "/etc/headscale/config.yaml"
	// 单次 docker exec 的超时预算；生成一共三次（users create / users list /
	// preauthkeys create），最坏 3×20s 仍在前端 90s 请求预算内。
	headscaleKeyTimeoutSec = 20
)

var (
	headscaleUserPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	headscaleExpiryPattern    = regexp.MustCompile(`^[1-9][0-9]{0,4}(s|m|h|d)$`)
	headscalePreAuthKeyRegexp = regexp.MustCompile(`(hskey|tskey)-auth-[A-Za-z0-9_-]{8,}`)
	headscaleKeyExactPattern  = regexp.MustCompile(`^[A-Za-z0-9]{2,16}-auth-[A-Za-z0-9_-]{8,}$`)
)

// headscaleExecResult keeps the two streams apart. Parsing must only ever look
// at stdout: headscale happily writes version/deprecation notices to stderr, and
// concatenating them into the JSON payload turns a perfectly good
// `users list -o json` into "unparseable output" (a bogus 502). stderr is kept
// for error messages only.
type headscaleExecResult struct {
	stdout string
	stderr string
}

// combined renders both streams for human-facing error text. Never parse this.
func (r headscaleExecResult) combined() string {
	switch {
	case r.stdout == "":
		return r.stderr
	case r.stderr == "":
		return r.stdout
	default:
		return r.stdout + "\n" + r.stderr
	}
}

// normalizeHeadscaleExpiry validates the duration and rewrites the day unit into
// hours. headscale's --expiration is a Go duration flag (time.ParseDuration),
// which has no "d" unit, so "7d" reads naturally but is rejected by the CLI —
// passing it through would turn a valid form entry into a 502. Everything else
// is forwarded untouched.
func normalizeHeadscaleExpiry(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return headscaleDefaultExpiry, true
	}
	if !headscaleExpiryPattern.MatchString(raw) {
		return "", false
	}
	if !strings.HasSuffix(raw, "d") {
		return raw, true
	}
	days, err := strconv.Atoi(strings.TrimSuffix(raw, "d"))
	if err != nil || days <= 0 {
		return "", false
	}
	return strconv.Itoa(days*24) + "h", true
}

// isHeadscaleTemplateApp reports whether the app is a deployed Headscale template.
func isHeadscaleTemplateApp(app *Application) bool {
	if app == nil {
		return false
	}
	return app.SourceType == "template" && strings.EqualFold(strings.TrimSpace(app.TemplateID), headscaleTemplateID)
}

// headscaleContainerName returns the container name the deploy engine uses for
// the app. Application.ContainerName wins when set (adopted/manual overrides).
func headscaleContainerName(app *Application) string {
	if app == nil {
		return ""
	}
	if name := strings.TrimSpace(app.ContainerName); name != "" {
		return name
	}
	return "watchman-app-" + app.ID
}

// headscaleScriptPrologue writes the shared preamble: the container name, the
// config path, the binary resolution and a running-state guard.
//
// The official image is distroless and its binary lives at /ko-app/headscale,
// so `docker exec <c> headscale` only works when PATH happens to contain that
// directory. `.Path` is the entrypoint the container was actually started with,
// which is the reliable source; anything unexpected falls back to the bare name.
//
// The scripts run on the **host** (Agent exec), whose shell is a normal one, so
// `echo`/`printf`/`case` are all available even though the image has no shell.
func headscaleScriptPrologue(b *strings.Builder, container string) {
	b.WriteString("set -eu\n")
	b.WriteString("C=" + shellQuote(container) + "\n")
	b.WriteString("CFG=" + shellQuote(headscaleConfigPath) + "\n")
	b.WriteString("if ! RUN=$(docker inspect -f '{{.State.Running}}' \"$C\" 2>/dev/null); then\n")
	b.WriteString("  echo \"未找到容器 $C，请先完成应用部署\" >&2\n")
	b.WriteString("  exit 3\n")
	b.WriteString("fi\n")
	b.WriteString("if [ \"$RUN\" != \"true\" ]; then\n")
	b.WriteString("  echo \"容器 $C 未运行，请先在应用详情启动它\" >&2\n")
	b.WriteString("  exit 3\n")
	b.WriteString("fi\n")
	b.WriteString("HS=$(docker inspect -f '{{.Path}}' \"$C\" 2>/dev/null || true)\n")
	b.WriteString("case \"$HS\" in\n")
	b.WriteString("  *headscale) ;;\n")
	b.WriteString("  *) HS=headscale ;;\n")
	b.WriteString("esac\n")
}

// buildHeadscaleUserEnsureScript creates the user, tolerating "already exists"
// and surfacing anything else verbatim.
//
// 0.29.3 returns a sqlite uniqueness error when the name is taken
// (`constraint failed: UNIQUE constraint failed: users.name (2067)`), older
// releases print "already exists" — both are matched, otherwise the second
// generation on the same user would fail with 502.
func buildHeadscaleUserEnsureScript(container, user string) string {
	var b strings.Builder
	headscaleScriptPrologue(&b, container)
	b.WriteString("USER=" + shellQuote(user) + "\n")
	b.WriteString("if ! out=$(docker exec \"$C\" \"$HS\" -c \"$CFG\" users create \"$USER\" 2>&1); then\n")
	b.WriteString("  case \"$out\" in\n")
	b.WriteString("    *\"already exist\"*|*\"already taken\"*|*\"UNIQUE constraint failed\"*|*\"duplicate\"*) ;;\n")
	b.WriteString("    *) printf '%s\\n' \"$out\" >&2; exit 1 ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("fi\n")
	return b.String()
}

// buildHeadscaleListUsersScript dumps users as JSON so the server can map a
// name to the numeric ID that `preauthkeys create --user` requires.
func buildHeadscaleListUsersScript(container string) string {
	var b strings.Builder
	headscaleScriptPrologue(&b, container)
	b.WriteString("docker exec \"$C\" \"$HS\" -c \"$CFG\" users list -o json\n")
	return b.String()
}

// buildHeadscalePreAuthKeyScript renders `preauthkeys create`. userID is the
// numeric ID (the --user flag is uint64, never a name); --expiration is the real
// flag name (--expiry does not exist) and headscale defaults to 1h/one-off when
// omitted, so the validated value is always passed.
func buildHeadscalePreAuthKeyScript(container string, userID uint64, reusable bool, expiry string) string {
	var b strings.Builder
	headscaleScriptPrologue(&b, container)
	b.WriteString("docker exec \"$C\" \"$HS\" -c \"$CFG\" preauthkeys create --user " + strconv.FormatUint(userID, 10))
	if reusable {
		b.WriteString(" --reusable")
	}
	if expiry != "" {
		b.WriteString(" --expiration " + shellQuote(expiry))
	}
	b.WriteString("\n")
	return b.String()
}

// parseHeadscaleUserID finds the numeric ID of user in `users list -o json`
// output. The id field may serialize as a number or a string depending on the
// protobuf/encoding path, so both are accepted. No fallback to the human table:
// picking the wrong row would mint a key for a different user.
func parseHeadscaleUserID(out, user string) (uint64, bool) {
	var users []struct {
		ID   json.RawMessage `json:"id"`
		Name string          `json:"name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &users); err != nil {
		return 0, false
	}
	parseID := func(rawID json.RawMessage) (uint64, bool) {
		raw := strings.Trim(strings.TrimSpace(string(rawID)), `"`)
		id, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || id == 0 {
			return 0, false
		}
		return id, true
	}
	for _, u := range users {
		if u.Name == user {
			return parseID(u.ID)
		}
	}
	// Headscale normalizes usernames to lowercase in some versions; fall back
	// to a case-insensitive match only when it is unambiguous.
	var ciMatch uint64
	ciCount := 0
	for _, u := range users {
		if strings.EqualFold(u.Name, user) {
			if id, ok := parseID(u.ID); ok {
				ciMatch = id
				ciCount++
			}
		}
	}
	if ciCount == 1 {
		return ciMatch, true
	}
	return 0, false
}

// parseHeadscalePreAuthKey extracts the key from the CLI output. Headscale
// prints the bare key in older versions and the same token in newer ones; the
// fallback accepts a single token line matching headscaleKeyExactPattern so
// generation and preset-apply validation stay consistent.
func parseHeadscalePreAuthKey(out string) string {
	if key := headscalePreAuthKeyRegexp.FindString(out); key != "" {
		return key
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if headscaleKeyExactPattern.MatchString(line) {
			return line
		}
	}
	return ""
}

// generateHeadscalePreAuthKey ensures the user, resolves its numeric ID and
// runs `preauthkeys create` in the app container. The key is NOT persisted on
// the server: the caller decides whether to make it the global 组网预设, so a
// generated-then-discarded key never silently overwrites config.
func (h *AppHandlers) generateHeadscalePreAuthKey(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if !isHeadscaleTemplateApp(app) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅 Headscale 应用模板支持生成预授权密钥"})
		return
	}
	if h.engine != nil && h.engine.hostIsWindows(app.HostID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Headscale 模板暂仅支持 Linux 主机"})
		return
	}

	var req struct {
		User     string `json:"user"`
		Reusable *bool  `json:"reusable"`
		Expiry   string `json:"expiry"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}

	user := strings.TrimSpace(req.User)
	if user == "" {
		user = headscaleDefaultUser
	}
	if !headscaleUserPattern.MatchString(user) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户名只能包含字母、数字、下划线、点和短横线，且以字母或数字开头（最长 63 字符）"})
		return
	}
	expiry, ok := normalizeHeadscaleExpiry(req.Expiry)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "有效期格式无效，请使用形如 24h / 720h / 30m 的时长（d 会按 24 小时换算）"})
		return
	}
	reusable := boolDefault(req.Reusable, true)

	hub := h.reg.Hub(app.HostID)
	if hub == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "应用主机 Agent 不在线，无法执行 headscale 命令"})
		return
	}

	container := headscaleContainerName(app)
	run := func(script string) (headscaleExecResult, bool) {
		res, err := execOnAgent(c.Request.Context(), hub, "headscale-key-"+randomToken(4), script, headscaleKeyTimeoutSec, deployStallSec, nil)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "执行 headscale 命令失败: " + err.Error()})
			return headscaleExecResult{}, false
		}
		out := headscaleExecResult{
			stdout: strings.TrimSpace(string(res.GetStdout())),
			stderr: strings.TrimSpace(string(res.GetStderr())),
		}
		if res.GetExitCode() != 0 {
			c.JSON(http.StatusBadGateway, gin.H{"error": "headscale 命令执行失败: " + truncateForError(out.combined(), 400)})
			return headscaleExecResult{}, false
		}
		return out, true
	}

	// 1) 用户存在性（幂等）：已存在时脚本内部吞掉，只有真失败才非零退出。
	if _, ok := run(buildHeadscaleUserEnsureScript(container, user)); !ok {
		return
	}

	// 2) 取用户 ID：`preauthkeys create --user` 收的是 uint64 ID，不是名字。
	listOut, ok := run(buildHeadscaleListUsersScript(container))
	if !ok {
		return
	}
	// 只解析 stdout：stderr 上的版本/弃用提示混进 JSON 会让解析失败。
	userID, ok := parseHeadscaleUserID(listOut.stdout, user)
	if !ok {
		c.JSON(http.StatusBadGateway, gin.H{"error": "在 Headscale 中定位不到用户 " + user + "，输出: " + truncateForError(listOut.combined(), 300)})
		return
	}

	// 3) 生成密钥。
	out, ok := run(buildHeadscalePreAuthKeyScript(container, userID, reusable, expiry))
	if !ok {
		return
	}
	key := parseHeadscalePreAuthKey(out.stdout)
	if key == "" {
		// 少数版本把提示写到 stderr；只在 stdout 未命中时用严格正则再扫一遍，
		// 绝不把 stderr 里的任意 token 当密钥。
		key = headscalePreAuthKeyRegexp.FindString(out.stderr)
	}
	if key == "" {
		c.JSON(http.StatusBadGateway, gin.H{"error": "未能从 headscale 输出中解析预授权密钥: " + truncateForError(out.combined(), 400)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"key":       key,
		"user":      user,
		"user_id":   userID,
		"reusable":  reusable,
		"expiry":    expiry,
		"container": container,
	}})
}

// applyHeadscalePreAuthKeyToNetwork persists a generated key as the global
// 组网预设 Auth Key. The key is validated here (never trust the caller) so a
// wrong paste cannot silently disable "一键入网" for every host.
func (h *AppHandlers) applyHeadscalePreAuthKeyToNetwork(c *gin.Context) {
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if !isHeadscaleTemplateApp(app) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅 Headscale 应用模板支持写入预授权密钥"})
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}
	key := strings.TrimSpace(req.Key)
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少预授权密钥"})
		return
	}
	if !headscaleKeyExactPattern.MatchString(key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "密钥格式无效，应为 <前缀>-auth-…"})
		return
	}
	if h.saveNetworkAuthKey == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "组网配置存储未初始化"})
		return
	}
	if err := h.saveNetworkAuthKey(key); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "写入组网预设失败: " + err.Error()})
		return
	}

	// 密钥属于“这一个” Headscale 实例：如果组网控制面地址指向另一台，
	// 写进去的密钥在节点入网时必然被拒。这里不做拦截（管理员可能先写
	// 密钥再改地址），只把事实回给前端做明确告警。
	controlPlaneURL := ""
	if h.readNetworkPreset != nil {
		controlPlaneURL, _ = h.readNetworkPreset()
	}
	appURL := ""
	if app.TemplateParams != nil {
		appURL = strings.TrimSpace(app.TemplateParams["SERVER_URL"])
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"auth_key_set":      true,
		"control_plane_url": controlPlaneURL,
		"app_server_url":    appURL,
		"server_url_match":  sameHeadscaleInstance(controlPlaneURL, appURL),
	}})
}

// sameHeadscaleInstance compares two control-plane URLs by host only: scheme
// and port may legitimately differ (http/https, 80/443, reverse proxy) while
// still pointing at the same Headscale instance. Empty input means unknown,
// which is reported as a match so we never cry wolf before the panel is set up.
func sameHeadscaleInstance(a, b string) bool {
	ha, hb := headscaleHostOf(a), headscaleHostOf(b)
	if ha == "" || hb == "" {
		return true
	}
	return ha == hb
}

func headscaleHostOf(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	// 回环写法不同但是同一台机器（本机部署时一个填 localhost、一个填 127.0.0.1
	// 很常见），归一再比较，避免无意义告警。
	switch host {
	case "localhost", "::1", "0.0.0.0", "[::1]":
		return "127.0.0.1"
	}
	return host
}

// truncateForError keeps an exec failure readable in an HTTP error field
// without splitting multi-byte UTF-8 runes.
func truncateForError(out string, limit int) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return "(无输出)"
	}
	runes := []rune(out)
	if len(runes) <= limit {
		return out
	}
	return string(runes[:limit]) + "…"
}
