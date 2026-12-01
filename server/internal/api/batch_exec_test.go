package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"watchman/server/internal/auth"
)

// batchExecRequest posts a raw body to the batch endpoint as the given user.
func batchExecRequest(t *testing.T, r http.Handler, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/hosts/batch-exec", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestBatchExecDedupesHostIDs pins the dedupe contract: a repeated or
// whitespace-padded host id used to spin until the batch deadline (each host
// could only answer once) and emitted duplicate table row keys. Now it
// collapses to one row per host, in the caller's pick order.
func TestBatchExecDedupesHostIDs(t *testing.T) {
	r, authStore, _ := newTestRouter(t)
	admin := tokenFor(t, authStore, "qa_batch_admin", auth.RoleAdmin)

	body := `{"host_ids":[" h1 ","h2","h1","","h2 "],"command":"echo ok","timeout_sec":2}`
	w := batchExecRequest(t, r, admin, body)
	if w.Code != http.StatusOK {
		t.Fatalf("batch-exec = %d %s, want 200", w.Code, w.Body.String())
	}
	var resp struct {
		Results []struct {
			HostID string `json:"host_id"`
			Error  string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	// No agent is registered in this fixture, so each host answers "agent
	// offline" immediately instead of burning the batch window.
	if len(resp.Results) != 2 {
		t.Fatalf("results = %d rows (%v), want 2 after dedupe", len(resp.Results), resp.Results)
	}
	if got := []string{resp.Results[0].HostID, resp.Results[1].HostID}; got[0] != "h1" || got[1] != "h2" {
		t.Errorf("host order = %v, want [h1 h2] in pick order", got)
	}
	for _, row := range resp.Results {
		if row.Error != "agent offline" {
			t.Errorf("%s: error = %q, want %q", row.HostID, row.Error, "agent offline")
		}
	}
}

// An empty (or all-blank) host list must be rejected rather than answered with
// an empty result table that reads like a successful no-op.
func TestBatchExecRejectsEmptyHostIDs(t *testing.T) {
	r, authStore, _ := newTestRouter(t)
	admin := tokenFor(t, authStore, "qa_batch_empty", auth.RoleAdmin)

	for _, body := range []string{
		`{"host_ids":[],"command":"echo ok"}`,
		`{"host_ids":["","  "],"command":"echo ok"}`,
	} {
		w := batchExecRequest(t, r, admin, body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %s: code = %d %s, want 400", body, w.Code, w.Body.String())
		}
	}
}