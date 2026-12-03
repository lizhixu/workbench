package githubapp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResp(status int, v any) *http.Response {
	b, _ := json.Marshal(v)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(b))),
	}
}

func TestSetupActions_FullCreateAndUpdate(t *testing.T) {
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub[:])

	existingWorkflowSHA := ""
	existingSecret := map[string]bool{"WATCHMAN_WEBHOOK_TOKEN": true}
	writtenSecrets := map[string]string{}
	var committedContent, committedBranch, committedSHA string

	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodPost && path == "/app/installations/11/access_tokens":
			return jsonResp(http.StatusCreated, map[string]any{
				"token":      "ghs_fresh",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				"permissions": map[string]string{
					"contents":  "write",
					"metadata":  "read",
					"workflows": "write",
					"secrets":   "write",
				},
			}), nil
		case r.Method == http.MethodGet && path == "/repos/acme/web/contents/.github/workflows/watchman-deploy.yml":
			if existingWorkflowSHA == "" {
				return jsonResp(http.StatusNotFound, map[string]string{"message": "Not Found"}), nil
			}
			return jsonResp(http.StatusOK, map[string]string{"sha": existingWorkflowSHA}), nil
		case r.Method == http.MethodGet && path == "/repos/acme/web/actions/secrets/public-key":
			return jsonResp(http.StatusOK, map[string]string{"key_id": "kid_1", "key": pubB64}), nil
		case r.Method == http.MethodPut && strings.HasPrefix(path, "/repos/acme/web/actions/secrets/"):
			name := strings.TrimPrefix(path, "/repos/acme/web/actions/secrets/")
			var body struct {
				EncryptedValue string `json:"encrypted_value"`
				KeyID          string `json:"key_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rawEnc, _ := base64.StdEncoding.DecodeString(body.EncryptedValue)
			plain, ok := box.OpenAnonymous(nil, rawEnc, pub, priv)
			if !ok {
				t.Fatalf("failed to decrypt secret %s", name)
			}
			writtenSecrets[name] = string(plain)
			if existingSecret[name] {
				return jsonResp(http.StatusNoContent, nil), nil
			}
			return jsonResp(http.StatusCreated, nil), nil
		case r.Method == http.MethodPut && path == "/repos/acme/web/contents/.github/workflows/watchman-deploy.yml":
			var body struct {
				Message string `json:"message"`
				Content string `json:"content"`
				Branch  string `json:"branch"`
				SHA     string `json:"sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			raw, _ := base64.StdEncoding.DecodeString(body.Content)
			committedContent = string(raw)
			committedBranch = body.Branch
			committedSHA = body.SHA
			return jsonResp(http.StatusCreated, map[string]any{
				"content": map[string]string{"html_url": "https://github.com/acme/web/blob/" + body.Branch + "/.github/workflows/watchman-deploy.yml"},
				"commit":  map[string]string{"html_url": "https://github.com/acme/web/commit/abc123"},
			}), nil
		default:
			t.Fatalf("unexpected GitHub request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	})}

	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetConfig(&Config{AppID: 1, Slug: "watchman-ci", PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "s"})
	_ = store.SetInstallations([]Installation{{
		ID:           11,
		AccountLogin: "acme",
		AccountType:  "Organization",
		Repos:        []InstallationRepo{{FullName: "acme/web", DefaultBranch: "master"}},
	}})

	svc := NewActionsSetupService(store, NewClientWithHTTP(hc), nil)
	res, err := svc.SetupActions(context.Background(), ActionsSetupRequest{
		RepoFullName:  "https://github.com/acme/web",
		WriteSecrets:  true,
		WriteWorkflow: true,
		Secrets: map[string]string{
			"WATCHMAN_WEBHOOK_URL":   "https://panel.example.com/api/v1/apps/webhook/_",
			"WATCHMAN_WEBHOOK_TOKEN": "tok_xyz",
		},
		BuildWorkflow: func(br string) string {
			return "on:\n  push:\n    branches: [" + br + "]\n"
		},
	})
	if err != nil {
		t.Fatalf("SetupActions failed: %v", err)
	}
	if res.Branch != "master" || res.WorkflowAction != "created" || committedBranch != "master" {
		t.Fatalf("unexpected result: %+v, committedBranch=%q", res, committedBranch)
	}
	if !strings.Contains(committedContent, "branches: [master]") {
		t.Fatalf("workflow content did not use resolved default branch: %q", committedContent)
	}
	if writtenSecrets["WATCHMAN_WEBHOOK_TOKEN"] != "tok_xyz" || writtenSecrets["WATCHMAN_WEBHOOK_URL"] != "https://panel.example.com/api/v1/apps/webhook/_" {
		t.Fatalf("secrets mismatch: %+v", writtenSecrets)
	}
	if len(res.Secrets) != 2 || res.Secrets[0].Name != "WATCHMAN_WEBHOOK_TOKEN" || res.Secrets[0].Status != "updated" ||
		res.Secrets[1].Name != "WATCHMAN_WEBHOOK_URL" || res.Secrets[1].Status != "created" {
		t.Fatalf("secret statuses = %+v", res.Secrets)
	}

	// Second run: existing workflow without Overwrite returns 409 before touching secrets.
	existingWorkflowSHA = "sha_old_1"
	writtenSecrets = map[string]string{}
	_, err = svc.SetupActions(context.Background(), ActionsSetupRequest{
		RepoFullName:  "acme/web",
		WriteSecrets:  true,
		WriteWorkflow: true,
		Overwrite:     false,
		Secrets:       map[string]string{"WATCHMAN_WEBHOOK_TOKEN": "tok_2"},
		BuildWorkflow: func(br string) string { return "yaml" },
	})
	var setupErr *ActionsSetupError
	if !errors.As(err, &setupErr) || setupErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 conflict when file exists without Overwrite, got %v", err)
	}
	if len(writtenSecrets) != 0 {
		t.Fatalf("secrets must not be written when workflow pre-check fails with 409")
	}

	// Third run with Overwrite=true updates using existingSHA.
	res2, err := svc.SetupActions(context.Background(), ActionsSetupRequest{
		RepoFullName:    "acme/web",
		Branch:          "main",
		WriteSecrets:    false,
		WriteWorkflow:   true,
		Overwrite:       true,
		WorkflowContent: "updated-yaml",
	})
	if err != nil {
		t.Fatalf("overwrite update failed: %v", err)
	}
	if res2.WorkflowAction != "updated" || committedSHA != "sha_old_1" || committedContent != "updated-yaml" {
		t.Fatalf("unexpected overwrite result: %+v, sha=%q", res2, committedSHA)
	}
}

