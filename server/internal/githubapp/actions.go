package githubapp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"golang.org/x/crypto/nacl/box"
)

// EncryptActionSecret encrypts a GitHub Actions secret plaintext with the
// repository's base64-encoded libsodium public key using sealed box
// (crypto_box_seal).
func EncryptActionSecret(publicKeyB64, plaintext string) (string, error) {
	rawKey, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKeyB64))
	if err != nil {
		return "", fmt.Errorf("解析仓库公钥失败: %w", err)
	}
	if len(rawKey) != 32 {
		return "", fmt.Errorf("仓库公钥长度无效: got %d bytes, want 32", len(rawKey))
	}
	var recipientKey [32]byte
	copy(recipientKey[:], rawKey)
	encrypted, err := box.SealAnonymous(nil, []byte(plaintext), &recipientKey, rand.Reader)
	if err != nil {
		return "", fmt.Errorf("加密 Secret 失败: %w", err)
	}
	return base64.StdEncoding.EncodeToString(encrypted), nil
}

// ActionsSetupRequest describes a one-click GitHub Actions repository setup
// operation (writing repository secrets and/or committing a workflow YAML).
type ActionsSetupRequest struct {
	RepoFullName    string
	Branch          string
	WorkflowPath    string
	WorkflowContent string
	BuildWorkflow   func(resolvedBranch string) string
	CommitMessage   string
	Secrets         map[string]string
	WriteSecrets    bool
	WriteWorkflow   bool
	Overwrite       bool
}

// SecretWriteResult describes the outcome of writing one repository secret.
type SecretWriteResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "created" | "updated"
}

// ActionsSetupResult summarizes everything written to the target repository.
type ActionsSetupResult struct {
	Repo           string              `json:"repo"`
	Branch         string              `json:"branch"`
	WorkflowPath   string              `json:"workflow_path,omitempty"`
	WorkflowAction string              `json:"workflow_action,omitempty"` // "created" | "updated"
	WorkflowURL    string              `json:"workflow_url,omitempty"`
	CommitURL      string              `json:"commit_url,omitempty"`
	Secrets        []SecretWriteResult `json:"secrets,omitempty"`
}

// ActionsSetupError carries HTTP status plus permission-upgrade links when an
// existing GitHub App still lacks write scopes for workflows or secrets.
type ActionsSetupError struct {
	StatusCode             int      `json:"-"`
	Message                string   `json:"error"`
	NeedsPermissionUpgrade bool     `json:"needs_permission_upgrade,omitempty"`
	MissingPermissions     []string `json:"missing_permissions,omitempty"`
	SettingsURL            string   `json:"settings_url,omitempty"`
	InstallSettingsURL     string   `json:"install_settings_url,omitempty"`
}

func (e *ActionsSetupError) Error() string { return e.Message }

// ActionsSetupService orchestrates pushing Actions secrets & workflow files
// using the configured GitHub App installation token.
type ActionsSetupService struct {
	store    *Store
	client   *Client
	provider *TokenProvider
}

func NewActionsSetupService(store *Store, client *Client, provider *TokenProvider) *ActionsSetupService {
	return &ActionsSetupService{store: store, client: client, provider: provider}
}

func formatMissingPermNames(missing []string) string {
	labels := make([]string, 0, len(missing))
	for _, k := range missing {
		switch k {
		case "contents":
			labels = append(labels, "Contents (Read and write)")
		case "workflows":
			labels = append(labels, "Workflows (Read and write)")
		case "secrets":
			labels = append(labels, "Secrets (Read and write)")
		default:
			labels = append(labels, k)
		}
	}
	return strings.Join(labels, "、")
}

func (s *ActionsSetupService) permissionError(slug string, inst Installation, missing []string, prefix string) *ActionsSetupError {
	msg := fmt.Sprintf("%s：当前 GitHub App 缺少写权限（%s）。请在 GitHub App 权限设置中开启并重新确认安装授权后点击「同步安装」重试", prefix, formatMissingPermNames(missing))
	return &ActionsSetupError{
		StatusCode:             http.StatusForbidden,
		Message:                msg,
		NeedsPermissionUpgrade: true,
		MissingPermissions:     missing,
		SettingsURL:            AppPermissionsURL(slug),
		InstallSettingsURL:     InstallationSettingsURL(inst),
	}
}

