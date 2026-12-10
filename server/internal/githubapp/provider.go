package githubapp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// tokenCall coalesces concurrent mints for one installation. gen pins the
// call to the config generation it started under: ResetCache bumps gen, so a
// result minted before a config change is neither cached nor handed back.
type tokenCall struct {
	gen  uint64
	done chan struct{}
	tok  string
	err  error
}

// repoMissTTL bounds how long an "App not installed on this repo" answer is
// trusted. Installation changes are also delivered by webhooks, so the TTL
// only guards against repeatedly paying for a lookup that will not change.
const repoMissTTL = 5 * time.Minute

// maxRepoMisses caps the negative cache; expired entries are pruned first.
const maxRepoMisses = 1024

// TokenProvider resolves a git-fetch credential for a repository from the
// GitHub App installations. It sits between the app's explicit Vault
// credential and the legacy provider token in the deploy credential chain:
// explicit vault credential > installation token > provider token.
//
// Tokens are minted on demand and cached in memory only, refreshed when
// fewer than 5 minutes of validity remain. They are never persisted.
type TokenProvider struct {
	store  *Store
	client *Client
	mu     sync.Mutex
	cache  map[int64]cachedToken
	gen    uint64
	flight map[int64]*tokenCall
	misses map[string]time.Time // normalized repo -> negative-cache expiry
}

func NewTokenProvider(store *Store, client *Client) *TokenProvider {
	return &TokenProvider{
		store:  store,
		client: client,
		cache:  map[int64]cachedToken{},
		flight: map[int64]*tokenCall{},
		misses: map[string]time.Time{},
	}
}

// InstallationTokenForRepo returns an installation token that can read the
// given repository, or false when no installation covers it.
func (p *TokenProvider) InstallationTokenForRepo(repoURL string) (string, bool) {
	norm := NormalizeRepoURL(repoURL)
	// The token is only meaningful for github.com remotes: a bare
	// "owner/repo" string stored for another host must never resolve to a
	// GitHub installation token.
	if norm == "" || !strings.Contains(strings.ToLower(repoURL), "github.com") || !p.store.Configured() {
		return "", false
	}
	if inst, ok := p.store.FindInstallationForRepo(norm); ok {
		if tok, err := p.tokenFor(inst.ID); err == nil {
			return tok, true
		}
		return "", false
	}
	// Cache miss: ask GitHub which installation covers this one repository.
	// One App-JWT call replaces the former full RefreshRepos (list every
	// installation, mint a token for each, list all their repos) that ran on
	// every miss — including repos the App does not cover at all.
	parts := strings.SplitN(norm, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	p.mu.Lock()
	if until, ok := p.misses[norm]; ok && time.Now().Before(until) {
		p.mu.Unlock()
		return "", false
	}
	gen := p.gen
	cfg, ok := p.store.GetConfig()
	p.mu.Unlock()
	if !ok {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	jwt, err := MintJWT(cfg.AppID, cfg.PrivateKeyPEM)
	if err != nil {
		return "", false
	}
	inst, found, err := p.client.GetRepoInstallation(ctx, jwt, parts[0], parts[1])
	if err != nil {
		return "", false
	}
	p.mu.Lock()
	// A config change/disconnect while the lookup was in flight invalidates
	// the answer; the next lookup re-reads the current identity.
	if p.gen != gen {
		p.mu.Unlock()
		return "", false
	}
	if !found || inst.Suspended() {
		p.pruneMissesLocked()
		p.misses[norm] = time.Now().Add(repoMissTTL)
		p.mu.Unlock()
		return "", false
	}
	p.mu.Unlock()
	if tok, err := p.tokenFor(inst.ID); err == nil {
		return tok, true
	}
	return "", false
}

// ResetCache drops all cached installation tokens. Call it when the App
// configuration changes or is disconnected, so a stale token minted under
// an old identity can never be reused. Bumping gen also invalidates mints
// that are already in flight: their result is dropped and callers retry.
func (p *TokenProvider) ResetCache() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cache = map[int64]cachedToken{}
	p.misses = map[string]time.Time{}
	p.gen++
}

// InvalidateInstallation drops the cached token for one installation and the
// negative repo cache, and bumps gen so an in-flight mint started against the
// old repository scope is neither cached nor handed back. Webhooks use this
// when repositories are added to or removed from an installation.
func (p *TokenProvider) InvalidateInstallation(installationID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cache, installationID)
	p.misses = map[string]time.Time{}
	p.gen++
}

// pruneMissesLocked expires stale negative entries, then evicts oldest
// insertions until there is room for one more. Without the hard cap a burst
// of uncovered repositories could grow the map without bound.
func (p *TokenProvider) pruneMissesLocked() {
	now := time.Now()
	for name, until := range p.misses {
		if now.After(until) {
			delete(p.misses, name)
		}
	}
	for len(p.misses) >= maxRepoMisses {
		oldestName := ""
		var oldest time.Time
		for name := range p.misses {
			until := p.misses[name]
			if oldestName == "" || until.Before(oldest) {
				oldestName, oldest = name, until
			}
		}
		delete(p.misses, oldestName)
	}
}

