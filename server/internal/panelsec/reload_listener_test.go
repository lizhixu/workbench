package panelsec

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func getBody(t *testing.T, url string) (string, error) {
	t.Helper()
	client := &http.Client{
		Timeout: 3 * time.Second,
		// A connection established before the swap keeps working on the old
		// socket by design; disable keep-alive so "old socket still accepts"
		// really means a new connection reached it.
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// A swap must keep http.Server.Serve alive: connections on the new socket are
// served, and only Close ends Serve with http.ErrServerClosed.
func TestReloadableListenerServesAfterSwap(t *testing.T) {
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen first: %v", err)
	}
	rl := NewReloadableListener(first)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, "ok")
		}),
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(rl) }()

	firstURL := "http://" + first.Addr().String() + "/"
	if body, err := getBody(t, firstURL); err != nil || body != "ok" {
		t.Fatalf("first socket: body=%q err=%v", body, err)
	}

	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen second: %v", err)
	}
	secondURL := "http://" + second.Addr().String() + "/"
	rl.Swap(second)

	// Serve must survive the swap and accept on the new socket.
	deadline := time.Now().Add(3 * time.Second)
	for {
		body, err := getBody(t, secondURL)
		if err == nil && body == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new socket not served after swap: body=%q err=%v", body, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The old socket is closed: new connections must be refused.
	if _, err := getBody(t, firstURL); err == nil {
		t.Fatal("old socket still accepting after swap")
	}

	if err := srv.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v, want ErrServerClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after Close")
	}
}

// Close before any swap still ends Accept with net.ErrClosed.
func TestReloadableListenerClose(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	rl := NewReloadableListener(l)
	acceptErr := make(chan error, 1)
	go func() {
		_, err := rl.Accept()
		acceptErr <- err
	}()
	// Give Accept a moment to block on the socket.
	time.Sleep(20 * time.Millisecond)
	if err := rl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-acceptErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Accept error = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
	if rl.Addr() == nil {
		t.Fatal("Addr is nil after Close")
	}
}
