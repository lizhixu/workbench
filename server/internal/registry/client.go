package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// Long enough to fetch a config blob through one redirect across the CDN on
	// slow international networks (ghcr.io blobs redirect to blob.core.windows.net),
	// but short enough that an unresponsive registry fails fast.
	defaultTimeout = 12 * time.Second

	// MaxConfigSize bounds the image config blob we are willing to read
	// (configs are normally a few KB).
	maxConfigSize = 1 << 20
	// MaxManifestSize bounds a manifest / index document.
	maxManifestSize = 1 << 20
)

// Accept header covering Docker manifest v2, manifest list and both OCI forms.
const manifestAccept = "application/vnd.docker.distribution.manifest.v2+json" +
	", application/vnd.docker.distribution.manifest.list.v2+json" +
	", application/vnd.oci.image.manifest.v1+json" +
	", application/vnd.oci.image.index.v1+json"

// indexMediaTypes identify manifest lists / OCI indexes which need a second hop.
var indexMediaTypes = map[string]bool{
	"application/vnd.docker.distribution.manifest.list.v2+json": true,
	"application/vnd.oci.image.index.v1+json":                   true,
}

// Client talks to Docker Registry V2 endpoints for read-only metadata probing.
// Zero value is usable; Scheme defaults to https.
type Client struct {
	// Scheme can be overridden to "http" by tests (httptest servers).
	Scheme string
	// InsecureSkipVerify disables TLS verification for self-hosted registries
	// with self-signed certificates. Off by default.
	InsecureSkipVerify bool
	// Timeout bounds a single registry round-trip.
	Timeout time.Duration

	// allowPrivateHosts disables the SSRF guards (safe dialer, redirect and
	// realm validation). Test-only: in-package tests point the client at
	// httptest loopback servers. Never set in production code.
	allowPrivateHosts bool

	http *http.Client
}

// NewClient returns a Client with production defaults.
func NewClient() *Client { return &Client{} }

func (c *Client) httpClient() *http.Client {
	if c.http != nil {
		return c.http
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// SSRF enforcement at the connection layer: every dialed target must
	// resolve to public IPs, and every redirect target is validated before
	// it is followed (see ssrf.go). This closes the DNS-rebinding window
	// that a parse-time-only hostname check would leave open.
	tr.DialContext = c.safeDialContext
	if c.InsecureSkipVerify {
		tr.TLSClientConfig = insecureTLSConfig()
	}
	c.http = &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: c.checkRedirect}
	return c.http
}

func (c *Client) baseURL(registry string) string {
	scheme := c.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, registry)
}

// dockerHubMirrors are public Docker Hub pull-through mirrors used as a
// best-effort fallback when the upstream api host is unreachable (common on
// CN networks). Read-only metadata probing only.
var dockerHubMirrors = []string{
	"docker.m.daocloud.io",
}

// authChallenge captures a Bearer challenge from Www-Authenticate.
type authChallenge struct {
	Realm   string
	Service string
	Scope   string
}

func parseBearerChallenge(v string) *authChallenge {
	if v == "" {
		return nil
	}
	kt, rest, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(strings.TrimSpace(kt), "bearer") {
		return nil
	}
	ch := &authChallenge{}
	for _, part := range strings.Split(rest, ",") {
		k, val, hasEq := strings.Cut(strings.TrimSpace(part), "=")
		if !hasEq {
			continue
		}
		val = strings.Trim(val, `"`)
		switch strings.ToLower(k) {
		case "realm":
			ch.Realm = val
		case "service":
			ch.Service = val
		case "scope":
			ch.Scope = val
		}
	}
	if ch.Realm == "" {
		return nil
	}
	return ch
}

// Credentials carries optional username/secret (Basic auth for token exchange
// or Basic registry challenges) for probing private images.
type Credentials struct {
	Username string
	Secret   string
}

func applyBasicCredentials(req *http.Request, creds *Credentials, allowInsecure bool) bool {
	if creds == nil || creds.Username == "" || creds.Secret == "" {
		return false
	}
	if req.URL.Scheme != "https" && !allowInsecure {
		return false
	}
	req.SetBasicAuth(creds.Username, creds.Secret)
	return true
}

type authState struct {
	token    string
	useBasic bool
	creds    *Credentials
}

