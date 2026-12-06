package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"watchman/server/internal/githubapp"
	"watchman/server/internal/settings"
)

// ActionsSetupProvider pushes CI Secrets and workflow YAML to a GitHub repo.
type ActionsSetupProvider interface {
	SetupActions(ctx context.Context, req githubapp.ActionsSetupRequest) (*githubapp.ActionsSetupResult, error)
}

var composeImageLineRe = regexp.MustCompile(`(?m)^\s*image:\s*['"]?([^\s'"#]+)`)

type actionsImageMeta struct {
	ImgRepo  string
	Registry string
	IsGHCR   bool
}

func resolveActionsImageMeta(app *Application) actionsImageMeta {
	raw := strings.TrimSpace(app.Image)
	if raw == "" && app.ComposeContent != "" {
		if m := composeImageLineRe.FindStringSubmatch(app.ComposeContent); len(m) > 1 {
			raw = m[1]
		}
	}
	if raw == "" {
		raw = "ghcr.io/owner/app:latest"
	}
	imgRepo, _ := splitImageRepoTag(raw)
	registry := "docker.io"
	if idx := strings.IndexByte(imgRepo, '/'); idx > 0 {
		first := imgRepo[:idx]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			registry = first
		}
	}
	return actionsImageMeta{
		ImgRepo:  imgRepo,
		Registry: registry,
		IsGHCR:   strings.EqualFold(registry, "ghcr.io"),
	}
}

// DefaultActionsWorkflowPath is the workflow file committed when the caller
// does not pick one. Kept stable so existing repos keep updating the same file.
const DefaultActionsWorkflowPath = ".github/workflows/watchman-deploy.yml"

// DefaultActionsSecretPrefix is the repository-secret namespace used when the
// caller does not pick one. The webhook URL/token secrets are emitted as
// `<prefix>WEBHOOK_URL` / `<prefix>WEBHOOK_TOKEN`.
const DefaultActionsSecretPrefix = "WATCHMAN_"

// buildActionsWorkflowYAML builds the Actions workflow committed by the
// one-click setup. An empty dockerfile means the repo-root Dockerfile (no
// `file:` line); otherwise the path is emitted as the build step's `file:`
// (repo-relative, validated by normalizeActionsDockerfilePath). buildContext
// is the build step's `context:` and must match what the panel itself uses
// when deploying (Application.BuildContext): a subdirectory Dockerfile
// (edge/Dockerfile) that copies paths relative to its own directory needs
// `context: edge`, otherwise BuildKit resolves those COPY sources against the
// repository root and fails with `"/scripts": not found`. secretPrefix
// namespaces the webhook secrets so several apps can share one repository
// without overwriting each other's `WATCHMAN_WEBHOOK_*`; buildArgs are
// emitted as `with: build-args: |` lines (KEY=VALUE each) and are needed by
// repos whose Dockerfile defaults to in-China mirrors while building on
// GitHub-hosted runners.
func buildActionsWorkflowYAML(app *Application, branch, dockerfile, buildContext, secretPrefix string, buildArgs []string) string {
	meta := resolveActionsImageMeta(app)
	br := strings.TrimSpace(branch)
	if br == "" {
		br = "main"
	}
	if p := strings.TrimSpace(secretPrefix); p != "" {
		secretPrefix = p
	}
	if secretPrefix == "" {
		secretPrefix = DefaultActionsSecretPrefix
	}
	fileLine := ""
	if df := strings.TrimSpace(dockerfile); df != "" {
		fileLine = fmt.Sprintf("\n          file: %s", df)
	}
	ctx := strings.TrimSpace(buildContext)
	if ctx == "" {
		ctx = "."
	}
	buildArgsBlock := ""
	if len(buildArgs) > 0 {
		buildArgsBlock = "\n          build-args: |"
		for _, arg := range buildArgs {
			buildArgsBlock += "\n            " + arg
		}
	}
	cacheScope := actionsCacheScope(meta.ImgRepo)
	permsBlock := "permissions:\n  contents: read"
	if meta.IsGHCR {
		permsBlock += "\n  packages: write"
	}
	loginBlock := fmt.Sprintf(`      - uses: docker/login-action@v3
        with:
          registry: %s
          username: ${{ secrets.REGISTRY_USERNAME }}
          password: ${{ secrets.REGISTRY_PASSWORD }}`, meta.Registry)
	if meta.IsGHCR {
		loginBlock = fmt.Sprintf(`      - uses: docker/login-action@v3
        with:
          registry: %s
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}`, meta.Registry)
	}
	webhookBody := `"{\"tag\":\"sha-${{ github.sha }}\",\"actor\":\"${{ github.actor }}\"}"`
	if app.SourceType == "raw_compose" {
		webhookBody = `"{\"actor\":\"${{ github.actor }}\"}"`
	}
	return fmt.Sprintf(`name: Build & Deploy to Watchman
on:
  push:
    branches: [%s]

%s

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

%s

      - uses: docker/build-push-action@v6
        with:
          context: %s%s
          push: true
          tags: |
            %s:sha-${{ github.sha }}
            %s:latest
          cache-from: type=gha,scope=%s
          cache-to: type=gha,mode=max,scope=%s%s

      - name: Trigger Watchman Deploy
        run: |
          curl -fsS -X POST "${{ secrets.%sWEBHOOK_URL }}" \
            -H "Authorization: Bearer ${{ secrets.%sWEBHOOK_TOKEN }}" \
            -H "Content-Type: application/json" \
            -d %s
`, br, permsBlock, loginBlock, ctx, fileLine, meta.ImgRepo, meta.ImgRepo, cacheScope, cacheScope, buildArgsBlock, secretPrefix, secretPrefix, webhookBody)
}