func (s *ActionsSetupService) translateAPIError(slug string, inst Installation, err error, prefix string, suspectedPerms []string) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusForbidden:
			return s.permissionError(slug, inst, suspectedPerms, prefix)
		case http.StatusNotFound:
			return &ActionsSetupError{
				StatusCode:         http.StatusNotFound,
				Message:            fmt.Sprintf("%s：目标仓库、分支或接口未找到（请确认仓库已开启 GitHub Actions 且分支存在）", prefix),
				InstallSettingsURL: InstallationSettingsURL(inst),
			}
		case http.StatusConflict, http.StatusUnprocessableEntity:
			return &ActionsSetupError{
				StatusCode: http.StatusConflict,
				Message:    fmt.Sprintf("%s：%s", prefix, apiErr.Body),
			}
		}
	}
	return &ActionsSetupError{
		StatusCode: http.StatusBadGateway,
		Message:    fmt.Sprintf("%s：%v", prefix, err),
	}
}

// SetupActions writes requested repository secrets and/or commits the workflow YAML.
func (s *ActionsSetupService) SetupActions(ctx context.Context, req ActionsSetupRequest) (*ActionsSetupResult, error) {
	if s.store == nil || !s.store.Configured() {
		return nil, &ActionsSetupError{
			StatusCode: http.StatusBadRequest,
			Message:    "尚未配置 GitHub App，请先在「系统设置 → Git 集成」创建并安装 GitHub App",
		}
	}
	cfg, _ := s.store.GetConfig()
	norm := NormalizeRepoURL(req.RepoFullName)
	parts := strings.Split(norm, "/")
	if norm == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" ||
		strings.ContainsAny(norm, " \t\r\n?#\\") || parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return nil, &ActionsSetupError{
			StatusCode: http.StatusBadRequest,
			Message:    "请提供有效的 GitHub 仓库（格式如 owner/repo）",
		}
	}
	owner, repo := parts[0], parts[1]

	inst, ok := s.store.FindInstallationForRepo(norm)
	if !ok && s.provider != nil {
		_ = s.provider.RefreshRepos()
		inst, ok = s.store.FindInstallationForRepo(norm)
	}
	if !ok {
		for _, cand := range s.store.Installations() {
			if cand.Suspended {
				for _, r := range cand.Repos {
					if strings.EqualFold(r.FullName, norm) {
						return nil, &ActionsSetupError{
							StatusCode:         http.StatusForbidden,
							Message:            fmt.Sprintf("GitHub App 在 @%s 下的安装已被暂停，请先在 GitHub 恢复后重试", cand.AccountLogin),
							InstallSettingsURL: InstallationSettingsURL(cand),
						}
					}
				}
			}
		}
		var firstInstallURL string
		if all := s.store.Installations(); len(all) > 0 {
			firstInstallURL = InstallationSettingsURL(all[0])
		}
		return nil, &ActionsSetupError{
			StatusCode:         http.StatusNotFound,
			Message:            fmt.Sprintf("仓库 %s 不在当前 GitHub App 授权范围内，请先到安装设置勾选该仓库并点击「同步安装」", norm),
			InstallSettingsURL: firstInstallURL,
		}
	}

	jwt, err := MintJWT(cfg.AppID, cfg.PrivateKeyPEM)
	if err != nil {
		return nil, &ActionsSetupError{
			StatusCode: http.StatusInternalServerError,
			Message:    "签名 GitHub App JWT 失败: " + err.Error(),
		}
	}
	// Mint a fresh installation token directly rather than reading the in-memory
	// cache so any permission upgrade accepted seconds ago takes effect immediately.
	tok, err := s.client.CreateInstallationToken(ctx, jwt, inst.ID)
	if err != nil {
		return nil, &ActionsSetupError{
			StatusCode: http.StatusBadGateway,
			Message:    "获取 GitHub App 安装令牌失败: " + err.Error(),
		}
	}
	if len(tok.Permissions) > 0 {
		_ = s.store.UpdateInstallationPermissions(inst.ID, tok.Permissions)
		if missing := MissingActionsPermissionsFor(tok.Permissions, req.WriteWorkflow, req.WriteSecrets && len(req.Secrets) > 0); len(missing) > 0 {
			return nil, s.permissionError(cfg.Slug, inst, missing, "无法自动推送 GitHub Actions 配置")
		}
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		for _, r := range inst.Repos {
			if strings.EqualFold(r.FullName, norm) && strings.TrimSpace(r.DefaultBranch) != "" {
				branch = strings.TrimSpace(r.DefaultBranch)
				break
			}
		}
	}
	if branch == "" {
		if def, err := s.client.GetRepoDefaultBranch(ctx, tok.Token, owner, repo); err == nil && def != "" {
			branch = def
		} else {
			branch = "main"
		}
	}

	workflowPath := strings.TrimSpace(req.WorkflowPath)
	if workflowPath == "" {
		workflowPath = ".github/workflows/watchman-deploy.yml"
	}
	var existingSHA string
	if req.WriteWorkflow {
		if !strings.HasPrefix(workflowPath, ".github/workflows/") ||
			(!strings.HasSuffix(workflowPath, ".yml") && !strings.HasSuffix(workflowPath, ".yaml")) ||
			strings.Contains(workflowPath, "..") {
			return nil, &ActionsSetupError{
				StatusCode: http.StatusBadRequest,
				Message:    "工作流路径必须位于 .github/workflows/ 目录且以 .yml 或 .yaml 结尾",
			}
		}
		sha, exists, err := s.client.GetRepoContentSHA(ctx, tok.Token, owner, repo, workflowPath, branch)
		if err != nil {
			return nil, s.translateAPIError(cfg.Slug, inst, err, "检查工作流文件失败", []string{"contents", "workflows"})
		}
		if exists && !req.Overwrite {
			return nil, &ActionsSetupError{
				StatusCode: http.StatusConflict,
				Message:    fmt.Sprintf("仓库 %s 分支 %s 已存在 %s；若需替换请勾选「覆盖已有工作流文件」", norm, branch, workflowPath),
			}
		}
		existingSHA = sha
	}

	res := &ActionsSetupResult{
		Repo:   norm,
		Branch: branch,
	}

	if req.WriteSecrets && len(req.Secrets) > 0 {
		pk, err := s.client.GetRepoPublicKey(ctx, tok.Token, owner, repo)
		if err != nil {
			return nil, s.translateAPIError(cfg.Slug, inst, err, "读取仓库 Actions 公钥失败", []string{"secrets"})
		}
		names := make([]string, 0, len(req.Secrets))
		for k := range req.Secrets {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			enc, err := EncryptActionSecret(pk.Key, req.Secrets[name])
			if err != nil {
				return nil, &ActionsSetupError{
					StatusCode: http.StatusInternalServerError,
					Message:    err.Error(),
				}
			}
			created, err := s.client.PutRepoSecret(ctx, tok.Token, owner, repo, name, enc, pk.KeyID)
			if err != nil {
				return nil, s.translateAPIError(cfg.Slug, inst, err, fmt.Sprintf("写入 Secret %s 失败", name), []string{"secrets"})
			}
			st := "updated"
			if created {
				st = "created"
			}
			res.Secrets = append(res.Secrets, SecretWriteResult{Name: name, Status: st})
		}
	}

	if req.WriteWorkflow {
		content := req.WorkflowContent
		if req.BuildWorkflow != nil {
			content = req.BuildWorkflow(branch)
		}
		if strings.TrimSpace(content) == "" {
			return nil, &ActionsSetupError{
				StatusCode: http.StatusBadRequest,
				Message:    "工作流 YAML 内容不能为空",
			}
		}
		commitMsg := strings.TrimSpace(req.CommitMessage)
		if commitMsg == "" {
			commitMsg = "chore(ci): configure Watchman GitHub Actions deploy workflow"
		}
		commitURL, htmlURL, err := s.client.UpsertRepoFile(ctx, tok.Token, owner, repo, workflowPath, branch, commitMsg, content, existingSHA)
		if err != nil {
			prefix := "提交工作流文件失败"
			if len(res.Secrets) > 0 {
				prefix = "Actions Secrets 已写入，但提交工作流文件失败"
			}
			return nil, s.translateAPIError(cfg.Slug, inst, err, prefix, []string{"contents", "workflows"})
		}
		res.WorkflowPath = workflowPath
		res.WorkflowURL = htmlURL
		res.CommitURL = commitURL
		if existingSHA != "" {
			res.WorkflowAction = "updated"
		} else {
			res.WorkflowAction = "created"
		}
	}

	return res, nil
}
