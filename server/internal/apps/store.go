package apps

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

const (
	appsFile          = "apps.json"
	deploymentsFile   = "app_deployments.jsonl"
	triggersFile      = "app_triggers.jsonl"
	maxDeployHistory  = 200 // per-application retained deployment records
	maxTriggerHistory = 30  // per-application retained push/CI trigger events
)

// Store persists application entities and their deployment history, following
// the same in-memory + atomic-file pattern as the other watchman stores
// (network, commands, ...). Deployment history is a JSONL append log, so a
// crash mid-write drops at most one record.
type Store struct {
	mu   sync.RWMutex
	dir  string
	log  *slog.Logger
	apps map[string]*Application
	// deployments per app_id, newest first (index 0).
	deployments map[string][]*Deployment
	// triggers per app_id, newest first (index 0).
	triggers map[string][]*TriggerEvent
}

// NewStore loads or initializes the application store under dataDir.
func NewStore(dataDir string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Store{
		dir:         dataDir,
		log:         log,
		apps:        make(map[string]*Application),
		deployments: make(map[string][]*Deployment),
		triggers:    make(map[string][]*TriggerEvent),
	}
	if err := s.loadApps(); err != nil {
		return nil, err
	}
	if err := s.loadDeployments(); err != nil {
		return nil, err
	}
	if err := s.loadTriggers(); err != nil {
		return nil, err
	}
	return s, nil
}

// Dir exposes the store's data directory so sibling stores (e.g. the volume
// backup archive metadata) share one layout under the same root.
func (s *Store) Dir() string { return s.dir }

func (s *Store) loadApps() error {
	b, err := os.ReadFile(filepath.Join(s.dir, appsFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", appsFile, err)
	}
	var list []*Application
	if err := json.Unmarshal(b, &list); err != nil {
		s.log.Warn("apps.json corrupted, starting empty", "err", err)
		return nil
	}
	for _, a := range list {
		// Records written before UpdatedAt existed have no stamp; backfill from
		// the newest known activity so the list column is never blank for
		// pre-existing apps.
		if a.UpdatedAt.IsZero() {
			a.UpdatedAt = a.CreatedAt
			if a.LastDeployAt.After(a.UpdatedAt) {
				a.UpdatedAt = a.LastDeployAt
			}
		}
		// Migrate the legacy single-domain proxy binding into the multi-domain
		// list. CertID stays empty — a "legacy entry" resolved deterministically
		// and frozen back on first use (see proxy.go resolveBindingCert). The
		// legacy field is cleared so it never round-trips into new saves.
		if a.Domain != "" {
			if len(a.ProxyDomains) == 0 {
				a.ProxyDomains = []DomainBinding{{
					Domain: strings.ToLower(strings.TrimSpace(a.Domain)),
				}}
			}
			a.Domain = ""
		}
		// Detect historical PAT-managed webhook flags once so the detail page
		// can remind the operator to clean up old GitHub repo webhooks.
		if a.WebhookAutoManaged || a.GitHubHookID > 0 {
			a.LegacyWebhookNotice = true
			a.WebhookAutoManaged = false
			a.GitHubHookID = 0
			a.WebhookError = ""
		}
		// Headscale 模板的自动健康检查地址曾指向 /key（需要 ?v= 的 Noise
		// 公钥端点，裸 GET 返回 400），每次部署都会卡满探测窗口后失败。
		// 模板本身已改为 /health，这里把既有记录一并修好。
		healLegacyHealthcheckURL(a)
		s.apps[a.ID] = a
	}
	return nil
}

func (s *Store) loadDeployments() error {
	b, err := os.ReadFile(filepath.Join(s.dir, deploymentsFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", deploymentsFile, err)
	}
	// JSONL: keep parsing past broken lines so one truncated record (crash
	// during append) cannot wipe the whole history.
	for _, line := range splitLines(b) {
		if len(line) == 0 {
			continue
		}
		var d Deployment
		if err := json.Unmarshal(line, &d); err != nil {
			s.log.Warn("skipping malformed deployment record", "err", err)
			continue
		}
		s.deployments[d.AppID] = append(s.deployments[d.AppID], &d)
	}
	for id := range s.deployments {
		list := s.deployments[id]
		sort.SliceStable(list, func(i, j int) bool { return list[i].StartedAt.After(list[j].StartedAt) })
		if len(list) > maxDeployHistory {
			s.deployments[id] = list[:maxDeployHistory]
		}
	}
	return nil
}

func (s *Store) saveAppsLocked() error {
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	list := make([]*Application, 0, len(s.apps))
	for _, a := range s.apps {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, fmt.Sprintf("%s.tmp.%d", appsFile, time.Now().UnixNano()))
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, appsFile))
}