// fetchToken performs the Realm token exchange for pull scope, attaching
// Basic credentials when provided for private registries.
func (c *Client) fetchToken(ctx context.Context, ch *authChallenge, creds *Credentials) (string, error) {
	u, err := url.Parse(ch.Realm)
	if err != nil {
		return "", fmt.Errorf("token realm 非法: %w", err)
	}
	// A hostile registry controls the Www-Authenticate realm: it must pass
	// the same public-host validation as any registry address, otherwise the
	// token exchange itself becomes an SSRF vector into the internal network.
	if !c.allowPrivateHosts {
		if err := validatePublicHost(ctx, u.Host); err != nil {
			return "", err
		}
	}
	q := u.Query()
	if ch.Service != "" {
		q.Set("service", ch.Service)
	}
	if ch.Scope != "" {
		q.Set("scope", ch.Scope)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	usedCreds := applyBasicCredentials(req, creds, c.allowPrivateHosts)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		if usedCreds && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return "", fmt.Errorf("镜像仓库凭据认证失败或无读取权限 (%s)", resp.Status)
		}
		return "", fmt.Errorf("token 交换失败 (%s)", resp.Status)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("token 响应解析失败: %w", err)
	}
	tok := body.Token
	if tok == "" {
		tok = body.AccessToken
	}
	if tok == "" {
		return "", fmt.Errorf("token 响应为空")
	}
	return tok, nil
}

// getJSON performs an authorized GET that transparently answers Bearer (and,
// when credentials are supplied, Basic) challenges once. out receives the
// decoded JSON body.
func (c *Client) getJSON(ctx context.Context, fullURL string, accept string, auth authState, out any) (authState, error) {
	do := func(st authState) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("User-Agent", "watchman-registry-probe")
		if st.token != "" {
			req.Header.Set("Authorization", "Bearer "+st.token)
		} else if st.useBasic {
			applyBasicCredentials(req, st.creds, c.allowPrivateHosts)
		}
		return c.httpClient().Do(req)
	}

	resp, err := do(auth)
	if err != nil {
		return authState{}, err
	}
	defer resp.Body.Close()

	nextAuth := auth
	if resp.StatusCode == http.StatusUnauthorized {
		wwwAuth := resp.Header.Get("Www-Authenticate")
		if ch := parseBearerChallenge(wwwAuth); ch != nil && strings.HasPrefix(ch.Realm, "http") {
			tok, err := c.fetchToken(ctx, ch, auth.creds)
			if err != nil {
				return authState{}, err
			}
			nextAuth.token = tok
			nextAuth.useBasic = false
			resp.Body.Close()
			resp, err = do(nextAuth)
			if err != nil {
				return authState{}, err
			}
			defer resp.Body.Close()
		} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(wwwAuth)), "basic") &&
			auth.creds != nil && auth.creds.Username != "" && auth.creds.Secret != "" {
			nextAuth.token = ""
			nextAuth.useBasic = true
			resp.Body.Close()
			resp, err = do(nextAuth)
			if err != nil {
				return authState{}, err
			}
			defer resp.Body.Close()
		} else {
			return authState{}, fmt.Errorf("镜像仓库要求认证但未提供可处理的认证挑战 (%s)", resp.Status)
		}
	}

	if resp.StatusCode == http.StatusNotFound {
		return authState{}, fmt.Errorf("镜像或 tag 不存在 (%s)", resp.Status)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if auth.creds != nil && auth.creds.Username != "" && auth.creds.Secret != "" {
			return authState{}, fmt.Errorf("镜像仓库凭据认证失败或无读取权限 (%s)", resp.Status)
		}
		return authState{}, fmt.Errorf("镜像仓库拒绝匿名读取（可能为私有镜像）(%s)", resp.Status)
	}
	if resp.StatusCode/100 != 2 {
		// Deliberately no upstream body excerpt: an attacker-controlled
		// registry could otherwise exfiltrate internal content through the
		// error string surfaced to API callers.
		return authState{}, fmt.Errorf("仓库响应异常 (%s)", resp.Status)
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestSize)).Decode(out); err != nil {
		return authState{}, fmt.Errorf("清单解析失败: %w", err)
	}
	return nextAuth, nil
}
