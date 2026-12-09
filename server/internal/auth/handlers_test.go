package auth

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestLoginBruteForceCallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st, err := NewStore(t.TempDir(), "test-secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	var calls atomic.Int32
	done := make(chan struct{}, 1)
	h := NewHandlers(st).OnLoginBruteForce(func(username, clientIP string, attempts int) {
		if attempts >= 5 {
			calls.Add(1)
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})

	r := gin.New()
	r.POST("/login", h.Login)

	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.10:12345"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got status %d, want 401", i+1, w.Code)
		}
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("expected brute-force callback after 5 failed logins")
	}
	if calls.Load() == 0 {
		t.Fatal("expected callback count > 0")
	}
}
