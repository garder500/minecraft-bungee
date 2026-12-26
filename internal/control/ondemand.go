package control

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultIdleMinutes = 10
	defaultBootTimeout = 120 * time.Second
	defaultIdlePoll    = 5 * time.Second
	defaultBootPoll    = 2 * time.Second
)

// OnDemandConfig is persisted to <StateDir>/ondemand.json (mode 0600).
type OnDemandConfig struct {
	IdleMinutes int             `json:"idleMinutes"`
	Pinned      map[string]bool `json:"pinned"`
	Maintenance map[string]bool `json:"maintenance"`
}

// OnDemandServerStatus describes the live on-demand state of a single server.
type OnDemandServerStatus struct {
	OnDemand       bool   `json:"onDemand"`
	PowerState     string `json:"powerState"` // sleeping | maintenance | queued | starting | running | stopping
	QueuePosition  int    `json:"queuePosition,omitempty"`
	ElapsedSeconds int    `json:"elapsedSeconds,omitempty"`
	IdleSeconds    int    `json:"idleSeconds,omitempty"`
	Pinned         bool   `json:"pinned,omitempty"`
	Maintenance    bool   `json:"maintenance,omitempty"`
	Players        int    `json:"players"`
	LastError      string `json:"lastError,omitempty"`
}

// OnDemandStatusResponse is returned by GET /ondemand/status.
type OnDemandStatusResponse struct {
	IdleMinutes int                             `json:"idleMinutes"`
	Servers     map[string]OnDemandServerStatus `json:"servers"`
}

type onDemandState struct {
	mu          sync.Mutex
	loaded      bool
	cfg         OnDemandConfig
	queue       []string
	booting     string
	bootStarted time.Time
	stopping    map[string]bool
	idleSince   map[string]time.Time
	lastPlayers map[string]int
	lastError   map[string]string
	wakeCh      chan struct{}
}

// ParseOnDemandServers parses a comma-separated list of server IDs, keeping only
// Paper game servers that are safe to sleep/wake (never velocity or lobby).
func ParseOnDemandServers(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		id := strings.TrimSpace(strings.ToLower(part))
		if (id == "creative" || id == "survival") && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) isOnDemand(id string) bool {
	for _, v := range s.OnDemandServers {
		if v == id {
			return true
		}
	}
	return false
}

func (s *Server) defaultIdleMins() int {
	if s.IdleStopMinutes >= 1 && s.IdleStopMinutes <= 1440 {
		return s.IdleStopMinutes
	}
	return defaultIdleMinutes
}

func (s *Server) bootTimeoutDur() time.Duration {
	if s.BootTimeout > 0 {
		return s.BootTimeout
	}
	return defaultBootTimeout
}

func (s *Server) bootPollDur() time.Duration {
	if s.BootPoll > 0 {
		return s.BootPoll
	}
	return defaultBootPoll
}

func (s *Server) idlePollDur() time.Duration {
	if s.IdlePoll > 0 {
		return s.IdlePoll
	}
	return defaultIdlePoll
}

func (s *Server) ensureOnDemandLoadedLocked() {
	od := &s.onDemand
	if od.stopping == nil {
		od.stopping = map[string]bool{}
	}
	if od.idleSince == nil {
		od.idleSince = map[string]time.Time{}
	}
	if od.lastPlayers == nil {
		od.lastPlayers = map[string]int{}
	}
	if od.lastError == nil {
		od.lastError = map[string]string{}
	}
	if od.wakeCh == nil {
		od.wakeCh = make(chan struct{}, 1)
	}
	if od.loaded {
		return
	}
	od.cfg = OnDemandConfig{
		IdleMinutes: s.defaultIdleMins(),
		Pinned:      map[string]bool{},
		Maintenance: map[string]bool{},
	}
	if s.StateDir != "" {
		path := filepath.Join(s.StateDir, "ondemand.json")
		if raw, err := os.ReadFile(path); err == nil {
			var loaded OnDemandConfig
			if json.Unmarshal(raw, &loaded) == nil {
				if loaded.IdleMinutes >= 1 && loaded.IdleMinutes <= 1440 {
					od.cfg.IdleMinutes = loaded.IdleMinutes
				}
				if loaded.Pinned != nil {
					od.cfg.Pinned = loaded.Pinned
				}
				if loaded.Maintenance != nil {
					od.cfg.Maintenance = loaded.Maintenance
				}
			}
		}
	}
	od.loaded = true
}