// tokenFor returns a usable token for one installation, minting it when the
// cache is cold or nearly expired. The network call never runs under p.mu:
// a slow GitHub response must not block token lookups for other installations.
// Concurrent cold lookups for the same installation share one mint.
func (p *TokenProvider) tokenFor(installationID int64) (string, error) {
	// Two attempts: the second covers a ResetCache landing while the first
	// mint was in flight (its result would belong to the old App identity).
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		cfg, ok := p.store.GetConfig()
		if !ok {
			p.mu.Unlock()
			return "", errNotConfigured
		}
		if cached, ok := p.cache[installationID]; ok && time.Until(cached.expiresAt) > 5*time.Minute {
			p.mu.Unlock()
			return cached.token, nil
		}
		if call, ok := p.flight[installationID]; ok && call.gen == p.gen {
			p.mu.Unlock()
			<-call.done
			p.mu.Lock()
			stale := call.gen != p.gen
			p.mu.Unlock()
			if !stale {
				return call.tok, call.err
			}
			continue
		}
		call := &tokenCall{gen: p.gen, done: make(chan struct{})}
		p.flight[installationID] = call
		p.mu.Unlock()

		tok, expiresAt, err := p.mint(installationID, cfg)

		p.mu.Lock()
		if err == nil && call.gen == p.gen {
			p.cache[installationID] = cachedToken{token: tok, expiresAt: expiresAt}
		}
		call.tok, call.err = tok, err
		if p.flight[installationID] == call {
			delete(p.flight, installationID)
		}
		stale := call.gen != p.gen
		p.mu.Unlock()
		close(call.done)

		if !stale {
			return tok, err
		}
	}
	return "", errConfigChanged
}

func (p *TokenProvider) mint(installationID int64, cfg *Config) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	jwt, err := MintJWT(cfg.AppID, cfg.PrivateKeyPEM)
	if err != nil {
		return "", time.Time{}, err
	}
	tok, err := p.client.CreateInstallationToken(ctx, jwt, installationID)
	if err != nil {
		return "", time.Time{}, err
	}
	return tok.Token, tok.ExpiresAt, nil
}

// RefreshRepos re-lists every installation's repositories from GitHub and
// updates the store cache. Installations are fetched in parallel (bounded
// to 4 concurrent workers) so a multi-installation account syncs in seconds
// rather than one 15s client timeout after another.
//
// Merge semantics (a partial refresh must never silently drop coverage):
// installations whose token/repos fetch fails keep their previous cached
// record; only installations absent from GitHub's fresh list are dropped
// (genuinely uninstalled). An error is still returned naming how many
// installations failed to refresh, so callers can report honestly — but the
// merged state is persisted regardless.
func (p *TokenProvider) RefreshRepos() error {
	cfg, ok := p.store.GetConfig()
	if !ok {
		return errNotConfigured
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	jwt, err := MintJWT(cfg.AppID, cfg.PrivateKeyPEM)
	if err != nil {
		return err
	}
	installations, err := p.client.ListInstallations(ctx, jwt)
	if err != nil {
		return err
	}
	type fetched struct {
		inst   Installation
		failed bool
	}
	results := make([]fetched, len(installations))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, info := range installations {
		wg.Add(1)
		go func(i int, info InstallationInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rec := Installation{
				ID:           info.ID,
				AccountLogin: info.Account.Login,
				AccountType:  info.Account.Type,
				TargetType:   info.TargetType,
				Permissions:  clonePerms(info.Permissions),
				Suspended:    info.Suspended(),
				UpdatedAt:    time.Now(),
			}
			tok, err := p.client.CreateInstallationToken(ctx, jwt, info.ID)
			if err != nil {
				results[i] = fetched{inst: rec, failed: true}
				return
			}
			repos, err := p.client.ListInstallationRepos(ctx, tok.Token)
			if err != nil {
				results[i] = fetched{inst: rec, failed: true}
				return
			}
			rec.Repos = repos
			results[i] = fetched{inst: rec}
		}(i, info)
	}
	wg.Wait()
	old := p.store.Installations()
	oldByID := make(map[int64]Installation, len(old))
	for _, o := range old {
		oldByID[o.ID] = o
	}
	var out []Installation
	failed := 0
	for _, r := range results {
		if r.failed {
			failed++
			// Keep the previous cached record (repos included) instead of
			// dropping the installation from coverage.
			if prev, ok := oldByID[r.inst.ID]; ok {
				out = append(out, prev)
			}
			continue
		}
		out = append(out, r.inst)
	}
	if out == nil {
		out = []Installation{}
	}
	if err := p.store.SetInstallations(out); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d 个安装的仓库清单刷新失败，已保留旧缓存", failed)
	}
	return nil
}

var errNotConfigured = errString("github app 未配置")

var errConfigChanged = errString("GitHub App 配置在获取令牌期间发生变化")

type errString string

func (e errString) Error() string { return string(e) }
