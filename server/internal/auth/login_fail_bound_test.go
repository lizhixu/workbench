package auth

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func waitCalls(t *testing.T, calls *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != want {
		t.Fatalf("brute-force callbacks = %d, want %d", got, want)
	}
}

// A sustained attack must alert once per cooldown window, not on every failure
// past the threshold.
func TestLoginBruteForceCooldownRecurring(t *testing.T) {
	var calls atomic.Int32
	h := NewHandlers(nil).OnLoginBruteForce(func(username, clientIP string, attempts int) {
		calls.Add(1)
	})

	for i := 0; i < 5; i++ {
		h.recordLoginFailure("bob", "198.51.100.7")
	}
	waitCalls(t, &calls, 1)

	// Further failures within the cooldown window must not re-fire.
	for i := 0; i < 5; i++ {
		h.recordLoginFailure("bob", "198.51.100.7")
	}
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("sustained attack fired %d times within cooldown, want 1", got)
	}

	// Once the cooldown has elapsed the next failure re-alerts.
	key := loginFailKey("bob", "198.51.100.7")
	h.failMu.Lock()
	h.loginFails[key].lastNotified = time.Now().Add(-loginFailCooldown - time.Second)
	h.failMu.Unlock()
	h.recordLoginFailure("bob", "198.51.100.7")
	waitCalls(t, &calls, 2)
}

// The loginFails map is bounded: a flood of unique username/IP keys cannot grow
// it without limit.
func TestLoginFailsMapBounded(t *testing.T) {
	h := NewHandlers(nil).OnLoginBruteForce(func(string, string, int) {})

	for i := 0; i < maxLoginFailKeys+50; i++ {
		h.recordLoginFailure(fmt.Sprintf("user%d", i), fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	h.failMu.Lock()
	n := len(h.loginFails)
	h.failMu.Unlock()
	if n > maxLoginFailKeys {
		t.Fatalf("loginFails grew to %d, cap is %d", n, maxLoginFailKeys)
	}
}

// The per-key timestamp slice is capped so a single hot key stays bounded.
func TestLoginFailStampsBounded(t *testing.T) {
	h := NewHandlers(nil).OnLoginBruteForce(func(string, string, int) {})
	for i := 0; i < maxLoginFailStamps+40; i++ {
		h.recordLoginFailure("hot", "203.0.113.9")
	}
	key := loginFailKey("hot", "203.0.113.9")
	h.failMu.Lock()
	n := len(h.loginFails[key].stamps)
	h.failMu.Unlock()
	if n > maxLoginFailStamps {
		t.Fatalf("per-key stamps grew to %d, cap is %d", n, maxLoginFailStamps)
	}
}
