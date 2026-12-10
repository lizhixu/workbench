package githubapp

import (
	"net/http"
	"testing"
)

func seedInstallation(t *testing.T, store *Store, repos ...string) {
	t.Helper()
	list := make([]InstallationRepo, 0, len(repos))
	for _, name := range repos {
		list = append(list, InstallationRepo{FullName: name, DefaultBranch: "main"})
	}
	if err := store.UpsertInstallation(Installation{
		ID:           11,
		AccountLogin: "Acme",
		AccountType:  "Organization",
		TargetType:   "selected",
		Repos:        list,
	}); err != nil {
		t.Fatal(err)
	}
}

// installation_repositories "added" merges the event's repo metadata into the
// cache without waiting for a full RefreshRepos.
func TestWebhookInstallationReposAdded(t *testing.T) {
	store := webhookStore(t)
	seedInstallation(t, store, "acme/web")
	body := `{"action":"added","installation":{"id":11,"account":{"login":"Acme","type":"Organization"},"target_type":"selected"},` +
		`"repositories_added":[{"full_name":"Acme/API","private":true,"description":"api","default_branch":"develop","language":"Go","pushed_at":"2026-01-02T03:04:05Z"}]}`
	w := webhookRequest(t, store, nil, "installation_repositories", "d-ir-add", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	insts := store.Installations()
	if len(insts) != 1 || len(insts[0].Repos) != 2 {
		t.Fatalf("installations = %+v, want one with 2 repos", insts)
	}
	byName := make(map[string]InstallationRepo, len(insts[0].Repos))
	for _, r := range insts[0].Repos {
		byName[r.FullName] = r
	}
	api, ok := byName["acme/api"]
	if !ok {
		t.Fatalf("added repo missing, got %v", insts[0].Repos)
	}
	if !api.Private || api.Description != "api" || api.DefaultBranch != "develop" || api.Language != "Go" || api.PushedAt.IsZero() {
		t.Fatalf("added repo metadata lost: %+v", api)
	}
	if _, ok := byName["acme/web"]; !ok {
		t.Fatalf("existing repo dropped, got %v", insts[0].Repos)
	}
}

// installation_repositories "removed" drops only the listed repos (case
// insensitive), keeping the rest of the cache intact.
func TestWebhookInstallationReposRemoved(t *testing.T) {
	store := webhookStore(t)
	seedInstallation(t, store, "acme/web", "acme/api")
	body := `{"action":"removed","installation":{"id":11},` +
		`"repositories_removed":[{"full_name":"ACME/API"}]}`
	w := webhookRequest(t, store, nil, "installation_repositories", "d-ir-del", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	insts := store.Installations()
	if len(insts) != 1 || len(insts[0].Repos) != 1 || insts[0].Repos[0].FullName != "acme/web" {
		t.Fatalf("installations = %+v, want only acme/web", insts)
	}
}

// Removing the last repo must persist an empty list; UpsertInstallation would
// keep the stale list because it treats empty Repos as "no new information".
func TestWebhookInstallationReposRemovedLastLeavesEmpty(t *testing.T) {
	store := webhookStore(t)
	seedInstallation(t, store, "acme/web")
	body := `{"action":"removed","installation":{"id":11},"repositories_removed":[{"full_name":"acme/web"}]}`
	w := webhookRequest(t, store, nil, "installation_repositories", "d-ir-last", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	insts := store.Installations()
	if len(insts) != 1 {
		t.Fatalf("installations = %+v, want the record kept", insts)
	}
	if len(insts[0].Repos) != 0 {
		t.Fatalf("repos = %v, want empty after removing the last repo", insts[0].Repos)
	}
}

// A delta for an installation that was never synced locally still creates the
// record from the event's installation object.
func TestWebhookInstallationReposAddedCreatesRecord(t *testing.T) {
	store := webhookStore(t)
	body := `{"action":"added","installation":{"id":11,"account":{"login":"Acme","type":"Organization"},"target_type":"selected"},` +
		`"repositories_added":[{"full_name":"acme/web","default_branch":"main"}]}`
	w := webhookRequest(t, store, nil, "installation_repositories", "d-ir-new", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	insts := store.Installations()
	if len(insts) != 1 {
		t.Fatalf("installations = %+v, want one created from the event", insts)
	}
	if insts[0].ID != 11 || insts[0].AccountLogin != "Acme" || len(insts[0].Repos) != 1 || insts[0].Repos[0].FullName != "acme/web" {
		t.Fatalf("created installation = %+v", insts[0])
	}
}
