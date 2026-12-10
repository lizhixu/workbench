package githubapp

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"watchman/server/internal/settings"
)

func seedInstallationRepos(t *testing.T, store *Store, repos ...InstallationRepo) {
	t.Helper()
	if err := store.UpsertInstallation(Installation{
		ID:           11,
		AccountLogin: "Acme",
		AccountType:  "Organization",
		TargetType:   "selected",
		Repos:        repos,
	}); err != nil {
		t.Fatal(err)
	}
}

func degradedByRepo(store *Store) map[string]DegradedRepo {
	out := map[string]DegradedRepo{}
	for _, d := range store.DegradedRepos() {
		out[d.FullName] = d
	}
	return out
}

// Uninstalling the App leaves related private apps without a credential and
// without push auto-deploy: the event must record those repos in the same
// update that drops the installation. Public repos are skipped — they still
// clone anonymously.
func TestInstallationDeletedMarksPrivateReposDegraded(t *testing.T) {
	store := webhookStore(t)
	seedInstallationRepos(t, store,
		InstallationRepo{FullName: "acme/web", Private: true},
		InstallationRepo{FullName: "acme/public", Private: false},
		InstallationRepo{FullName: "acme/api", Private: true},
	)
	body := `{"action":"deleted","installation":{"id":11,"account":{"login":"Acme","type":"Organization"}}}`
	w := webhookRequest(t, store, nil, "installation", "d-del", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if insts := store.Installations(); len(insts) != 0 {
		t.Fatalf("installation record should be gone, got %+v", insts)
	}
	byRepo := degradedByRepo(store)
	if len(byRepo) != 2 {
		t.Fatalf("degraded = %+v, want the two private repos", byRepo)
	}
	for _, name := range []string{"acme/web", "acme/api"} {
		d, ok := byRepo[name]
		if !ok || d.Reason != DegradeReasonInstallationRemoved || d.RemovedAt.IsZero() {
			t.Fatalf("degraded[%s] = %+v, want reason %s", name, d, DegradeReasonInstallationRemoved)
		}
	}
	if _, ok := byRepo["acme/public"]; ok {
		t.Fatalf("public repo must not be recorded as degraded: %+v", byRepo)
	}
}

// Removing one private repo from an installation keeps the rest covered and
// records only the removed repo.
func TestInstallationReposRemovedMarksPrivateDegraded(t *testing.T) {
	store := webhookStore(t)
	seedInstallationRepos(t, store,
		InstallationRepo{FullName: "acme/web", Private: true},
		InstallationRepo{FullName: "acme/api", Private: true},
	)
	body := `{"action":"removed","installation":{"id":11},` +
		`"repositories_removed":[{"full_name":"Acme/Web","private":true}]}`
	w := webhookRequest(t, store, nil, "installation_repositories", "d-rm", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	insts := store.Installations()
	if len(insts) != 1 || len(insts[0].Repos) != 1 || insts[0].Repos[0].FullName != "acme/api" {
		t.Fatalf("repos = %+v, want only acme/api", insts)
	}
	byRepo := degradedByRepo(store)
	if len(byRepo) != 1 {
		t.Fatalf("degraded = %+v, want only acme/web", byRepo)
	}
	if d := byRepo["acme/web"]; d.Reason != DegradeReasonRepositoryRemoved {
		t.Fatalf("degraded reason = %q, want %q", d.Reason, DegradeReasonRepositoryRemoved)
	}
}

// Re-adding the repo (or a full sync covering it again) clears the prompt.
func TestDegradedReposClearedWhenCoverageReturns(t *testing.T) {
	store := webhookStore(t)
	seedInstallationRepos(t, store, InstallationRepo{FullName: "acme/web", Private: true})
	del := `{"action":"removed","installation":{"id":11},` +
		`"repositories_removed":[{"full_name":"acme/web","private":true}]}`
	if w := webhookRequest(t, store, nil, "installation_repositories", "d-clear-rm", del); w.Code != http.StatusOK {
		t.Fatalf("remove event failed: %d %s", w.Code, w.Body.String())
	}
	if len(store.DegradedRepos()) != 1 {
		t.Fatalf("degraded should be recorded before the repo returns")
	}

	add := `{"action":"added","installation":{"id":11},` +
		`"repositories_added":[{"full_name":"acme/web","private":true,"default_branch":"main"}]}`
	if w := webhookRequest(t, store, nil, "installation_repositories", "d-clear-add", add); w.Code != http.StatusOK {
		t.Fatalf("add event failed: %d %s", w.Code, w.Body.String())
	}
	if got := store.DegradedRepos(); len(got) != 0 {
		t.Fatalf("degraded = %+v, want cleared after the repo is re-added", got)
	}
}

// A full sync (manual "同步安装", new installation webhook) is authoritative:
// entries whose repo is covered again are dropped, including when the
// installation was recreated with a different ID.
func TestSetInstallationsPrunesCoveredDegraded(t *testing.T) {
	store := webhookStore(t)
	seedInstallationRepos(t, store, InstallationRepo{FullName: "acme/web", Private: true})
	body := `{"action":"deleted","installation":{"id":11}}`
	if w := webhookRequest(t, store, nil, "installation", "d-prune", body); w.Code != http.StatusOK {
		t.Fatalf("delete event failed: %d %s", w.Code, w.Body.String())
	}
	if len(store.DegradedRepos()) != 1 {
		t.Fatalf("degraded should be recorded before the sync")
	}
	if err := store.SetInstallations([]Installation{{
		ID:           99,
		AccountLogin: "Acme",
		Repos:        []InstallationRepo{{FullName: "acme/web", Private: true}},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := store.DegradedRepos(); len(got) != 0 {
		t.Fatalf("degraded = %+v, want pruned once the repo is covered again", got)
	}
}

// The status endpoint carries degraded_repos so the affected application page
// and the settings page can prompt for a reinstall.
func TestStatusIncludesDegradedRepos(t *testing.T) {
	store := webhookStore(t)
	seedInstallationRepos(t, store, InstallationRepo{FullName: "acme/web", Private: true})
	body := `{"action":"deleted","installation":{"id":11}}`
	if w := webhookRequest(t, store, nil, "installation", "d-status", body); w.Code != http.StatusOK {
		t.Fatalf("delete event failed: %d %s", w.Code, w.Body.String())
	}

	settingsStore, err := settings.NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/github-app/status", nil)
	NewHandlers(store, NewClient(), nil, settingsStore, nil).status(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	resp := w.Body.String()
	if len(store.DegradedRepos()) != 1 || !containsAll(resp, `"degraded_repos"`, `"acme/web"`, DegradeReasonInstallationRemoved) {
		t.Fatalf("status must expose the degraded repo, got: %s", resp)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
