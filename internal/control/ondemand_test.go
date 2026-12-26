package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type odFakeDocker struct {
	mu      sync.Mutex
	states  map[string]string
	actions []string
}

func newODFakeDocker() *odFakeDocker {
	return &odFakeDocker{states: map[string]string{
		"velocity": "running",
		"lobby":    "running",
		"creative": "exited",
		"survival": "exited",
	}}
}

func (f *odFakeDocker) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/v1.44")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case p == "/containers/json":
			filter := r.URL.Query().Get("filters")
			var out []map[string]string
			for id := range f.states {
				if strings.Contains(filter, "win.vampyuyu.server="+id) {
					out = append(out, map[string]string{"Id": "cid-" + id})
				}
			}
			json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(p, "/containers/cid-") && strings.HasSuffix(p, "/json"):
			id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/cid-"), "/json")
			st := f.states[id]
			if st == "" {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"State": map[string]any{"Status": st, "Running": st == "running", "Health": map[string]string{"Status": "healthy"}},
			})
		case strings.HasPrefix(p, "/containers/cid-") && strings.Contains(p, "/start"):
			id := strings.Split(strings.TrimPrefix(p, "/containers/cid-"), "/")[0]
			f.states[id] = "running"
			f.actions = append(f.actions, id+":start")
			w.WriteHeader(204)
		case strings.HasPrefix(p, "/containers/cid-") && strings.Contains(p, "/stop"):
			id := strings.Split(strings.TrimPrefix(p, "/containers/cid-"), "/")[0]
			f.states[id] = "exited"
			f.actions = append(f.actions, id+":stop")
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
}

func testOnDemandServer(t *testing.T, fd *odFakeDocker) (*Server, *httptest.Server) {
	t.Helper()
	ds := fd.server()
	t.Cleanup(ds.Close)
	docker := &Docker{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.URL.Scheme = "http"
			r2.URL.Host = strings.TrimPrefix(ds.URL, "http://")
			return http.DefaultTransport.RoundTrip(r2)
		})},
		Project: "test",
	}
	s := &Server{
		Token:           "controller-token-at-least-32-characters-long",
		GameToken:       "game-token-at-least-32-characters-long-1234",
		Docker:          docker,
		StateDir:        t.TempDir(),
		OnDemandServers: []string{"creative", "survival"},
		IdleStopMinutes: 10,
		BootTimeout:     2 * time.Second,
		BootPoll:        15 * time.Millisecond,
		IdlePoll:        15 * time.Millisecond,
	}
	return s, ds
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestParseOnDemandServers(t *testing.T) {
	got := ParseOnDemandServers("velocity, lobby, creative, SURVIVAL, creative, unknown")
	if len(got) != 2 || got[0] != "creative" || got[1] != "survival" {
		t.Fatalf("unexpected parsed servers: %v", got)
	}
}