func (s *Server) saveOnDemandLocked() error {
	if s.StateDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s.onDemand.cfg, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.StateDir, "ondemand.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Server) signalWake() {
	select {
	case s.onDemand.wakeCh <- struct{}{}:
	default:
	}
}

// probeGameServer checks if the Paper management bridge (:8084/state) is reachable and returns online player count.
func (s *Server) probeGameServer(ctx context.Context, id string) (bool, int, error) {
	if s.ProbeGame != nil {
		return s.ProbeGame(ctx, id)
	}
	if len(s.GameToken) < 32 {
		return false, 0, errors.New("game token unavailable")
	}
	cid, err := s.Docker.container(ctx, id)
	if err != nil {
		return false, 0, err
	}
	inspect, err := s.Docker.request(ctx, "GET", "/containers/"+cid+"/json")
	if err != nil {
		return false, 0, err
	}
	var info struct {
		State struct {
			Running bool
		}
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	err = json.NewDecoder(inspect.Body).Decode(&info)
	inspect.Body.Close()
	if err != nil || !info.State.Running {
		return false, 0, errors.New("container not running")
	}
	host := ""
	if len(info.NetworkSettings.Networks) == 1 {
		for _, n := range info.NetworkSettings.Networks {
			host = n.IPAddress
		}
	}
	if net.ParseIP(host) == nil {
		return false, 0, errors.New("container IP unavailable")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, "GET", "http://"+net.JoinHostPort(host, "8084")+"/state", nil)
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+s.GameToken)
	client := s.GameHTTP
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, 0, errors.New("management bridge not ready")
	}
	var st struct {
		Online int `json:"online"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return false, 0, err
	}
	return true, st.Online, nil
}

// onDemandStatus computes the OnDemandServerStatus for a managed server given its Docker state.
func (s *Server) onDemandStatus(id, dockerState string) OnDemandServerStatus {
	s.onDemand.mu.Lock()
	defer s.onDemand.mu.Unlock()
	s.ensureOnDemandLoadedLocked()

	od := &s.onDemand
	st := OnDemandServerStatus{
		OnDemand:    true,
		Pinned:      od.cfg.Pinned[id],
		Maintenance: od.cfg.Maintenance[id],
		Players:     od.lastPlayers[id],
		LastError:   od.lastError[id],
	}

	if od.stopping[id] {
		st.PowerState = "stopping"
		return st
	}
	if od.booting == id {
		st.PowerState = "starting"
		st.ElapsedSeconds = max(0, int(s.now().Sub(od.bootStarted).Seconds()))
		return st
	}
	for idx, qid := range od.queue {
		if qid == id {
			st.PowerState = "queued"
			st.QueuePosition = idx + 1
			return st
		}
	}
	if dockerState == "running" {
		st.PowerState = "running"
		if !st.Pinned {
			if since, ok := od.idleSince[id]; ok && !since.IsZero() {
				rem := time.Duration(od.cfg.IdleMinutes)*time.Minute - s.now().Sub(since)
				st.IdleSeconds = max(0, int(rem.Seconds()))
			}
		}
		return st
	}
	if st.Maintenance {
		st.PowerState = "maintenance"
		return st
	}
	st.PowerState = "sleeping"
	return st
}

// onAdminServerAction updates on-demand state when an admin manually starts, restarts, or stops a server.
func (s *Server) onAdminServerAction(id, action string) {
	if !s.isOnDemand(id) {
		return
	}
	s.onDemand.mu.Lock()
	defer s.onDemand.mu.Unlock()
	s.ensureOnDemandLoadedLocked()

	od := &s.onDemand
	switch action {
	case "stop":
		od.cfg.Maintenance[id] = true
		delete(od.idleSince, id)
		// Remove from queue if waiting.
		filtered := od.queue[:0]
		for _, qid := range od.queue {
			if qid != id {
				filtered = append(filtered, qid)
			}
		}
		od.queue = filtered
		_ = s.saveOnDemandLocked()
	case "start", "restart":
		od.cfg.Maintenance[id] = false
		delete(od.lastError, id)
		delete(od.idleSince, id)
		_ = s.saveOnDemandLocked()
	}
}

// RunOnDemand runs the global FIFO boot worker and the idle auto-stop monitor until ctx is cancelled.
func (s *Server) RunOnDemand(ctx context.Context) {
	if len(s.OnDemandServers) == 0 {
		return
	}
	s.onDemand.mu.Lock()
	s.ensureOnDemandLoadedLocked()
	s.onDemand.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		s.runBootWorker(ctx)
	}()
	go func() {
		defer wg.Done()
		s.runIdleMonitor(ctx)
	}()
	wg.Wait()
}

func (s *Server) runBootWorker(ctx context.Context) {
	for {
		var next string
		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		if len(s.onDemand.queue) > 0 {
			next = s.onDemand.queue[0]
			s.onDemand.queue = s.onDemand.queue[1:]
			s.onDemand.booting = next
			s.onDemand.bootStarted = s.now()
			delete(s.onDemand.lastError, next)
		}
		s.onDemand.mu.Unlock()

		if next == "" {
			select {
			case <-ctx.Done():
				return
			case <-s.onDemand.wakeCh:
				continue
			}
		}

		s.bootOne(ctx, next)
	}
}

func (s *Server) bootOne(ctx context.Context, id string) {
	defer func() {
		s.onDemand.mu.Lock()
		s.onDemand.booting = ""
		s.onDemand.mu.Unlock()
	}()

	lock := s.serverLockSafe(id)
	if lock != nil {
		lock.Lock()
		err := s.Docker.Action(ctx, id, "start")
		lock.Unlock()
		if err != nil {
			slog.Warn("on-demand start failed", "server", id, "error", err)
			s.onDemand.mu.Lock()
			s.onDemand.lastError[id] = "failed to start container: " + err.Error()
			s.onDemand.mu.Unlock()
			return
		}
	}

	deadline := s.now().Add(s.bootTimeoutDur())
	ticker := time.NewTicker(s.bootPollDur())
	defer ticker.Stop()

	for {
		ready, players, err := s.probeGameServer(ctx, id)
		if err == nil && ready {
			s.onDemand.mu.Lock()
			s.onDemand.lastPlayers[id] = players
			s.onDemand.idleSince[id] = s.now()
			delete(s.onDemand.lastError, id)
			s.onDemand.mu.Unlock()
			slog.Info("on-demand server ready", "server", id)
			return
		}
		if s.now().After(deadline) {
			slog.Warn("on-demand boot timed out", "server", id)
			s.onDemand.mu.Lock()
			s.onDemand.lastError[id] = "server startup timed out"
			s.onDemand.mu.Unlock()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) runIdleMonitor(ctx context.Context) {
	ticker := time.NewTicker(s.idlePollDur())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkIdleServers(ctx)
		}
	}
}

func (s *Server) checkIdleServers(ctx context.Context) {
	for _, id := range s.OnDemandServers {
		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		booting := s.onDemand.booting == id
		stopping := s.onDemand.stopping[id]
		pinned := s.onDemand.cfg.Pinned[id]
		idleMins := s.onDemand.cfg.IdleMinutes
		s.onDemand.mu.Unlock()

		if booting || stopping {
			continue
		}
		st, err := s.Docker.Status(ctx, id)
		if err != nil || st.State != "running" {
			s.onDemand.mu.Lock()
			delete(s.onDemand.idleSince, id)
			s.onDemand.lastPlayers[id] = 0
			s.onDemand.mu.Unlock()
			continue
		}

		ready, players, err := s.probeGameServer(ctx, id)
		if err != nil || !ready {
			continue
		}

		busy := s.jobs.isBusy(id)
		s.onDemand.mu.Lock()
		s.onDemand.lastPlayers[id] = players
		if players > 0 || pinned || busy {
			delete(s.onDemand.idleSince, id)
			s.onDemand.mu.Unlock()
			continue
		}
		since := s.onDemand.idleSince[id]
		if since.IsZero() {
			s.onDemand.idleSince[id] = s.now()
			s.onDemand.mu.Unlock()
			continue
		}
		if s.now().Sub(since) < time.Duration(idleMins)*time.Minute {
			s.onDemand.mu.Unlock()
			continue
		}
		s.onDemand.stopping[id] = true
		s.onDemand.mu.Unlock()

		// Re-verify under server lock before stopping.
		lock := s.serverLockSafe(id)
		if lock != nil {
			lock.Lock()
		}
		_, playersNow, probeErr := s.probeGameServer(ctx, id)
		s.onDemand.mu.Lock()
		pinnedNow := s.onDemand.cfg.Pinned[id]
		s.onDemand.mu.Unlock()
		if (probeErr == nil && playersNow > 0) || pinnedNow || s.jobs.isBusy(id) {
			if lock != nil {
				lock.Unlock()
			}
			s.onDemand.mu.Lock()
			delete(s.onDemand.stopping, id)
			delete(s.onDemand.idleSince, id)
			s.onDemand.mu.Unlock()
			continue
		}

		slog.Info("stopping idle on-demand server", "server", id, "idleMinutes", idleMins)
		if err := s.Docker.Action(ctx, id, "stop"); err != nil {
			slog.Warn("idle stop failed", "server", id, "error", err)
		}
		if lock != nil {
			lock.Unlock()
		}
		s.onDemand.mu.Lock()
		delete(s.onDemand.stopping, id)
		delete(s.onDemand.idleSince, id)
		s.onDemand.lastPlayers[id] = 0
		s.onDemand.mu.Unlock()
	}
}

func (s *Server) allOnDemandStatus(ctx context.Context) OnDemandStatusResponse {
	s.onDemand.mu.Lock()
	s.ensureOnDemandLoadedLocked()
	idleMins := s.onDemand.cfg.IdleMinutes
	s.onDemand.mu.Unlock()

	servers := map[string]OnDemandServerStatus{}
	for _, id := range s.OnDemandServers {
		st, _ := s.Docker.Status(ctx, id)
		servers[id] = s.onDemandStatus(id, st.State)
	}
	return OnDemandStatusResponse{IdleMinutes: idleMins, Servers: servers}
}

func (s *Server) onDemandRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ondemand/status", func(w http.ResponseWriter, r *http.Request) {
		JSON(w, 200, s.allOnDemandStatus(r.Context()))
	})

	mux.HandleFunc("POST /ondemand/{id}/wake", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !s.isOnDemand(id) {
			JSON(w, 404, map[string]string{"error": "server is not managed on-demand"})
			return
		}
		if s.jobs.isBusy(id) {
			JSON(w, 409, map[string]string{"state": "busy", "error": "backup or restore in progress"})
			return
		}

		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		if s.onDemand.cfg.Maintenance[id] {
			s.onDemand.mu.Unlock()
			JSON(w, 409, map[string]string{"state": "maintenance", "error": "server is in maintenance mode"})
			return
		}
		s.onDemand.mu.Unlock()

		st, err := s.Docker.Status(r.Context(), id)
		if err == nil && st.State == "running" {
			if ready, _, probeErr := s.probeGameServer(r.Context(), id); probeErr == nil && ready {
				JSON(w, 200, map[string]any{"state": "running", "ready": true})
				return
			}
		}

		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		if s.onDemand.booting != id {
			queued := false
			for _, qid := range s.onDemand.queue {
				if qid == id {
					queued = true
					break
				}
			}
			if !queued {
				s.onDemand.queue = append(s.onDemand.queue, id)
				s.signalWake()
			}
		}
		s.onDemand.mu.Unlock()

		JSON(w, 202, s.onDemandStatus(id, st.State))
	})

	mux.HandleFunc("PUT /ondemand/config", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IdleMinutes int `json:"idleMinutes"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil || in.IdleMinutes < 1 || in.IdleMinutes > 1440 {
			JSON(w, 400, map[string]string{"error": "idleMinutes must be between 1 and 1440"})
			return
		}
		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		s.onDemand.cfg.IdleMinutes = in.IdleMinutes
		err := s.saveOnDemandLocked()
		s.onDemand.mu.Unlock()
		if err != nil {
			JSON(w, 500, map[string]string{"error": "failed to save on-demand config"})
			return
		}
		JSON(w, 200, s.allOnDemandStatus(r.Context()))
	})

	mux.HandleFunc("PUT /ondemand/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !s.isOnDemand(id) {
			JSON(w, 404, map[string]string{"error": "server is not managed on-demand"})
			return
		}
		var in struct {
			Pinned      *bool `json:"pinned"`
			Maintenance *bool `json:"maintenance"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil || (in.Pinned == nil && in.Maintenance == nil) {
			JSON(w, 400, map[string]string{"error": "pinned or maintenance required"})
			return
		}
		s.onDemand.mu.Lock()
		s.ensureOnDemandLoadedLocked()
		if in.Pinned != nil {
			s.onDemand.cfg.Pinned[id] = *in.Pinned
			if *in.Pinned {
				delete(s.onDemand.idleSince, id)
			}
		}
		if in.Maintenance != nil {
			s.onDemand.cfg.Maintenance[id] = *in.Maintenance
		}
		err := s.saveOnDemandLocked()
		s.onDemand.mu.Unlock()
		if err != nil {
			JSON(w, 500, map[string]string{"error": "failed to save on-demand config"})
			return
		}
		st, _ := s.Docker.Status(r.Context(), id)
		JSON(w, 200, s.onDemandStatus(id, st.State))
	})
}
