package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// githubAPIBase is overridable for tests; production code keeps the default.
var githubAPIBase = "https://api.github.com"

// Client talks to the GitHub REST API as a GitHub App (JWT) or as an
// installation (installation access token).
type Client struct {
	http *http.Client
}

func NewClient() *Client {
	return &Client{http: &http.Client{Timeout: 15 * time.Second}}
}

// NewClientWithHTTP creates a Client backed by a custom http.Client (used in tests).
func NewClientWithHTTP(hc *http.Client) *Client {
	if hc == nil {
		return NewClient()
	}
	return &Client{http: hc}
}

// APIError captures non-2xx responses from the GitHub REST API so callers can
// distinguish 403 permission shortfalls and 404/409 conflicts.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	if e.StatusCode == http.StatusUnauthorized {
		return "GitHub 凭据无效或已过期 (401 Unauthorized)"
	}
	return fmt.Sprintf("GitHub API 响应异常 (%d): %s", e.StatusCode, e.Body)
}

func (c *Client) do(ctx context.Context, method, path, auth string, payload any, out any) error {
	_, err := c.doWithStatus(ctx, method, path, auth, payload, out)
	return err
}

func (c *Client) doWithStatus(ctx context.Context, method, path, auth string, payload any, out any) (int, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, githubAPIBase+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "watchman-control-server")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, &APIError{StatusCode: resp.StatusCode, Body: string(b)}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent {
		return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode, nil
}

// MintJWT signs a GitHub App JWT (RS256, at most 10 minutes of validity).
// The JWT authenticates as the App itself: it can list installations and
// mint installation tokens, but cannot read repository contents.
func MintJWT(appID int64, privateKeyPEM string) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPEM))
	if block == nil {
		return "", fmt.Errorf("私钥不是有效的 PEM 格式")
	}
	var priv *rsa.PrivateKey
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		priv = key
	} else if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		p, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return "", fmt.Errorf("私钥不是 RSA 私钥")
		}
		priv = p
	} else {
		return "", fmt.Errorf("无法解析私钥: %v", err)
	}
	now := time.Now()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}
	unsigned := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ManifestResult is what GitHub returns after exchanging a manifest code.
type ManifestResult struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	PEM           string `json:"pem"`
	WebhookSecret string `json:"webhook_secret"`
}

// ExchangeManifestCode completes the manifest flow. The code is only valid
// for one hour after the App is created on GitHub.
func (c *Client) ExchangeManifestCode(ctx context.Context, code string) (*ManifestResult, error) {
	var res ManifestResult
	path := "/app-manifests/" + url.PathEscape(code) + "/conversions"
	if err := c.do(ctx, http.MethodPost, path, "", nil, &res); err != nil {
		return nil, err
	}
	if res.ID <= 0 || res.PEM == "" {
		return nil, fmt.Errorf("GitHub 返回的 App 配置不完整")
	}
	return &res, nil
}

// InstallationInfo is one row of GET /app/installations.
type InstallationInfo struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
		Type  string `json:"type"` // User | Organization
	} `json:"account"`
	TargetType  string            `json:"target_type"` // all | selected
	Permissions map[string]string `json:"permissions,omitempty"`
	SuspendedBy *struct {
		Login string `json:"login"`
	} `json:"suspended_by"` // null when active, object when suspended
}

// Suspended reports whether the installation is suspended.
func (i InstallationInfo) Suspended() bool { return i.SuspendedBy != nil }

// ListInstallations lists the accounts the App is installed on,
// following pagination up to 5 pages.
func (c *Client) ListInstallations(ctx context.Context, jwt string) ([]InstallationInfo, error) {
	var all []InstallationInfo
	for page := 1; page <= 5; page++ {
		var list []InstallationInfo
		path := fmt.Sprintf("/app/installations?per_page=100&page=%d", page)
		if err := c.do(ctx, http.MethodGet, path, jwt, nil, &list); err != nil {
			return nil, err
		}
		all = append(all, list...)
		if len(list) < 100 {
			break
		}
	}
	return all, nil
}

// InstallationToken is a short-lived (1 hour) token scoped to one
// installation. It is used for git fetch and repo listing, and is never
// persisted — only held in memory until shortly before expiry.
type InstallationToken struct {
	Token       string            `json:"token"`
	ExpiresAt   time.Time         `json:"expires_at"`
	Permissions map[string]string `json:"permissions,omitempty"`
}

// CreateInstallationToken mints an installation access token.
func (c *Client) CreateInstallationToken(ctx context.Context, jwt string, installationID int64) (*InstallationToken, error) {
	var tok InstallationToken
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installationID)
	if err := c.do(ctx, http.MethodPost, path, jwt, map[string]any{}, &tok); err != nil {
		return nil, err
	}
	if tok.Token == "" {
		return nil, fmt.Errorf("GitHub 未返回 installation token")
	}
	return &tok, nil
}

type installationReposResp struct {
	Repositories []struct {
		FullName      string    `json:"full_name"`
		Private       bool      `json:"private"`
		Description   string    `json:"description"`
		DefaultBranch string    `json:"default_branch"`
		Language      string    `json:"language"`
		PushedAt      time.Time `json:"pushed_at"`
	} `json:"repositories"`
}

// ListInstallationRepos returns enriched repository metadata for one installation,
// following pagination up to 5 pages.
func (c *Client) ListInstallationRepos(ctx context.Context, instToken string) ([]InstallationRepo, error) {
	var repos []InstallationRepo
	for page := 1; page <= 5; page++ {
		var resp installationReposResp
		path := fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page)
		if err := c.do(ctx, http.MethodGet, path, instToken, nil, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Repositories {
			branch := r.DefaultBranch
			if branch == "" {
				branch = "main"
			}
			repos = append(repos, InstallationRepo{
				FullName:      strings.ToLower(r.FullName),
				Private:       r.Private,
				Description:   r.Description,
				DefaultBranch: branch,
				Language:      r.Language,
				PushedAt:      r.PushedAt,
			})
		}
		if len(resp.Repositories) < 100 {
			break
		}
	}
	return repos, nil
}

