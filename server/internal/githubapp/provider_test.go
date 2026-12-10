package githubapp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Fake GitHub API for RefreshRepos: installation 11 refreshes cleanly,
// installation 22 fails at the token step. A partial refresh must keep 22's
// previous cached repos instead of dropping the installation from coverage.
func TestRefreshReposKeepsFailedInstallations(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":11,"account":{"login":"acme","type":"Organization"},"target_type":"selected","suspended_by":null},
			{"id":22,"account":{"login":"other","type":"User"},"target_type":"selected","suspended_by":null}
		]`))
	})
	mux.HandleFunc("/app/installations/11/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "tok-11",
			"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/app/installations/22/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-11" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"repositories": []map[string]any{{
				"full_name":      "Acme/Web",
				"private":        true,
				"description":    "Web app",
				"default_branch": "develop",
				"language":       "TypeScript",
			}},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	oldBase := githubAPIBase
	githubAPIBase = srv.URL
	defer func() { githubAPIBase = oldBase }()

	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetConfig(&Config{AppID: 1, Slug: "test", PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetInstallations([]Installation{
		{ID: 11, AccountLogin: "acme", Repos: []InstallationRepo{{FullName: "acme/old"}}},
		{ID: 22, AccountLogin: "other", Repos: []InstallationRepo{{FullName: "acme/legacy"}}},
	}); err != nil {
		t.Fatal(err)
	}

	p := NewTokenProvider(store, NewClient())
	err = p.RefreshRepos()
	if err == nil {
		t.Fatal("partial refresh should report an error")
	}
	if !strings.Contains(err.Error(), "1") {
		t.Fatalf("error should name the failed count, got: %v", err)
	}
	byID := map[int64]Installation{}
	for _, inst := range store.Installations() {
		byID[inst.ID] = inst
	}
	if got := byID[11].Repos; len(got) != 1 || got[0].FullName != "acme/web" || !got[0].Private || got[0].DefaultBranch != "develop" {
		t.Fatalf("installation 11 should carry refreshed rich repos, got %+v", got)
	}
	if got := byID[22].Repos; len(got) != 1 || got[0].FullName != "acme/legacy" {
		t.Fatalf("installation 22 must keep its previous repos, got %+v", got)
	}
}

// A repository URL that is not github.com must never resolve to an
// installation token, even when a same-named repository is installed.
func TestInstallationTokenForRepoRejectsNonGitHub(t *testing.T) {
	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetConfig(&Config{AppID: 1, PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetInstallations([]Installation{
		{ID: 11, AccountLogin: "acme", Repos: []InstallationRepo{{FullName: "acme/web"}}},
	}); err != nil {
		t.Fatal(err)
	}
	p := NewTokenProvider(store, NewClient())
	for _, url := range []string{
		"https://gitlab.example.com/acme/web",
		"acme/web",
	} {
		if tok, ok := p.InstallationTokenForRepo(url); ok || tok != "" {
			t.Fatalf("non-GitHub URL %q must not resolve a token", url)
		}
	}
}

func newTokenTestProvider(t *testing.T) *TokenProvider {
	t.Helper()
	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetConfig(&Config{AppID: 1, PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	return NewTokenProvider(store, NewClient())
}

func overrideGitHubAPI(t *testing.T, srv *httptest.Server) {
	t.Helper()
	oldBase := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = oldBase })
}

func tokenJSON(w http.ResponseWriter, token string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":      token,
		"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
	})
}

// A slow token mint must not block lookups for other installations: the
// provider lock only guards cache and flight bookkeeping, never the HTTP call.
func TestTokenForDoesNotLockDuringNetworkCall(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	started := make(chan struct{})
	var startedOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/11/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		<-release
		tokenJSON(w, "tok-11")
	})
	mux.HandleFunc("/app/installations/22/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenJSON(w, "tok-22")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	if tok, err := p.tokenFor(22); err != nil || tok != "tok-22" {
		t.Fatalf("warm-up tokenFor(22) = %q, %v", tok, err)
	}

	type result struct {
		tok string
		err error
	}
	res11 := make(chan result, 1)
	go func() {
		tok, err := p.tokenFor(11)
		res11 <- result{tok, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("installation 11 token request never reached the fake GitHub API")
	}

	// Installation 22 is cached, so this lookup is all lock work. It must not
	// wait for installation 11's blocked network call.
	done := make(chan result, 1)
	go func() {
		tok, err := p.tokenFor(22)
		done <- result{tok, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.tok != "tok-22" {
			t.Fatalf("tokenFor(22) = %q, %v", got.tok, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tokenFor(22) blocked behind installation 11's network call")
	}

	unblock()
	select {
	case got := <-res11:
		if got.err != nil || got.tok != "tok-11" {
			t.Fatalf("tokenFor(11) = %q, %v", got.tok, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tokenFor(11) did not finish after the fake API was released")
	}
}

// Concurrent cold lookups for the same installation share one GitHub mint.
func TestTokenForCoalescesConcurrentColdLookups(t *testing.T) {
	var calls int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	started := make(chan struct{})
	var startedOnce sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/11/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		startedOnce.Do(func() { close(started) })
		<-release
		tokenJSON(w, "tok-11")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	const n = 8
	type result struct {
		tok string
		err error
	}
	results := make(chan result, n)
	for i := 0; i < n; i++ {
		go func() {
			tok, err := p.tokenFor(11)
			results <- result{tok, err}
		}()
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no token request reached the fake GitHub API")
	}
	unblock()
	for i := 0; i < n; i++ {
		select {
		case got := <-results:
			if got.err != nil || got.tok != "tok-11" {
				t.Fatalf("lookup %d = %q, %v", i, got.tok, got.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d/%d lookups finished", i, n)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("GitHub token endpoint called %d times, want 1 (coalesced)", got)
	}
}

// ResetCache during an in-flight mint must discard that result (old App
// identity), re-mint under the current config and cache only the new token.
func TestTokenForDiscardsStaleMintAfterReset(t *testing.T) {
	var calls int32
	started := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	defer release()

	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/11/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			close(started)
			<-releaseFirst
		}
		tokenJSON(w, fmt.Sprintf("tok-%d", n))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	type result struct {
		tok string
		err error
	}
	res := make(chan result, 1)
	go func() {
		tok, err := p.tokenFor(11)
		res <- result{tok, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("token request never reached the fake GitHub API")
	}
	p.ResetCache()
	release()

	select {
	case got := <-res:
		if got.err != nil || got.tok != "tok-2" {
			t.Fatalf("tokenFor after reset = %q, %v; want the re-minted tok-2", got.tok, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tokenFor did not finish after reset")
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("GitHub token endpoint called %d times, want 2", got)
	}
	p.mu.Lock()
	cached, ok := p.cache[11]
	p.mu.Unlock()
	if !ok || cached.token != "tok-2" {
		t.Fatalf("cache = %+v, want the post-reset tok-2", cached)
	}
	if tok, err := p.tokenFor(11); err != nil || tok != "tok-2" {
		t.Fatalf("cached lookup = %q, %v", tok, err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("cache hit minted again: %d calls", got)
	}
}

// An uncached repository resolves through the targeted repository-installation
// lookup: no full RefreshRepos (which would list every installation and repo)
// runs on a token lookup.
func TestInstallationTokenForRepoUsesTargetedLookup(t *testing.T) {
	var listCalls, repoCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&listCalls, 1)
		http.Error(w, "full refresh must not run", http.StatusInternalServerError)
	})
	mux.HandleFunc("/repos/acme/web/installation", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&repoCalls, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          11,
			"account":     map[string]any{"login": "acme", "type": "Organization"},
			"target_type": "selected",
		})
	})
	mux.HandleFunc("/app/installations/11/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		tokenJSON(w, "tok-11")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	tok, ok := p.InstallationTokenForRepo("https://github.com/Acme/Web.git")
	if !ok || tok != "tok-11" {
		t.Fatalf("lookup = %q, %v; want tok-11", tok, ok)
	}
	if got := atomic.LoadInt32(&repoCalls); got != 1 {
		t.Fatalf("targeted lookup called %d times, want 1", got)
	}
	if got := atomic.LoadInt32(&listCalls); got != 0 {
		t.Fatalf("full RefreshRepos ran %d times, want 0", got)
	}
}

// A repo the App does not cover is negative-cached: repeated lookups inside
// the TTL do not hit GitHub again, and ResetCache clears the negative answer
// because a config change may bring new coverage.
func TestInstallationTokenForRepoNegativeCache(t *testing.T) {
	var repoCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/missing/installation", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&repoCalls, 1)
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	for i := 0; i < 2; i++ {
		if tok, ok := p.InstallationTokenForRepo("https://github.com/acme/missing"); ok || tok != "" {
			t.Fatalf("lookup %d = %q, %v; want no token", i, tok, ok)
		}
	}
	if got := atomic.LoadInt32(&repoCalls); got != 1 {
		t.Fatalf("negative cache miss: %d GitHub lookups, want 1", got)
	}
	p.ResetCache()
	if _, ok := p.InstallationTokenForRepo("https://github.com/acme/missing"); ok {
		t.Fatal("lookup after reset should still miss")
	}
	if got := atomic.LoadInt32(&repoCalls); got != 2 {
		t.Fatalf("reset did not clear the negative cache: %d lookups, want 2", got)
	}
}

// Repository add/remove webhooks change an installation's effective scope.
// InvalidateInstallation must drop that installation's token, clear negative
// answers, and bump gen so an in-flight mint under the old scope is discarded.
func TestInvalidateInstallation(t *testing.T) {
	p := newTokenTestProvider(t)
	p.mu.Lock()
	p.cache[11] = cachedToken{token: "old", expiresAt: time.Now().Add(time.Hour)}
	p.cache[22] = cachedToken{token: "other", expiresAt: time.Now().Add(time.Hour)}
	p.misses["acme/missing"] = time.Now().Add(time.Hour)
	p.gen = 7
	p.mu.Unlock()

	p.InvalidateInstallation(11)

	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.cache[11]; ok {
		t.Error("installation 11 token should have been dropped")
	}
	if _, ok := p.cache[22]; !ok {
		t.Error("unrelated installation 22 token must stay cached")
	}
	if len(p.misses) != 0 {
		t.Errorf("misses = %+v, want cleared", p.misses)
	}
	if p.gen != 8 {
		t.Errorf("gen = %d, want 8", p.gen)
	}
}

// A burst of uncovered repositories must never grow the negative cache past
// maxRepoMisses; the oldest entries are evicted to make room.
func TestNegativeCacheStaysBounded(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/fresh-miss/installation", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	overrideGitHubAPI(t, srv)

	p := newTokenTestProvider(t)
	p.mu.Lock()
	for i := 0; i < maxRepoMisses; i++ {
		p.misses[fmt.Sprintf("acme/miss-%d", i)] = time.Now().Add(time.Duration(i) * time.Second)
	}
	p.mu.Unlock()

	if tok, ok := p.InstallationTokenForRepo("https://github.com/acme/fresh-miss"); ok || tok != "" {
		t.Fatalf("lookup = %q, %v; want no token", tok, ok)
	}

	p.mu.Lock()
	n := len(p.misses)
	_, kept := p.misses["acme/fresh-miss"]
	p.mu.Unlock()
	if n > maxRepoMisses {
		t.Fatalf("negative cache grew to %d entries, cap is %d", n, maxRepoMisses)
	}
	if !kept {
		t.Error("the fresh miss must be recorded, not evicted with the old entries")
	}
}
