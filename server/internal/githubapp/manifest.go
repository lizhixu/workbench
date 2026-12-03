package githubapp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// ActionsRequiredPermissions lists the repository permission keys (each
// needing "write") required by a GitHub App installation token to push
// workflow files and Actions repository secrets via the REST API.
var ActionsRequiredPermissions = []string{"contents", "workflows", "secrets"}

// BuildManifest renders the GitHub App manifest for the create flow. The
// manifest is submitted by the browser (form POST) to GitHub, which creates
// the App and redirects back with a one-hour code for the exchange step.
// Permissions cover git fetch / repo inspect (contents, metadata) plus
// one-click GitHub Actions CI setup (contents:write, workflows:write,
// secrets:write). Push events only; PR/checks permissions remain out of scope.
//
// The CSRF state is embedded in redirect_url's query string, NOT in the
// submit URL: GitHub does not promise to carry arbitrary query parameters
// from the manifest submit URL through to the redirect, but it does append
// the code to redirect_url preserving its existing query string. The panel
// callback reads github_app_state back and matches it against the state
// issued with the manifest.
func BuildManifest(panelURL, appName, state string) map[string]any {
	redirect := strings.TrimRight(panelURL, "/") + "/settings?s=git"
	if state != "" {
		redirect += "&github_app_state=" + state
	}
	return map[string]any{
		"name": appName,
		"url":  panelURL,
		"hook_attributes": map[string]any{
			"url":    strings.TrimRight(panelURL, "/") + "/api/v1/github-app/webhook",
			"active": true,
		},
		"redirect_url": redirect,
		"public":       true,
		"default_permissions": map[string]string{
			"contents":  "write",
			"metadata":  "read",
			"workflows": "write",
			"secrets":   "write",
		},
		"default_events": []string{"push"},
	}
}

// MissingActionsPermissions returns the subset of ActionsRequiredPermissions
// that do not currently have "write" access in perms.
func MissingActionsPermissions(perms map[string]string) []string {
	return MissingActionsPermissionsFor(perms, true, true)
}

// MissingActionsPermissionsFor returns missing write permissions for the
// requested Actions setup operations.
func MissingActionsPermissionsFor(perms map[string]string, needWorkflow, needSecrets bool) []string {
	var missing []string
	if needWorkflow {
		if perms["contents"] != "write" {
			missing = append(missing, "contents")
		}
		if perms["workflows"] != "write" {
			missing = append(missing, "workflows")
		}
	}
	if needSecrets && perms["secrets"] != "write" {
		missing = append(missing, "secrets")
	}
	return missing
}

// AppPermissionsURL returns the GitHub web URL where the App owner can upgrade
// the App's repository permissions.
func AppPermissionsURL(slug string) string {
	s := strings.TrimSpace(slug)
	if s == "" {
		return "https://github.com/settings/apps"
	}
	return "https://github.com/settings/apps/" + url.PathEscape(s) + "/permissions"
}

// InstallationSettingsURL returns the GitHub web URL for managing one App
// installation (repository scope & approving pending permission updates).
func InstallationSettingsURL(inst Installation) string {
	if inst.ID <= 0 {
		return ""
	}
	if inst.AccountType == "Organization" && inst.AccountLogin != "" {
		return fmt.Sprintf("https://github.com/organizations/%s/settings/installations/%d", url.PathEscape(inst.AccountLogin), inst.ID)
	}
	return fmt.Sprintf("https://github.com/settings/installations/%d", inst.ID)
}

// DefaultAppName generates a name for the manifest flow when the operator
// leaves the field empty. GitHub App names are unique across all of GitHub
// (not just the current account), so a random suffix is what makes the
// generated value usable without a round-trip to check availability; the
// manifest form still shows it as an editable value before submission.
func DefaultAppName() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "watchman-" + hex.EncodeToString(b), nil
}

// ManifestSubmitURL returns the GitHub page the manifest form posts to.
// Personal account apps and organization apps have different paths.
func ManifestSubmitURL(target, org string) string {
	if target == "organization" && org != "" {
		return "https://github.com/organizations/" + org + "/settings/apps/new"
	}
	return "https://github.com/settings/apps/new"
}