// actionsCacheScope derives a stable per-image GHA cache scope from the image
// repo, so a repository that builds several images (backend / edge / ...) does
// not let them overwrite each other's layers.
func actionsCacheScope(imgRepo string) string {
	s := strings.ToLower(strings.TrimSpace(imgRepo))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "watchman-app"
	}
	return out
}

// normalizeActionsDockerfilePath normalizes a repo-relative Dockerfile path
// for the generated Actions workflow. Empty means the repo-root Dockerfile.
// Absolute paths, backslashes and `..` segments are rejected, mirroring the
// repo-relative path discipline of git app build paths.
func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func normalizeActionsDockerfilePath(raw string) (string, error) {
	if hasControlChar(raw) {
		return "", fmt.Errorf("Dockerfile 路径不能包含控制字符: %q", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.Contains(s, "\\") {
		return "", fmt.Errorf("Dockerfile 路径不能包含反斜杠: %q", raw)
	}
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("Dockerfile 路径必须为仓库相对路径: %q", raw)
	}
	var kept []string
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("Dockerfile 路径不能包含 ..: %q", raw)
		}
		kept = append(kept, seg)
	}
	if len(kept) == 0 {
		return "", fmt.Errorf("Dockerfile 路径格式无效: %q", raw)
	}
	return strings.Join(kept, "/"), nil
}

// normalizeActionsBuildContext normalizes the repo-relative build context used
// by the generated Actions workflow. Empty and "." both mean the repository
// root. The value must stay a repo-relative directory (no absolute path, no
// backslash, no `..`) because it is committed into a workflow that builds
// whatever the repository contains.
func normalizeActionsBuildContext(raw string) (string, error) {
	if hasControlChar(raw) {
		return "", fmt.Errorf("构建上下文不能包含控制字符: %q", raw)
	}
	s := strings.TrimSpace(raw)
	if s == "" || s == "." {
		return ".", nil
	}
	if strings.Contains(s, "\\") {
		return "", fmt.Errorf("构建上下文不能包含反斜杠: %q", raw)
	}
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("构建上下文必须为仓库相对路径: %q", raw)
	}
	var kept []string
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", fmt.Errorf("构建上下文不能包含 ..: %q", raw)
		}
		kept = append(kept, seg)
	}
	if len(kept) == 0 {
		return ".", nil
	}
	return strings.Join(kept, "/"), nil
}