// appendDeploymentLocked appends one JSONL record and prunes the in-memory
// window. On-disk pruning is best effort (rewrite the file); the tail can
// grow a bit until then, which is acceptable for a small-team deploy log.
func (s *Store) appendDeploymentLocked(d *Deployment) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, deploymentsFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	list := append(s.deployments[d.AppID], d)
	sort.SliceStable(list, func(i, j int) bool { return list[i].StartedAt.After(list[j].StartedAt) })
	if len(list) > maxDeployHistory {
		list = list[:maxDeployHistory]
	}
	s.deployments[d.AppID] = list
	return nil
}

// ListApps returns all applications ordered by creation time.
// cloneApplication deep-copies an application so callers (deploy goroutines,
// the auto-healer, HTTP handlers) never share maps/slices with the live
// store object. This matters because the deploy engine mutates EnvVars
// in place (ResolveTemplate) while other goroutines marshal the same
// object — a shallow copy would risk "concurrent map iteration and map
// write" crashes.
func cloneApplication(a *Application) *Application {
	if a == nil {
		return nil
	}
	cp := *a
	if a.EnvVars != nil {
		cp.EnvVars = make(map[string]string, len(a.EnvVars))
		for k, v := range a.EnvVars {
			cp.EnvVars[k] = v
		}
	}
	if a.TemplateParams != nil {
		cp.TemplateParams = make(map[string]string, len(a.TemplateParams))
		for k, v := range a.TemplateParams {
			cp.TemplateParams[k] = v
		}
	}
	if a.Ports != nil {
		cp.Ports = append([]PortMapping(nil), a.Ports...)
	}
	if a.Volumes != nil {
		cp.Volumes = append([]string(nil), a.Volumes...)
	}
	if a.WatchPaths != nil {
		cp.WatchPaths = append([]string(nil), a.WatchPaths...)
	}
	if a.ProxyDomains != nil {
		cp.ProxyDomains = append([]DomainBinding(nil), a.ProxyDomains...)
	}
	if a.ProxyWebSocket != nil {
		v := *a.ProxyWebSocket
		cp.ProxyWebSocket = &v
	}
	if a.ProxyPending != nil {
		pp := *a.ProxyPending
		pp.Domains = append([]DomainBinding(nil), a.ProxyPending.Domains...)
		if a.ProxyPending.WebSocket != nil {
			v := *a.ProxyPending.WebSocket
			pp.WebSocket = &v
		}
		cp.ProxyPending = &pp
	}
	return &cp
}

func (s *Store) ListApps() []*Application {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := make([]*Application, 0, len(s.apps))
	for _, a := range s.apps {
		list = append(list, cloneApplication(a))
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
	return list
}

// GetApp returns a deep-ish copy of one application.
func (s *Store) GetApp(id string) (*Application, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.apps[id]
	if !ok {
		return nil, false
	}
	return cloneApplication(a), true
}

// FindByContainer resolves a panel-managed container name back to its
// application: the recorded container name (including the rolling
// -next-<dep> / -prev variants) or the derived watchman-app-<id> /
// watchman-fwd-<id> names.
func (s *Store) FindByContainer(name string) (*Application, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	base := strings.TrimSuffix(name, "-prev")
	if i := strings.Index(base, "-next-"); i > 0 {
		base = base[:i]
	} else {
		base = strings.TrimSuffix(base, "-next")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.apps {
		if a.ContainerName != "" && (a.ContainerName == name || a.ContainerName == base) {
			return cloneApplication(a), true
		}
		if base == "watchman-app-"+a.ID || base == "watchman-fwd-"+a.ID {
			return cloneApplication(a), true
		}
	}
	return nil, false
}

// PutApp inserts or replaces one application and persists the snapshot.
func (s *Store) PutApp(a *Application) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = a.CreatedAt
	}
	s.apps[a.ID] = a
	return s.saveAppsLocked()
}

// UpdateApp mutates one application under the write lock and persists.
// Every persisted mutation advances UpdatedAt here — the single write point,
// so config edits, deploy results, proxy binds and relay syncs all surface in
// the list's 最近更新 column without each call site remembering to stamp it.
// The mutation is transactional: a failed save leaves both the in-memory
// record and the on-disk snapshot at their previous values.
func (s *Store) UpdateApp(id string, mutate func(*Application) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.apps[id]
	if !ok {
		return fmt.Errorf("app %s not found", id)
	}
	candidate := cloneApplication(a)
	if err := mutate(candidate); err != nil {
		return err
	}
	candidate.UpdatedAt = nextUpdatedAt(a.UpdatedAt, time.Now())
	s.apps[id] = candidate
	if err := s.saveAppsLocked(); err != nil {
		s.apps[id] = a
		return err
	}
	return nil
}

// nextUpdatedAt keeps the timestamp monotonic: a clock that steps backwards
// (NTP correction) must not make a fresh edit look older than the record it
// replaced.
func nextUpdatedAt(prev, now time.Time) time.Time {
	if now.After(prev) {
		return now
	}
	return prev
}

// DeleteApp removes one application (its deployment history is kept for audit).
func (s *Store) DeleteApp(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.apps[id]; !ok {
		return fmt.Errorf("app %s not found", id)
	}
	delete(s.apps, id)
	return s.saveAppsLocked()
}