func TestOnDemandFIFOQueueAndDeduplication(t *testing.T) {
	fd := newODFakeDocker()
	s, _ := testOnDemandServer(t, fd)

	var mu sync.Mutex
	ready := map[string]bool{}
	s.ProbeGame = func(_ context.Context, id string) (bool, int, error) {
		mu.Lock()
		defer mu.Unlock()
		return ready[id], 0, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.RunOnDemand(ctx)

	h := s.Handler()
	req := func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Wake creative, then wake creative again (dedup), then wake survival (queued).
	if w := req("POST", "/ondemand/creative/wake", s.GameToken, ""); w.Code != 202 {
		t.Fatalf("expected 202 for creative wake, got %d: %s", w.Code, w.Body.String())
	}
	if w := req("POST", "/ondemand/creative/wake", s.GameToken, ""); w.Code != 202 {
		t.Fatalf("expected 202 for duplicate creative wake, got %d", w.Code)
	}
	wSurv := req("POST", "/ondemand/survival/wake", s.GameToken, "")
	if wSurv.Code != 202 {
		t.Fatalf("expected 202 for survival wake, got %d", wSurv.Code)
	}

	// Wait until creative is starting, verify survival is still queued & not started.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		fd.mu.Lock()
		cState := fd.states["creative"]
		sState := fd.states["survival"]
		fd.mu.Unlock()
		if cState == "running" {
			if sState != "exited" {
				t.Fatalf("survival started before creative finished booting")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Mark creative ready -> survival should boot next.
	mu.Lock()
	ready["creative"] = true
	mu.Unlock()

	deadline = time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		fd.mu.Lock()
		sState := fd.states["survival"]
		fd.mu.Unlock()
		if sState == "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fd.mu.Lock()
	if fd.states["survival"] != "running" {
		t.Fatalf("expected survival to start after creative became ready")
	}
	fd.mu.Unlock()
}

func TestOnDemandIdleStopPinAndBackupPause(t *testing.T) {
	fd := newODFakeDocker()
	fd.states["creative"] = "running"
	s, _ := testOnDemandServer(t, fd)

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	s.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	players := 1
	s.ProbeGame = func(_ context.Context, id string) (bool, int, error) {
		mu.Lock()
		defer mu.Unlock()
		return true, players, nil
	}

	// 1 player online: must not stop even after 15m.
	s.checkIdleServers(context.Background())
	advance(15 * time.Minute)
	s.checkIdleServers(context.Background())
	if fd.states["creative"] != "running" {
		t.Fatalf("server stopped while player was online")
	}

	// 0 players, but pinned: must not stop.
	mu.Lock()
	players = 0
	mu.Unlock()
	s.onDemand.mu.Lock()
	s.ensureOnDemandLoadedLocked()
	s.onDemand.cfg.Pinned["creative"] = true
	s.onDemand.mu.Unlock()
	s.checkIdleServers(context.Background())
	advance(15 * time.Minute)
	s.checkIdleServers(context.Background())
	if fd.states["creative"] != "running" {
		t.Fatalf("pinned server should not stop")
	}

	// Unpin, but backup job is busy: must not stop.
	s.onDemand.mu.Lock()
	s.onDemand.cfg.Pinned["creative"] = false
	s.onDemand.mu.Unlock()
	job, _ := s.jobs.start("backup", "creative", "")
	s.checkIdleServers(context.Background())
	advance(15 * time.Minute)
	s.checkIdleServers(context.Background())
	if fd.states["creative"] != "running" {
		t.Fatalf("server stopped during active backup")
	}
	s.jobs.finish(job.ID, nil, "creative.zip")

	// Now unpinned, 0 players, no backup: starts idle timer, stops after 10m.
	s.checkIdleServers(context.Background())
	advance(11 * time.Minute)
	s.checkIdleServers(context.Background())
	if fd.states["creative"] != "exited" {
		t.Fatalf("expected creative to auto-stop after idle timeout, got %s", fd.states["creative"])
	}
}

func TestOnDemandMaintenanceAndAuth(t *testing.T) {
	fd := newODFakeDocker()
	fd.states["survival"] = "running"
	s, _ := testOnDemandServer(t, fd)
	h := s.Handler()

	req := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			json.NewEncoder(&buf).Encode(body)
		}
		r := httptest.NewRequest(method, path, &buf)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// GameToken cannot access admin routes.
	if w := req("PUT", "/ondemand/config", s.GameToken, map[string]int{"idleMinutes": 5}); w.Code != 401 {
		t.Fatalf("expected 401 for GameToken on PUT /ondemand/config, got %d", w.Code)
	}
	if w := req("POST", "/servers/survival/stop", s.GameToken, nil); w.Code != 401 {
		t.Fatalf("expected 401 for GameToken on /servers/survival/stop, got %d", w.Code)
	}

	// Admin stops survival -> enters maintenance.
	if w := req("POST", "/servers/survival/stop", s.Token, nil); w.Code != 200 {
		t.Fatalf("expected 200 on admin stop, got %d", w.Code)
	}
	if w := req("POST", "/ondemand/survival/wake", s.GameToken, nil); w.Code != 409 {
		t.Fatalf("expected 409 maintenance on wake, got %d: %s", w.Code, w.Body.String())
	}

	// Admin clears maintenance -> wake succeeds (202).
	if w := req("PUT", "/ondemand/survival", s.Token, map[string]bool{"maintenance": false}); w.Code != 200 {
		t.Fatalf("expected 200 clearing maintenance, got %d", w.Code)
	}
	if w := req("POST", "/ondemand/survival/wake", s.GameToken, nil); w.Code != 202 {
		t.Fatalf("expected 202 after clearing maintenance, got %d", w.Code)
	}

	// Persistence check: ondemand.json exists with 0600 permissions.
	if w := req("PUT", "/ondemand/config", s.Token, map[string]int{"idleMinutes": 15}); w.Code != 200 {
		t.Fatalf("expected 200 updating idleMinutes, got %d", w.Code)
	}
	info, err := os.Stat(filepath.Join(s.StateDir, "ondemand.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 ondemand.json, err=%v mode=%v", err, info.Mode().Perm())
	}
}