// normalizeActionsWorkflowPath validates the workflow file the one-click setup
// commits. Empty keeps the historical default so existing repos keep updating
// the same file; a repo that builds several images gives each app its own
// filename instead of fighting over one path.
func normalizeActionsWorkflowPath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultActionsWorkflowPath, nil
	}
	if strings.ContainsAny(s, "\\ \t\r\n") {
		return "", fmt.Errorf("工作流路径不能包含空格或反斜杠: %q", raw)
	}
	if strings.Contains(s, "..") {
		return "", fmt.Errorf("工作流路径不能包含 ..: %q", raw)
	}
	if !strings.HasPrefix(s, ".github/workflows/") {
		return "", fmt.Errorf("工作流路径必须位于 .github/workflows/ 下: %q", raw)
	}
	if !strings.HasSuffix(s, ".yml") && !strings.HasSuffix(s, ".yaml") {
		return "", fmt.Errorf("工作流路径必须以 .yml 或 .yaml 结尾: %q", raw)
	}
	name := strings.TrimPrefix(s, ".github/workflows/")
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "/") {
		return "", fmt.Errorf("工作流路径必须是 .github/workflows/ 下的单个文件: %q", raw)
	}
	return s, nil
}

// normalizeActionsSecretPrefix validates and canonicalizes the repository
// secret namespace. Several apps sharing one repository need distinct
// prefixes, otherwise the second push overwrites the first app's webhook
// URL/token and one of the apps silently stops deploying.
func normalizeActionsSecretPrefix(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultActionsSecretPrefix, nil
	}
	s = strings.ToUpper(s)
	if !regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,40}$`).MatchString(s) {
		return "", fmt.Errorf("Secrets 前缀只能包含字母、数字与下划线，且以字母开头: %q", raw)
	}
	if strings.HasPrefix(s, "GITHUB_") {
		return "", fmt.Errorf("Secrets 前缀不能使用 GitHub 保留的 GITHUB_ 命名空间: %q", raw)
	}
	if !strings.HasSuffix(s, "_") {
		s += "_"
	}
	return s, nil
}

// parseActionsBuildArgs parses the optional multi-line KEY=VALUE list that
// becomes `with: build-args:`. Blank lines and `#` comments are skipped.
func parseActionsBuildArgs(raw string) ([]string, error) {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("构建参数需为 KEY=VALUE 形式: %q", line)
		}
		if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`).MatchString(key) {
			return nil, fmt.Errorf("构建参数名格式无效: %q", key)
		}
		out = append(out, key+"="+strings.TrimSpace(value))
	}
	if len(out) > 50 {
		return nil, fmt.Errorf("构建参数过多（最多 50 条）")
	}
	return out, nil
}

func isValidActionsBranch(branch string) bool {
	if branch == "" {
		return true
	}
	if len(branch) > 128 || strings.Contains(branch, "..") || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") {
		return false
	}
	return !strings.ContainsAny(branch, " \t\r\n~^:?*[\\")
}

func boolDefault(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

func isLoopbackBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	return host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func (h *AppHandlers) setupActions(c *gin.Context) {
	if h.actionsSetup == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "GitHub App 推送服务未初始化"})
		return
	}
	app, ok := h.store.GetApp(c.Param("id"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "app not found"})
		return
	}
	if app.SourceType != "image" && app.SourceType != "raw_compose" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅容器镜像与 Compose 应用支持推送 GitHub Actions CI 工作流"})
		return
	}
	if !app.AutoDeploy || strings.TrimSpace(app.WebhookToken) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先开启应用的「CI 自动更新」后再推送工作流"})
		return
	}

	var req struct {
		Repo                   string `json:"repo"`
		Branch                 string `json:"branch"`
		Dockerfile             string `json:"dockerfile"`
		BuildContext           string `json:"build_context"`
		WorkflowPath           string `json:"workflow_path"`
		SecretPrefix           string `json:"secret_prefix"`
		BuildArgs              string `json:"build_args"`
		WriteSecrets           *bool  `json:"write_secrets"`
		WriteWorkflow          *bool  `json:"write_workflow"`
		OverwriteWorkflow      *bool  `json:"overwrite_workflow"`
		IncludeRegistrySecrets *bool  `json:"include_registry_secrets"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数格式无效"})
		return
	}

	writeSecrets := boolDefault(req.WriteSecrets, true)
	writeWorkflow := boolDefault(req.WriteWorkflow, true)
	overwriteWorkflow := boolDefault(req.OverwriteWorkflow, false)
	includeRegistry := boolDefault(req.IncludeRegistrySecrets, false)
	if !writeSecrets && !writeWorkflow {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择「写入 Secrets」或「提交工作流文件」之一"})
		return
	}

	branch := strings.TrimSpace(req.Branch)
	if !isValidActionsBranch(branch) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "分支名称格式无效"})
		return
	}

	dockerfile, err := normalizeActionsDockerfilePath(req.Dockerfile)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Build context 默认沿用应用自身的构建上下文：面板部署与 CI 构建必须指向
	// 同一个目录，否则子目录 Dockerfile 里的 COPY 会在 CI 上解析到仓库根而失败。
	ctxInput := strings.TrimSpace(req.BuildContext)
	if ctxInput == "" {
		ctxInput = strings.TrimSpace(app.BuildContext)
	}
	buildContext, err := normalizeActionsBuildContext(ctxInput)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	workflowPath, err := normalizeActionsWorkflowPath(req.WorkflowPath)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	secretPrefix, err := normalizeActionsSecretPrefix(req.SecretPrefix)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	buildArgs, err := parseActionsBuildArgs(req.BuildArgs)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	repoInput := strings.TrimSpace(req.Repo)
	if repoInput == "" {
		repoInput = strings.TrimSpace(app.CIRepo)
	}
	if repoInput == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请先填写目标 GitHub 仓库（格式如 owner/repo）"})
		return
	}

	baseURL, configured := settings.RequestBaseURL(c, h.settings)
	if strings.TrimSpace(baseURL) == "" || isLoopbackBaseURL(baseURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前面板地址为本机地址，GitHub Actions 无法回连；请先在「系统设置 → 面板域名与证书」绑定公网域名或通过公网地址访问面板"})
		return
	}
	webhookURL := strings.TrimRight(baseURL, "/") + "/api/v1/apps/webhook/_"

	secretsMap := map[string]string{}
	if writeSecrets {
		secretsMap[secretPrefix+"WEBHOOK_URL"] = webhookURL
		secretsMap[secretPrefix+"WEBHOOK_TOKEN"] = app.WebhookToken
		if includeRegistry {
			role, _ := c.Get("role")
			if role != "admin" {
				c.JSON(http.StatusForbidden, gin.H{"error": "同步私有镜像仓库凭据到仓库 Secrets 仅限管理员操作"})
				return
			}
			meta := resolveActionsImageMeta(app)
			if !meta.IsGHCR {
				if app.RegistryVaultID == "" || h.imageVault == nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "应用未绑定私有镜像仓库 Vault 凭据，无法写入 REGISTRY_USERNAME / REGISTRY_PASSWORD"})
					return
				}
				user, pass, ok := h.imageVault(app.RegistryVaultID)
				if !ok || strings.TrimSpace(user) == "" || pass == "" {
					c.JSON(http.StatusBadRequest, gin.H{"error": "关联的私有镜像仓库凭据不存在或缺少用户名/密码"})
					return
				}
				secretsMap["REGISTRY_USERNAME"] = user
				secretsMap["REGISTRY_PASSWORD"] = pass
			}
		}
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()
	result, err := h.actionsSetup.SetupActions(ctx, githubapp.ActionsSetupRequest{
		RepoFullName: repoInput,
		Branch:       branch,
		WorkflowPath: workflowPath,
		BuildWorkflow: func(resolvedBranch string) string {
			return buildActionsWorkflowYAML(app, resolvedBranch, dockerfile, buildContext, secretPrefix, buildArgs)
		},
		WriteSecrets:  writeSecrets,
		WriteWorkflow: writeWorkflow,
		Overwrite:     overwriteWorkflow,
		Secrets:       secretsMap,
	})
	if err != nil {
		var setupErr *githubapp.ActionsSetupError
		if errors.As(err, &setupErr) {
			status := setupErr.StatusCode
			if status == 0 {
				status = http.StatusBadGateway
			}
			c.JSON(status, setupErr)
			return
		}
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"ok":                    true,
		"data":                  result,
		"webhook_url":           webhookURL,
		"public_url_configured": configured,
	})
}
