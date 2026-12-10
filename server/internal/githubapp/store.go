package githubapp

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const storeFileName = "github_app.json"

// InstallationRepo holds the metadata fetched from GitHub for one repository
// inside an App installation. UnmarshalJSON accepts both historical bare
// "owner/repo" strings and structured objects so older github_app.json files
// continue loading without migration errors.
type InstallationRepo struct {
	FullName      string    `json:"full_name"`
	Private       bool      `json:"private,omitempty"`
	Description   string    `json:"description,omitempty"`
	DefaultBranch string    `json:"default_branch,omitempty"`
	Language      string    `json:"language,omitempty"`
	PushedAt      time.Time `json:"pushed_at,omitempty"`
}

func (r *InstallationRepo) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err == nil {
		r.FullName = strings.ToLower(strings.TrimSpace(raw))
		return nil
	}
	type alias InstallationRepo
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	a.FullName = strings.ToLower(strings.TrimSpace(a.FullName))
	*r = InstallationRepo(a)
	return nil
}

// Installation is one account (personal or organization) the GitHub App is
// installed on. Repos lists the installation's repositories as of
// the last sync; it is a matching cache, not an authorization source — the
// actual push routing only needs the repo name, and git fetch re-resolves
// the installation token through the GitHub API.
type Installation struct {
	ID           int64              `json:"id"`
	AccountLogin string             `json:"account_login"`
	AccountType  string             `json:"account_type"` // User | Organization
	TargetType   string             `json:"target_type"`  // all | selected
	Permissions  map[string]string  `json:"permissions,omitempty"`
	Repos        []InstallationRepo `json:"repos,omitempty"`
	Suspended    bool               `json:"suspended,omitempty"`
	UpdatedAt    time.Time          `json:"updated_at"`
}

