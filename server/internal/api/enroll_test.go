package api

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"watchman/server/internal/install"
)

func TestEnrollReturnsExecutableWindowsCommand(t *testing.T) {
	r, _, _ := newTestRouter(t)
	install.NewHandler(nil, "").RegisterRoutes(r)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/enroll", nil)
	req.Host = "www.wx1.us.ci"
	req.TLS = &tls.ConnectionState{}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/hosts/enroll status = %d, body = %s", w.Code, w.Body.String())
	}

	var resp struct {
		EnrollToken string `json:"enroll_token"`
		Install     string `json:"install"`
		InstallWin  string `json:"install_win"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode enroll response: %v", err)
	}
	if resp.EnrollToken == "" {
		t.Fatal("enroll_token must not be empty")
	}
	if strings.Contains(resp.InstallWin, "^&") {
		t.Fatalf("install_win must not contain ^&: %q", resp.InstallWin)
	}
	wantWin := "irm 'https://www.wx1.us.ci/install?os_type=windows&token=" + resp.EnrollToken + "' | iex"
	if resp.InstallWin != wantWin {
		t.Fatalf("install_win = %q, want %q", resp.InstallWin, wantWin)
	}

	// Verify the URL inside install_win (between single quotes) actually hits /install cleanly.
	start := strings.Index(resp.InstallWin, "'")
	end := strings.LastIndex(resp.InstallWin, "'")
	if start < 0 || end <= start {
		t.Fatalf("install_win missing single-quoted URL: %q", resp.InstallWin)
	}
	scriptReq := httptest.NewRequest(http.MethodGet, resp.InstallWin[start+1:end], nil)
	scriptRec := httptest.NewRecorder()
	r.ServeHTTP(scriptRec, scriptReq)
	if scriptRec.Code != http.StatusOK {
		t.Fatalf("GET quoted install_win URL status = %d, body = %s", scriptRec.Code, scriptRec.Body.String())
	}
	if !strings.Contains(scriptRec.Body.String(), "$WatchmanToken") {
		t.Fatalf("GET /install?os_type=windows did not return PowerShell script")
	}
}