// FindAppByWebhookToken resolves the application bound to a webhook token.
func (s *Store) FindAppByWebhookToken(token string) (*Application, bool) {
	if token == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.apps {
		if a.WebhookToken == token {
			return cloneApplication(a), true
		}
	}
	return nil, false
}

// AddDeployment appends a deployment record (callers hold no lock).
func (s *Store) AddDeployment(d *Deployment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendDeploymentLocked(d)
}

// UpdateDeployment mutates one deployment record by id.
func (s *Store) UpdateDeployment(appID, depID string, mutate func(*Deployment)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.deployments[appID] {
		if d.ID == depID {
			mutate(d)
			return s.rewriteDeploymentsLocked()
		}
	}
	return fmt.Errorf("deployment %s not found", depID)
}

// rewriteDeploymentsLocked rewrites the JSONL tail after a record mutation.
func (s *Store) rewriteDeploymentsLocked() error {
	var all []*Deployment
	ids := make([]string, 0, len(s.deployments))
	for id := range s.deployments {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		all = append(all, s.deployments[id]...)
	}
	var buf []byte
	for _, d := range all {
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		buf = append(buf, b...)
		buf = append(buf, '\n')
	}
	tmp := filepath.Join(s.dir, fmt.Sprintf("%s.tmp.%d", deploymentsFile, time.Now().UnixNano()))
	if err := os.WriteFile(tmp, buf, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, deploymentsFile))
}

// ListDeployments returns deployment history for one app, newest first.
// offset/pageSize implement server-side pagination; total is the unpaged
// count (AGENTS.md 8.2).
func (s *Store) ListDeployments(appID string, offset, pageSize int) ([]*Deployment, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := s.deployments[appID]
	total := len(list)
	if offset >= total {
		return nil, total
	}
	end := total
	if pageSize > 0 && offset+pageSize < total {
		end = offset + pageSize
	}
	out := make([]*Deployment, 0, end-offset)
	for _, d := range list[offset:end] {
		cp := *d
		out = append(out, &cp)
	}
	return out, total
}

// GetDeployment returns one deployment record.
func (s *Store) GetDeployment(appID, depID string) (*Deployment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.deployments[appID] {
		if d.ID == depID {
			cp := *d
			return &cp, true
		}
	}
	return nil, false
}

// ListSuccessfulDeployments returns the successful history (newest first)
// used to resolve rollback targets.
func (s *Store) ListSuccessfulDeployments(appID string) []*Deployment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*Deployment
	for _, d := range s.deployments[appID] {
		if d.Status == DeploySuccess {
			cp := *d
			out = append(out, &cp)
		}
	}
	return out
}

func (s *Store) loadTriggers() error {
	b, err := os.ReadFile(filepath.Join(s.dir, triggersFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", triggersFile, err)
	}
	for _, line := range splitLines(b) {
		if len(line) == 0 {
			continue
		}
		var ev TriggerEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			s.log.Warn("skipping malformed trigger record", "err", err)
			continue
		}
		s.triggers[ev.AppID] = append(s.triggers[ev.AppID], &ev)
	}
	for id := range s.triggers {
		list := s.triggers[id]
		sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
		if len(list) > maxTriggerHistory {
			s.triggers[id] = list[:maxTriggerHistory]
		}
	}
	return nil
}

// AddTriggerEvent records one incoming webhook / GitHub App push evaluation
// and retains at most maxTriggerHistory entries per application.
func (s *Store) AddTriggerEvent(ev *TriggerEvent) error {
	if ev == nil || ev.AppID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *ev
	if cp.ID == "" {
		cp.ID = "trg_" + randomToken(8)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now()
	}
	list := append([]*TriggerEvent{&cp}, s.triggers[cp.AppID]...)
	sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	trimmed := len(list) > maxTriggerHistory
	if trimmed {
		list = list[:maxTriggerHistory]
	}
	s.triggers[cp.AppID] = list

	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	if trimmed {
		return s.rewriteTriggersLocked()
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, triggersFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (s *Store) rewriteTriggersLocked() error {
	ids := make([]string, 0, len(s.triggers))
	for id := range s.triggers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var buf []byte
	for _, id := range ids {
		for _, ev := range s.triggers[id] {
			b, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			buf = append(buf, b...)
			buf = append(buf, '\n')
		}
	}
	tmp := filepath.Join(s.dir, fmt.Sprintf("%s.tmp.%d", triggersFile, time.Now().UnixNano()))
	if err := os.WriteFile(tmp, buf, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, triggersFile))
}

// ListTriggerEvents returns up to maxTriggerHistory recent push/CI events for
// an application, newest first.
func (s *Store) ListTriggerEvents(appID string) []*TriggerEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src := s.triggers[appID]
	out := make([]*TriggerEvent, 0, len(src))
	for _, ev := range src {
		cp := *ev
		out = append(out, &cp)
	}
	return out
}