// GetRepoInstallation resolves which installation covers one repository, using
// the App JWT. found is false when GitHub answers 404: the App is not installed
// on the repository (or has no access to it). Callers cache that negative
// answer instead of asking again on every lookup.
func (c *Client) GetRepoInstallation(ctx context.Context, jwt, owner, repo string) (InstallationInfo, bool, error) {
	var info InstallationInfo
	path := fmt.Sprintf("/repos/%s/%s/installation", url.PathEscape(owner), url.PathEscape(repo))
	err := c.do(ctx, http.MethodGet, path, jwt, nil, &info)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return InstallationInfo{}, false, nil
		}
		return InstallationInfo{}, false, err
	}
	return info, true, nil
}

// ListRepoBranches returns branch names for one repository, using an
// installation token, following pagination up to 5 pages.
func (c *Client) ListRepoBranches(ctx context.Context, instToken, owner, repo string) ([]string, error) {
	var names []string
	for page := 1; page <= 5; page++ {
		var branches []struct {
			Name string `json:"name"`
		}
		path := fmt.Sprintf("/repos/%s/%s/branches?per_page=100&page=%d", owner, repo, page)
		if err := c.do(ctx, http.MethodGet, path, instToken, nil, &branches); err != nil {
			return nil, err
		}
		for _, b := range branches {
			names = append(names, b.Name)
		}
		if len(branches) < 100 {
			break
		}
	}
	return names, nil
}

func escapeRepoPath(filePath string) string {
	parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
	escaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(p))
	}
	return strings.Join(escaped, "/")
}

// RepoPublicKey is the repository libsodium public key used to encrypt Actions secrets.
type RepoPublicKey struct {
	KeyID string `json:"key_id"`
	Key   string `json:"key"`
}

// GetRepoPublicKey fetches the public key for encrypting GitHub Actions repository secrets.
func (c *Client) GetRepoPublicKey(ctx context.Context, instToken, owner, repo string) (*RepoPublicKey, error) {
	var pk RepoPublicKey
	path := fmt.Sprintf("/repos/%s/%s/actions/secrets/public-key", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.do(ctx, http.MethodGet, path, instToken, nil, &pk); err != nil {
		return nil, err
	}
	if pk.KeyID == "" || pk.Key == "" {
		return nil, fmt.Errorf("GitHub 未返回仓库加密公钥")
	}
	return &pk, nil
}

// PutRepoSecret creates or updates a repository Actions secret (created=true on 201).
func (c *Client) PutRepoSecret(ctx context.Context, instToken, owner, repo, secretName, encryptedValue, keyID string) (bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(secretName))
	body := map[string]string{
		"encrypted_value": encryptedValue,
		"key_id":          keyID,
	}
	status, err := c.doWithStatus(ctx, http.MethodPut, path, instToken, body, nil)
	if err != nil {
		return false, err
	}
	return status == http.StatusCreated, nil
}

// GetRepoDefaultBranch returns the repository's default branch via REST API.
func (c *Client) GetRepoDefaultBranch(ctx context.Context, instToken, owner, repo string) (string, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	path := fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))
	if err := c.do(ctx, http.MethodGet, path, instToken, nil, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.DefaultBranch), nil
}

// GetRepoContentSHA fetches the blob SHA of a file at ref, returning exists=false on 404.
func (c *Client) GetRepoContentSHA(ctx context.Context, instToken, owner, repo, filePath, ref string) (sha string, exists bool, err error) {
	path := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(owner), url.PathEscape(repo), escapeRepoPath(filePath))
	if strings.TrimSpace(ref) != "" {
		path += "?ref=" + url.QueryEscape(ref)
	}
	var out struct {
		SHA string `json:"sha"`
	}
	status, err := c.doWithStatus(ctx, http.MethodGet, path, instToken, nil, &out)
	if err != nil {
		if status == http.StatusNotFound {
			return "", false, nil
		}
		return "", false, err
	}
	return out.SHA, true, nil
}

// UpsertRepoFile creates or updates a repository file on the target branch.
func (c *Client) UpsertRepoFile(ctx context.Context, instToken, owner, repo, filePath, branch, message, content, existingSHA string) (commitURL, htmlURL string, err error) {
	path := fmt.Sprintf("/repos/%s/%s/contents/%s", url.PathEscape(owner), url.PathEscape(repo), escapeRepoPath(filePath))
	payload := map[string]string{
		"message": message,
		"content": base64.StdEncoding.EncodeToString([]byte(content)),
	}
	if strings.TrimSpace(branch) != "" {
		payload["branch"] = strings.TrimSpace(branch)
	}
	if strings.TrimSpace(existingSHA) != "" {
		payload["sha"] = strings.TrimSpace(existingSHA)
	}
	var out struct {
		Content *struct {
			HTMLURL string `json:"html_url"`
		} `json:"content"`
		Commit *struct {
			HTMLURL string `json:"html_url"`
		} `json:"commit"`
	}
	if err := c.do(ctx, http.MethodPut, path, instToken, payload, &out); err != nil {
		return "", "", err
	}
	if out.Commit != nil {
		commitURL = out.Commit.HTMLURL
	}
	if out.Content != nil {
		htmlURL = out.Content.HTMLURL
	}
	return commitURL, htmlURL, nil
}
