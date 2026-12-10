package githubapp

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

type fakePushTrigger struct {
	calls   []*PushEvent
	results []TriggerResult
}

func (f *fakePushTrigger) TriggerPush(ev *PushEvent) []TriggerResult {
	f.calls = append(f.calls, ev)
	return f.results
}

func webhookRequest(t *testing.T, store *Store, trigger PushTrigger, event, delivery, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/github-app/webhook", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hmacHex("secret", []byte(body)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	c.Request = req
	h := NewHandlers(store, NewClient(), nil, nil, trigger)
	h.webhook(c)
	return w
}

func webhookStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetConfig(&Config{AppID: 1, Slug: "test", PrivateKeyPEM: testPrivateKey(t), WebhookSecret: "secret"}); err != nil {
		t.Fatal(err)
	}
	return store
}

// Tag pushes must not be mistaken for a branch push of the same name.
func TestWebhookPushSkipsTags(t *testing.T) {
	trigger := &fakePushTrigger{}
	body := `{"ref":"refs/tags/main","repository":{"full_name":"Acme/Web"},"installation":{"id":11}}`
	w := webhookRequest(t, webhookStore(t), trigger, "push", "d-tag", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "not a branch push") {
		t.Fatalf("tag push should be skipped, got: %s", w.Body.String())
	}
	if len(trigger.calls) != 0 {
		t.Fatalf("trigger must not run for tag pushes, got %v", trigger.calls)
	}
}

func TestWebhookPushTriggersBranch(t *testing.T) {
	trigger := &fakePushTrigger{results: []TriggerResult{{AppID: "a1", DeploymentID: "dep-1"}}}
	body := `{"ref":"refs/heads/main","repository":{"full_name":"Acme/Web"},"installation":{"id":11}}`
	w := webhookRequest(t, webhookStore(t), trigger, "push", "d-branch", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(trigger.calls) != 1 || trigger.calls[0].RepoFullName != "acme/web" || trigger.calls[0].Branch() != "main" {
		t.Fatalf("trigger should run once for acme/web main, got %v", trigger.calls)
	}
	if !strings.Contains(w.Body.String(), "dep-1") {
		t.Fatalf("response should carry the deployment id, got: %s", w.Body.String())
	}
}

func TestWebhookRejectsBadSignature(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	body := `{"ref":"refs/heads/main","repository":{"full_name":"Acme/Web"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/github-app/webhook", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", "d-bad")
	c.Request = req
	h := NewHandlers(webhookStore(t), NewClient(), nil, nil, &fakePushTrigger{})
	h.webhook(c)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", w.Code, w.Body.String())
	}
}

// webhookRequestWith sends a signed delivery through an existing handler so
// repeated deliveries share the same de-duplication state.
func webhookRequestWith(t *testing.T, h *Handlers, event, delivery, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/github-app/webhook", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hmacHex("secret", []byte(body)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	c.Request = req
	h.webhook(c)
	return w
}

const branchPushBody = `{"ref":"refs/heads/main","repository":{"full_name":"Acme/Web"},"installation":{"id":11}}`

// A delivery that failed with 5xx must be processed again on redelivery.
func TestWebhookRedeliveryAfter5xx(t *testing.T) {
	h := NewHandlers(webhookStore(t), NewClient(), nil, nil, nil)
	w := webhookRequestWith(t, h, "push", "d-retry", branchPushBody)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 without trigger, got %d: %s", w.Code, w.Body.String())
	}
	trigger := &fakePushTrigger{results: []TriggerResult{{AppID: "a1", DeploymentID: "dep-r"}}}
	h.trigger = trigger
	w = webhookRequestWith(t, h, "push", "d-retry", branchPushBody)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("redelivery after 5xx should be processed, got %d: %s", w.Code, w.Body.String())
	}
	if len(trigger.calls) != 1 {
		t.Fatalf("trigger should run once on redelivery, got %d calls", len(trigger.calls))
	}
}

// A successfully handled delivery must not deploy twice.
func TestWebhookDuplicateAfterSuccess(t *testing.T) {
	trigger := &fakePushTrigger{results: []TriggerResult{{AppID: "a1", DeploymentID: "dep-d"}}}
	h := NewHandlers(webhookStore(t), NewClient(), nil, nil, trigger)
	if w := webhookRequestWith(t, h, "push", "d-dup", branchPushBody); w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	w := webhookRequestWith(t, h, "push", "d-dup", branchPushBody)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("second delivery should be a duplicate, got %d: %s", w.Code, w.Body.String())
	}
	if len(trigger.calls) != 1 {
		t.Fatalf("trigger should run exactly once, got %d calls", len(trigger.calls))
	}
}

// A copy of an in-flight delivery is rejected with 409.
func TestWebhookInFlightConflict(t *testing.T) {
	trigger := &fakePushTrigger{}
	h := NewHandlers(webhookStore(t), NewClient(), nil, nil, trigger)
	h.mu.Lock()
	h.delivered["d-busy"] = deliveryState{at: time.Now()}
	h.mu.Unlock()
	w := webhookRequestWith(t, h, "push", "d-busy", branchPushBody)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for in-flight delivery, got %d: %s", w.Code, w.Body.String())
	}
	if len(trigger.calls) != 0 {
		t.Fatalf("trigger must not run for in-flight copy, got %d calls", len(trigger.calls))
	}
}

// An installation_repositories add or remove changes which token/repo scope
// the provider may serve. Both actions must invalidate that installation's
// cached token and any negative repository answers.
func TestInstallationRepositoriesWebhookInvalidatesProvider(t *testing.T) {
	for _, action := range []string{"added", "removed"} {
		t.Run(action, func(t *testing.T) {
			store := webhookStore(t)
			seedInstallationRepos(t, store,
				InstallationRepo{FullName: "acme/web", Private: true},
				InstallationRepo{FullName: "acme/old", Private: true},
			)
			p := NewTokenProvider(store, NewClient())
			p.mu.Lock()
			p.cache[11] = cachedToken{token: "old", expiresAt: time.Now().Add(time.Hour)}
			p.misses["acme/missing"] = time.Now().Add(time.Hour)
			p.gen = 3
			p.mu.Unlock()

			h := NewHandlers(store, NewClient(), p, nil, nil)
			var body string
			if action == "added" {
				body = `{"action":"added","installation":{"id":11},` +
					`"repositories_added":[{"full_name":"acme/new","private":true}]}`
			} else {
				body = `{"action":"removed","installation":{"id":11},` +
					`"repositories_removed":[{"full_name":"acme/old","private":true}]}`
			}
			w := webhookRequestWith(t, h, "installation_repositories", "d-provider-"+action, body)
			if w.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
			}

			p.mu.Lock()
			_, cached := p.cache[11]
			misses := len(p.misses)
			gen := p.gen
			p.mu.Unlock()
			if cached {
				t.Error("installation token was not invalidated")
			}
			if misses != 0 {
				t.Errorf("misses = %d, want cleared", misses)
			}
			if gen != 4 {
				t.Errorf("gen = %d, want 4", gen)
			}
		})
	}
}