func TestSetupActions_MissingPermissionsGuidance(t *testing.T) {
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/app/installations/11/access_tokens" {
			return jsonResp(http.StatusCreated, map[string]any{
				"token":      "ghs_readonly",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
				"permissions": map[string]string{
					"contents": "read",
					"metadata": "read",
				},
			}), nil
		}
		t.Fatalf("should not call repo write APIs when token already lacks permissions: %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}

	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetConfig(&Config{AppID: 1, Slug: "watchman-old", PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "s"})
	_ = store.SetInstallations([]Installation{{
		ID:           11,
		AccountLogin: "acme",
		AccountType:  "Organization",
		Repos:        []InstallationRepo{{FullName: "acme/web"}},
	}})

	svc := NewActionsSetupService(store, NewClientWithHTTP(hc), nil)
	_, err = svc.SetupActions(context.Background(), ActionsSetupRequest{
		RepoFullName:    "acme/web",
		WriteSecrets:    true,
		WriteWorkflow:   true,
		Secrets:         map[string]string{"WATCHMAN_WEBHOOK_TOKEN": "t"},
		WorkflowContent: "yaml",
	})
	var setupErr *ActionsSetupError
	if !errors.As(err, &setupErr) {
		t.Fatalf("expected *ActionsSetupError, got %v", err)
	}
	if setupErr.StatusCode != http.StatusForbidden || !setupErr.NeedsPermissionUpgrade {
		t.Fatalf("expected 403 NeedsPermissionUpgrade, got %+v", setupErr)
	}
	if strings.Join(setupErr.MissingPermissions, ",") != "contents,workflows,secrets" {
		t.Fatalf("MissingPermissions = %v", setupErr.MissingPermissions)
	}
	if setupErr.SettingsURL != "https://github.com/settings/apps/watchman-old/permissions" {
		t.Fatalf("SettingsURL = %q", setupErr.SettingsURL)
	}
	if setupErr.InstallSettingsURL != "https://github.com/organizations/acme/settings/installations/11" {
		t.Fatalf("InstallSettingsURL = %q", setupErr.InstallSettingsURL)
	}
}
