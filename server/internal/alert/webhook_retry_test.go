package alert

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebhookRetryable(t *testing.T) {
	cases := []struct {
		status int
		want   bool
	}{
		{0, true},
		{500, true},
		{502, true},
		{503, true},
		{429, true},
		{400, false},
		{401, false},
		{403, false},
		{404, false},
		{200, false},
		{204, false},
	}
	for _, tc := range cases {
		if got := webhookRetryable(tc.status); got != tc.want {
			t.Errorf("webhookRetryable(%d) = %v, want %v", tc.status, got, tc.want)
		}
	}
}

// TestDeliverWebhookAttempts drives deliverWebhook against a scripted server
// and counts attempts. Backoff is shrunk to 1ms so the suite stays fast.
func TestDeliverWebhookAttempts(t *testing.T) {
	cases := []struct {
		name     string
		statuses []int // per-attempt status; last one repeats
		body     string
		path     string
		want     int32
	}{
		{"2xx first try", []int{200}, "", "/", 1},
		{"5xx then success", []int{500, 502, 200}, "", "/", 3},
		{"429 then success", []int{429, 200}, "", "/", 2},
		{"4xx not retried", []int{400}, "", "/", 1},
		{"403 not retried", []int{403}, "", "/", 1},
		{"5xx capped at 1+3", []int{503}, "", "/", 1 + webhookMaxRetries},
		// The query makes DetectPlatform treat the target as DingTalk, so a
		// 200 with errcode != 0 is a final platform error.
		{"platform errcode not retried", []int{200}, `{"errcode":310000,"errmsg":"sign not match"}`, "/robot/send?h=dingtalk.com", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1)) - 1
				if n >= len(tc.statuses) {
					n = len(tc.statuses) - 1
				}
				w.WriteHeader(tc.statuses[n])
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			mon := NewMonitor(newTestStore(t), &mockProvider{}, nil, nil, slog.Default())
			mon.whBackoff = time.Millisecond
			mon.whAttemptT = 2 * time.Second
			job := webhookJob{
				cfg: WebhookConfig{Enabled: true, URL: srv.URL + tc.path},
				ev:  &Event{RuleName: "retry-test", Severity: SeverityWarning, FiredAt: time.Now()},
			}
			start := time.Now()
			mon.deliverWebhook(job)
			if got := calls.Load(); got != tc.want {
				t.Fatalf("attempts = %d, want %d", got, tc.want)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("delivery took %v; backoff injection not effective", d)
			}
		})
	}
}