func clonePerms(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneRepos(src []InstallationRepo) []InstallationRepo {
	if src == nil {
		return nil
	}
	return append([]InstallationRepo(nil), src...)
}

func cloneInstallation(inst Installation) Installation {
	inst.Permissions = clonePerms(inst.Permissions)
	inst.Repos = cloneRepos(inst.Repos)
	return inst
}

func cloneInstallations(src []Installation) []Installation {
	if src == nil {
		return nil
	}
	out := make([]Installation, len(src))
	for i, inst := range src {
		out[i] = cloneInstallation(inst)
	}
	return out
}

// DegradedRepo is a private repository that lost GitHub App coverage when the
// installation was uninstalled or the repository was removed from it. Only
// private repositories are recorded: public ones still clone anonymously, so
// prompting about them would be noise. Applications whose repo_url matches an
// entry show a reinstall/credential prompt, and the entry disappears as soon
// as a sync or installation_repositories event reports coverage again.
type DegradedRepo struct {
	FullName  string    `json:"full_name"`
	Reason    string    `json:"reason"` // installation_removed | repository_removed
	RemovedAt time.Time `json:"removed_at"`
}

const (
	DegradeReasonInstallationRemoved = "installation_removed"
	DegradeReasonRepositoryRemoved   = "repository_removed"
)

// Config is the GitHub App identity. PrivateKeyPEM and WebhookSecret are
// secrets: they are persisted (0600, same precedent as git_provider.json)
// but never leave the server through any API response.
type Config struct {
	AppID         int64     `json:"app_id"`
	Slug          string    `json:"slug"`
	PrivateKeyPEM string    `json:"private_key_pem"`
	WebhookSecret string    `json:"webhook_secret"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type fileState struct {
	Config        *Config        `json:"config,omitempty"`
	Installations []Installation `json:"installations,omitempty"`
	DegradedRepos []DegradedRepo `json:"degraded_repos,omitempty"`
}

// Store persists the GitHub App configuration and installation cache under
// the server data dir. It deliberately does NOT use the user-facing Vault:
// the App private key is a system secret, and putting it in the Vault would
// surface it in the Vault UI. The gitprovider precedent (git_provider.json,
// 0600, API never echoes the token) is the matching convention.
type Store struct {
	mu            sync.RWMutex
	dir           string
	log           *slog.Logger
	config        *Config
	installations []Installation
	degraded      []DegradedRepo
}

func NewStore(dataDir string, log *slog.Logger) (*Store, error) {
	s := &Store{dir: dataDir, log: log}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) filePath() string {
	return filepath.Join(s.dir, storeFileName)
}

func (s *Store) load() error {
	b, err := os.ReadFile(s.filePath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", storeFileName, err)
	}
	var state fileState
	if err := json.Unmarshal(b, &state); err != nil {
		s.log.Warn("github_app.json corrupted, starting empty", "err", err)
		return nil
	}
	s.config = state.Config
	s.installations = state.Installations
	s.degraded = state.DegradedRepos
	return nil
}

func (s *Store) saveLocked() error {
	return s.saveStateLocked(fileState{Config: s.config, Installations: s.installations, DegradedRepos: s.degraded})
}

func (s *Store) saveStateLocked(state fileState) error {
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, fmt.Sprintf("%s.tmp.%d", storeFileName, time.Now().UnixNano()))
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, s.filePath())
}

// commitLocked persists the candidate snapshot first and only then swaps it
// into memory. A failed write leaves the live records exactly as they were,
// so a webhook 5xx can be redelivered without a half-applied cache.
func (s *Store) commitLocked(installations []Installation, degraded []DegradedRepo) error {
	if err := s.saveStateLocked(fileState{Config: s.config, Installations: installations, DegradedRepos: degraded}); err != nil {
		return err
	}
	s.installations = installations
	s.degraded = degraded
	return nil
}

// Configured reports whether a GitHub App has been set up.
func (s *Store) Configured() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.config != nil && s.config.AppID > 0
}

// GetConfig returns a copy of the stored App identity, if any.
func (s *Store) GetConfig() (*Config, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.config == nil {
		return nil, false
	}
	cp := *s.config
	return &cp, true
}

// SetConfig stores (or replaces) the App identity.
func (s *Store) SetConfig(cfg *Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.config != nil {
		cfg.CreatedAt = s.config.CreatedAt
	}
	if cfg.CreatedAt.IsZero() {
		cfg.CreatedAt = now
	}
	cfg.UpdatedAt = now
	s.config = cfg
	return s.saveLocked()
}

// Clear removes the App identity and all installation records.
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config = nil
	s.installations = nil
	s.degraded = nil
	return s.saveLocked()
}

// Installations returns a copy of the cached installation list.
func (s *Store) Installations() []Installation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Installation, len(s.installations))
	for i, inst := range s.installations {
		out[i] = cloneInstallation(inst)
	}
	return out
}

// SetInstallations replaces the cached installation list. A full sync is
// authoritative about current coverage, so degradation entries whose repo is
// covered again (the App was reinstalled or the repo re-added) are dropped.
func (s *Store) SetInstallations(list []Installation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installations = list
	s.pruneCoveredDegradedLocked()
	return s.saveLocked()
}

// UpdateInstallationPermissions updates the cached permission map for an
// existing installation without dropping its repositories.
func (s *Store) UpdateInstallationPermissions(id int64, perms map[string]string) error {
	if len(perms) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.installations {
		if s.installations[i].ID == id {
			s.installations[i].Permissions = clonePerms(perms)
			s.installations[i].UpdatedAt = time.Now()
			return s.saveLocked()
		}
	}
	return nil
}

// UpsertInstallation inserts or replaces one installation record.
func (s *Store) UpsertInstallation(inst Installation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst.UpdatedAt = time.Now()
	inst.Permissions = clonePerms(inst.Permissions)
	for i := range s.installations {
		if s.installations[i].ID == inst.ID {
			if len(inst.Repos) == 0 {
				inst.Repos = s.installations[i].Repos
			}
			if len(inst.Permissions) == 0 {
				inst.Permissions = clonePerms(s.installations[i].Permissions)
			}
			s.installations[i] = inst
			return s.saveLocked()
		}
	}
	s.installations = append(s.installations, inst)
	return s.saveLocked()
}

// PatchInstallationRepos applies one installation_repositories webhook delta
// to the cached repo list: added repos are merged (replacing an existing entry
// with the same name), removed names are dropped. When the installation is not
// cached yet it is created from base first, so a missed "created" event cannot
// swallow the delta. Removal is allowed to produce an empty list, unlike
// UpsertInstallation which treats an empty list as "no new information".
func (s *Store) PatchInstallationRepos(base Installation, add []InstallationRepo, remove []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	installations := cloneInstallations(s.installations)
	degraded := append([]DegradedRepo(nil), s.degraded...)
	idx := -1
	for i := range installations {
		if installations[i].ID == base.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		base.Repos = nil
		base.Permissions = clonePerms(base.Permissions)
		base.UpdatedAt = time.Now()
		installations = append(installations, base)
		idx = len(installations) - 1
	}
	repos := installations[idx].Repos
	for _, r := range add {
		name := strings.ToLower(strings.TrimSpace(r.FullName))
		if name == "" {
			continue
		}
		r.FullName = name
		replaced := false
		for i := range repos {
			if strings.EqualFold(repos[i].FullName, name) {
				repos[i] = r
				replaced = true
				break
			}
		}
		if !replaced {
			repos = append(repos, r)
		}
		// A repository re-added to the installation regains coverage: drop
		// the degradation prompt recorded when it was removed.
		degraded = clearDegraded(degraded, name)
	}
	if len(remove) > 0 {
		drop := make(map[string]struct{}, len(remove))
		for _, name := range remove {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				drop[name] = struct{}{}
			}
		}
		kept := make([]InstallationRepo, 0, len(repos))
		for _, r := range repos {
			if _, gone := drop[strings.ToLower(r.FullName)]; !gone {
				kept = append(kept, r)
			}
		}
		repos = kept
	}
	installations[idx].Repos = repos
	installations[idx].UpdatedAt = time.Now()
	return s.commitLocked(installations, degraded)
}

// RemoveInstallationAndMarkDegraded drops one installation record and records
// its private repositories as degraded in the same persisted update, so an
// uninstall either lands completely (record gone, related-app prompt visible)
// or not at all — a 5xx then lets GitHub redeliver the event.
func (s *Store) RemoveInstallationAndMarkDegraded(id int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	installations := cloneInstallations(s.installations)
	degraded := append([]DegradedRepo(nil), s.degraded...)
	idx := -1
	for i := range installations {
		if installations[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	removed := installations[idx]
	installations = append(installations[:idx], installations[idx+1:]...)
	degraded, _ = markDegraded(installations, degraded, removed.Repos, reason)
	return s.commitLocked(installations, degraded)
}

// RemoveInstallation drops one installation record.
func (s *Store) RemoveInstallation(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]Installation, 0, len(s.installations))
	for _, inst := range s.installations {
		if inst.ID != id {
			kept = append(kept, inst)
		}
	}
	s.installations = kept
	return s.saveLocked()
}

// MarkReposDegraded records private repositories that were removed from an
// installation (installation_repositories "removed"): the affected
// applications lose their App credential and push auto-deploy until coverage
// returns. Repos still covered by another installation are skipped, and
// nothing is written when there is nothing to record.
func (s *Store) MarkReposDegraded(repos []InstallationRepo, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	installations := cloneInstallations(s.installations)
	degraded, changed := markDegraded(installations, append([]DegradedRepo(nil), s.degraded...), repos, reason)
	if !changed {
		return nil
	}
	return s.commitLocked(installations, degraded)
}

// RemoveInstallationReposAndMarkDegraded atomically drops repository names
// from one installation and records the degraded ones in the same persisted
// update. The webhook handler uses this instead of a patch followed by a
// separate mark, which could leave a repo removed from coverage but never
// surfaced as degraded when the second write failed.
func (s *Store) RemoveInstallationReposAndMarkDegraded(instID int64, removed []string, degradedNames []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	installations := cloneInstallations(s.installations)
	degraded := append([]DegradedRepo(nil), s.degraded...)
	changed := false
	if len(removed) > 0 {
		drop := make(map[string]struct{}, len(removed))
		for _, name := range removed {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				drop[name] = struct{}{}
			}
		}
		for i := range installations {
			if installations[i].ID != instID {
				continue
			}
			repos := installations[i].Repos
			kept := make([]InstallationRepo, 0, len(repos))
			for _, r := range repos {
				if _, gone := drop[strings.ToLower(r.FullName)]; !gone {
					kept = append(kept, r)
				}
			}
			installations[i].Repos = kept
			installations[i].UpdatedAt = time.Now()
			changed = true
			break
		}
	}
	for _, name := range degradedNames {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || coveredIn(installations, name) {
			continue
		}
		entry := DegradedRepo{FullName: name, Reason: DegradeReasonRepositoryRemoved, RemovedAt: time.Now()}
		replaced := false
		for i := range degraded {
			if strings.EqualFold(degraded[i].FullName, name) {
				degraded[i] = entry
				replaced = true
				changed = true
				break
			}
		}
		if !replaced {
			degraded = append(degraded, entry)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.commitLocked(installations, degraded)
}

// DegradedRepos returns a copy of the degradation list, sorted by name so the
// API response is stable.
func (s *Store) DegradedRepos() []DegradedRepo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]DegradedRepo, len(s.degraded))
	copy(out, s.degraded)
	sort.Slice(out, func(i, j int) bool { return out[i].FullName < out[j].FullName })
	return out
}

// coveredLocked reports whether an active installation's cached repo list
// still covers the repository.
func (s *Store) coveredLocked(name string) bool {
	return coveredIn(s.installations, name)
}

func coveredIn(installations []Installation, name string) bool {
	for _, inst := range installations {
		if inst.Suspended {
			continue
		}
		for _, r := range inst.Repos {
			if strings.EqualFold(r.FullName, name) {
				return true
			}
		}
	}
	return false
}

// markDegraded upserts degradation entries for private repos that are no
// longer covered. It mutates only the caller-supplied candidate list and
// returns whether that list changed.
func markDegraded(installations []Installation, entries []DegradedRepo, repos []InstallationRepo, reason string) ([]DegradedRepo, bool) {
	changed := false
	for _, r := range repos {
		name := strings.ToLower(strings.TrimSpace(r.FullName))
		if name == "" || !r.Private || coveredIn(installations, name) {
			continue
		}
		entry := DegradedRepo{FullName: name, Reason: reason, RemovedAt: time.Now()}
		replaced := false
		for i := range entries {
			if strings.EqualFold(entries[i].FullName, name) {
				entries[i] = entry
				replaced = true
				changed = true
				break
			}
		}
		if !replaced {
			entries = append(entries, entry)
			changed = true
		}
	}
	return entries, changed
}

// clearDegraded drops the entry for one repository from a candidate list.
func clearDegraded(entries []DegradedRepo, name string) []DegradedRepo {
	kept := make([]DegradedRepo, 0, len(entries))
	for _, d := range entries {
		if !strings.EqualFold(d.FullName, name) {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// pruneCoveredDegradedLocked drops entries whose repo is covered again.
func (s *Store) pruneCoveredDegradedLocked() {
	if len(s.degraded) == 0 {
		return
	}
	kept := make([]DegradedRepo, 0, len(s.degraded))
	for _, d := range s.degraded {
		if !s.coveredLocked(d.FullName) {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		s.degraded = nil
		return
	}
	s.degraded = kept
}

// FindInstallationForRepo returns the installation whose cached repo list
// contains the normalized "owner/repo" name.
func (s *Store) FindInstallationForRepo(normalizedRepo string) (Installation, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, inst := range s.installations {
		if inst.Suspended {
			continue
		}
		for _, r := range inst.Repos {
			if strings.EqualFold(r.FullName, normalizedRepo) {
				return cloneInstallation(inst), true
			}
		}
	}
	return Installation{}, false
}