// VerifySignature checks the X-Hub-Signature-256 header against the raw
// request body using the App's webhook secret. GitHub signs every delivery
// with this secret; a mismatch means the request did not come from GitHub.
func VerifySignature(secret string, body []byte, sigHeader string) bool {
	if secret == "" || sigHeader == "" {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(sigHeader, prefix) {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(sigHeader, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), want)
}

// PushEvent is the subset of a GitHub push delivery the panel acts on.
type PushEvent struct {
	DeliveryID     string
	Ref            string
	RepoFullName   string
	InstallationID int64
	CommitSHA      string
	Actor          string
	// ChangedPaths lists the repo-relative files touched by the push
	// (added/removed/modified across its commits). ChangedPathsKnown is
	// false when the delivery carried no file lists — a provider that
	// omits them, or a push whose commits array GitHub truncated at its
	// 20-commit cap — and the caller must then deploy as before instead
	// of judging the push by an incomplete list.
	ChangedPaths      []string
	ChangedPathsKnown bool
}

// Branch returns the pushed branch name ("refs/heads/main" -> "main").
func (e *PushEvent) Branch() string {
	return branchFromRef(e.Ref)
}

func branchFromRef(ref string) string {
	ref = strings.TrimSpace(ref)
	for _, prefix := range []string{"refs/heads/", "refs/tags/", "refs/"} {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

// ParsePushEvent extracts the push routing fields from a delivery body.
func ParsePushEvent(body []byte) (*PushEvent, error) {
	var payload struct {
		Ref        string `json:"ref"`
		After      string `json:"after"`
		HeadCommit *struct {
			ID string `json:"id"`
		} `json:"head_commit"`
		Pusher *struct {
			Name string `json:"name"`
		} `json:"pusher"`
		Sender *struct {
			Login string `json:"login"`
		} `json:"sender"`
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation *struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Repository == nil || payload.Repository.FullName == "" {
		return nil, fmt.Errorf("push 事件缺少仓库信息")
	}
	commit := strings.TrimSpace(payload.After)
	if payload.HeadCommit != nil && payload.HeadCommit.ID != "" {
		commit = payload.HeadCommit.ID
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	actor := ""
	if payload.Pusher != nil && payload.Pusher.Name != "" {
		actor = payload.Pusher.Name
	} else if payload.Sender != nil && payload.Sender.Login != "" {
		actor = payload.Sender.Login
	}
	ev := &PushEvent{
		Ref:          payload.Ref,
		RepoFullName: strings.ToLower(payload.Repository.FullName),
		CommitSHA:    commit,
		Actor:        actor,
	}
	if payload.Installation != nil {
		ev.InstallationID = payload.Installation.ID
	}
	ev.ChangedPaths, ev.ChangedPathsKnown = ExtractChangedPaths(body)
	return ev, nil
}

// maxPushCommitsInPayload is GitHub's documented cap on the commits array
// of a push delivery: larger pushes arrive with the list truncated, so a
// full-looking array of this size cannot prove which files changed.
const maxPushCommitsInPayload = 20

// ExtractChangedPaths collects the repo-relative files touched by a push
// delivery from its commits' added/removed/modified lists. known is false
// when the payload carried no file lists (the commits key is absent, the
// commits carry no added/removed/modified keys — e.g. GitLab-style
// payloads — or the array hit GitHub's truncation cap); the caller must
// then deploy as before instead of skipping on an incomplete list. A
// present-but-empty commits array is a positive statement that nothing
// changed, so it reports known with no paths.
func ExtractChangedPaths(body []byte) (paths []string, known bool) {
	var payload struct {
		Commits *[]struct {
			Added    *[]string `json:"added"`
			Removed  *[]string `json:"removed"`
			Modified *[]string `json:"modified"`
		} `json:"commits"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Commits == nil {
		return nil, false
	}
	commits := *payload.Commits
	if len(commits) >= maxPushCommitsInPayload {
		return nil, false
	}
	if len(commits) == 0 {
		return nil, true
	}
	seen := map[string]bool{}
	for _, c := range commits {
		for _, list := range []*[]string{c.Added, c.Removed, c.Modified} {
			if list == nil {
				continue
			}
			known = true
			for _, p := range *list {
				p = strings.TrimSpace(p)
				if p == "" || seen[p] {
					continue
				}
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	return paths, known
}

// NormalizeRepoURL reduces any GitHub remote form to a lowercase
// "owner/repo" name: https/ssh/git URLs, with or without a .git suffix,
// or a bare "owner/repo" string. Anything else yields "".
func NormalizeRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "github.com"); idx >= 0 {
		rest := s[idx+len("github.com"):]
		rest = strings.TrimLeft(rest, "/:")
		return strings.ToLower(rest)
	}
	if strings.Count(s, "/") == 1 && !strings.ContainsAny(s, " :@") {
		return strings.ToLower(s)
	}
	return ""
}
