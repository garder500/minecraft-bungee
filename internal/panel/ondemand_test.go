package panel

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func testPanelWithController(t *testing.T, handler http.HandlerFunc) (*Server, *http.Cookie, string) {
	t.Helper()
	ctrl := httptest.NewServer(handler)
	t.Cleanup(ctrl.Close)

	db, err := Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(db, "admin", "a-long-password-for-tests"); err != nil {
		t.Fatal(err)
	}

	s := New(db, "https://panel.test", ctrl.URL, strings.Repeat("x", 64))
	s.HTTP = ctrl.Client()
	cookie, csrf := login(t, s)
	return s, cookie, csrf
}

func TestPanelOnDemandRoutes(t *testing.T) {
	var lastMethod, lastPath, lastBody string
	s, cookie, csrf := testPanelWithController(t, func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		buf := make([]byte, 256)
		n, _ := r.Body.Read(buf)
		lastBody = string(buf[:n])
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write([]byte(`{"idleMinutes":15,"servers":{}}`))
	})

	// Unauthenticated -> 401
	w := request(t, s, "GET", "/api/v1/ondemand", "", nil, "")
	if w.Code != 401 {
		t.Fatalf("expected 401, got %d", w.Code)
	}

	// Missing CSRF on PUT -> 403
	w = request(t, s, "PUT", "/api/v1/ondemand/config", `{"idleMinutes":15}`, cookie, "")
	if w.Code != 403 {
		t.Fatalf("expected 403 without CSRF, got %d", w.Code)
	}

	// Valid PUT /api/v1/ondemand/config -> 200 + audit
	w = request(t, s, "PUT", "/api/v1/ondemand/config", `{"idleMinutes":15}`, cookie, csrf)
	if w.Code != 200 || lastMethod != "PUT" || lastPath != "/ondemand/config" {
		t.Fatalf("unexpected relay result: code=%d method=%s path=%s body=%s", w.Code, lastMethod, lastPath, lastBody)
	}

	// Invalid server ID -> 404
	w = request(t, s, "PUT", "/api/v1/ondemand/lobby", `{"pinned":true}`, cookie, csrf)
	if w.Code != 404 {
		t.Fatalf("expected 404 for lobby, got %d", w.Code)
	}

	// Valid PUT /api/v1/ondemand/creative -> 200
	w = request(t, s, "PUT", "/api/v1/ondemand/creative", `{"pinned":true}`, cookie, csrf)
	if w.Code != 200 || lastPath != "/ondemand/creative" {
		t.Fatalf("expected 200 for creative, got %d", w.Code)
	}

	var count int
	err := s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE action IN ('ondemand-config','ondemand-update')").Scan(&count)
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("expected 2 audit rows, got %d", count)
	}
	_ = json.NewDecoder
}
