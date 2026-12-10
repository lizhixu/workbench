package githubapp

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func newStoreAt(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewStore(dir, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

// breakPersistence points the store at a regular file, so MkdirAll/WriteFile
// for the next snapshot fails. In-memory records must stay untouched.
func breakPersistence(t *testing.T, store *Store) {
	t.Helper()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	store.dir = blocker
}

func TestInstallationsReturnRepoCopies(t *testing.T) {
	store, _ := newStoreAt(t)
	seedInstallationRepos(t, store,
		InstallationRepo{FullName: "acme/web", Private: true},
		InstallationRepo{FullName: "acme/api", Private: true},
	)

	got := store.Installations()
	got[0].Repos[0].FullName = "changed/web"
	got[0].Repos = append(got[0].Repos, InstallationRepo{FullName: "changed/extra"})

	again := store.Installations()
	if len(again[0].Repos) != 2 || again[0].Repos[0].FullName != "acme/web" {
		t.Fatalf("Installations exposed the live repo slice: %+v", again[0].Repos)
	}

	found, ok := store.FindInstallationForRepo("acme/web")
	if !ok {
		t.Fatal("installation not found")
	}
	found.Repos[0].FullName = "changed/web"
	foundAgain, ok := store.FindInstallationForRepo("acme/web")
	if !ok || foundAgain.Repos[0].FullName != "acme/web" {
		t.Fatalf("FindInstallationForRepo exposed the live repo slice: %+v", foundAgain.Repos)
	}
}

func TestInstallationMutationsRollbackWhenPersistFails(t *testing.T) {
	t.Run("patch repos", func(t *testing.T) {
		store, _ := newStoreAt(t)
		seedInstallationRepos(t, store,
			InstallationRepo{FullName: "acme/web", Private: true},
			InstallationRepo{FullName: "acme/api", Private: true},
		)
		breakPersistence(t, store)
		err := store.PatchInstallationRepos(Installation{ID: 11},
			[]InstallationRepo{{FullName: "acme/new"}}, []string{"acme/web"})
		if err == nil {
			t.Fatal("expected the failed snapshot write to be reported")
		}
		insts := store.Installations()
		if len(insts) != 1 || len(insts[0].Repos) != 2 || insts[0].Repos[0].FullName != "acme/web" {
			t.Fatalf("failed patch leaked into memory: %+v", insts)
		}
		if got := store.DegradedRepos(); len(got) != 0 {
			t.Fatalf("failed patch changed degraded state: %+v", got)
		}
	})

	t.Run("remove installation", func(t *testing.T) {
		store, _ := newStoreAt(t)
		seedInstallationRepos(t, store, InstallationRepo{FullName: "acme/web", Private: true})
		breakPersistence(t, store)
		if err := store.RemoveInstallationAndMarkDegraded(11, DegradeReasonInstallationRemoved); err == nil {
			t.Fatal("expected the failed snapshot write to be reported")
		}
		if insts := store.Installations(); len(insts) != 1 || insts[0].ID != 11 {
			t.Fatalf("failed removal leaked into memory: %+v", insts)
		}
		if got := store.DegradedRepos(); len(got) != 0 {
			t.Fatalf("failed removal changed degraded state: %+v", got)
		}
	})

	t.Run("mark degraded", func(t *testing.T) {
		store, _ := newStoreAt(t)
		seedInstallationRepos(t, store, InstallationRepo{FullName: "acme/api", Private: true})
		breakPersistence(t, store)
		err := store.MarkReposDegraded([]InstallationRepo{{FullName: "acme/web", Private: true}},
			DegradeReasonRepositoryRemoved)
		if err == nil {
			t.Fatal("expected the failed snapshot write to be reported")
		}
		if got := store.DegradedRepos(); len(got) != 0 {
			t.Fatalf("failed mark leaked into memory: %+v", got)
		}
	})

	t.Run("remove repos and mark degraded", func(t *testing.T) {
		store, _ := newStoreAt(t)
		seedInstallationRepos(t, store,
			InstallationRepo{FullName: "acme/web", Private: true},
			InstallationRepo{FullName: "acme/api", Private: true},
		)
		breakPersistence(t, store)
		err := store.RemoveInstallationReposAndMarkDegraded(11, []string{"acme/web"}, []string{"acme/web"})
		if err == nil {
			t.Fatal("expected the failed snapshot write to be reported")
		}
		insts := store.Installations()
		if len(insts) != 1 || len(insts[0].Repos) != 2 {
			t.Fatalf("failed atomic update leaked into memory: %+v", insts)
		}
		if got := store.DegradedRepos(); len(got) != 0 {
			t.Fatalf("failed atomic update changed degraded state: %+v", got)
		}
	})
}

func TestRemoveInstallationReposAndMarkDegradedPersists(t *testing.T) {
	store, dir := newStoreAt(t)
	if err := store.SetInstallations([]Installation{
		{ID: 11, AccountLogin: "acme", Repos: []InstallationRepo{
			{FullName: "acme/web", Private: true},
			{FullName: "acme/api", Private: true},
			{FullName: "acme/public", Private: false},
		}},
		{ID: 22, AccountLogin: "acme", Repos: []InstallationRepo{{FullName: "acme/api", Private: true}}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveInstallationReposAndMarkDegraded(11,
		[]string{"acme/web", "acme/api"}, []string{"acme/web", "acme/api"}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStore(dir, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]Installation{}
	for _, inst := range reloaded.Installations() {
		byID[inst.ID] = inst
	}
	if got := byID[11].Repos; len(got) != 1 || got[0].FullName != "acme/public" {
		t.Fatalf("reloaded installation 11 repos = %+v, want only acme/public", got)
	}
	byRepo := degradedByRepo(reloaded)
	if len(byRepo) != 1 {
		t.Fatalf("degraded = %+v, want only acme/web (api is still covered by 22)", byRepo)
	}
	if d := byRepo["acme/web"]; d.Reason != DegradeReasonRepositoryRemoved {
		t.Fatalf("degraded reason = %q, want %q", d.Reason, DegradeReasonRepositoryRemoved)
	}
}
