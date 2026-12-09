package auth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

func TestTruncateLoginName(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"plain", "admin", "admin"},
		{"trim", "  bob \t\n", "bob"},
		{"empty", "   ", ""},
		{"exact 64", strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{"ascii 65", strings.Repeat("a", 65), strings.Repeat("a", 64)},
		{"multibyte 70", strings.Repeat("中", 70), strings.Repeat("中", 64)},
		{"mixed", " " + strings.Repeat("é", 63) + "xyz", strings.Repeat("é", 63) + "x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateLoginName(tc.in)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("result is not valid UTF-8: %q", got)
			}
			if n := utf8.RuneCountInString(got); n > 64 {
				t.Fatalf("rune count %d > 64", n)
			}
		})
	}
}

func TestLoginNameHash(t *testing.T) {
	h := LoginNameHash("admin")
	if len(h) != 16 {
		t.Fatalf("hash length = %d, want 16 hex chars", len(h))
	}
	for _, v := range []string{"Admin", "ADMIN", " admin ", "admin"} {
		if got := LoginNameHash(v); got != h {
			t.Errorf("LoginNameHash(%q) = %s, want %s", v, got, h)
		}
	}
	if LoginNameHash("bob") == h {
		t.Fatal("different names collide")
	}
	long := strings.Repeat("x", 10000)
	if got := LoginNameHash(long); len(got) != 16 || got != LoginNameHash(long) {
		t.Fatalf("long input hash unstable or wrong size: %q", got)
	}
}

// TestLoginBruteForceFiresExactlyOnce: 7 failures in one window fire the
// callback once (at the 5th); the 6th and 7th must not re-trigger.
func TestLoginBruteForceFiresExactlyOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st, err := NewStore(t.TempDir(), "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	var calls atomic.Int32
	var gotAttempts atomic.Int32
	var gotName atomic.Value
	h := NewHandlers(st).OnLoginBruteForce(func(username, clientIP string, attempts int) {
		calls.Add(1)
		gotAttempts.Store(int32(attempts))
		gotName.Store(username)
	})
	r := gin.New()
	r.POST("/login", h.Login)

	for i := 0; i < 7; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"username":"  Mallory  ","password":"wrong"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.20:5555"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d", i+1, w.Code)
		}
	}

	deadline := time.Now().Add(time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let any stray extra callbacks land
	if n := calls.Load(); n != 1 {
		t.Fatalf("callback fired %d times, want exactly 1", n)
	}
	if a := gotAttempts.Load(); a != loginFailThreshold {
		t.Fatalf("attempts = %d, want %d", a, loginFailThreshold)
	}
	if name, _ := gotName.Load().(string); name != "Mallory" {
		t.Fatalf("username = %q, want trimmed %q", name, "Mallory")
	}
}
