package panel

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

func (s *Server) onDemandRoutes(mux *http.ServeMux, protected func(func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/ondemand", protected(func(w http.ResponseWriter, r *http.Request, v session) {
		s.relay(w, r, "GET", "/ondemand/status", nil)
	}))

	mux.HandleFunc("PUT /api/v1/ondemand/config", protected(func(w http.ResponseWriter, r *http.Request, v session) {
		var in struct {
			IdleMinutes int `json:"idleMinutes"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.IdleMinutes < 1 || in.IdleMinutes > 1440 {
			fail(w, 400, "idleMinutes must be between 1 and 1440")
			return
		}
		b, _ := json.Marshal(in)
		res, e := s.DB.Exec("INSERT INTO audit(at,username,server,action,result) VALUES(?,?,?,?,?)",
			time.Now().UTC().Format(time.RFC3339), v.User, "network", "ondemand-config", 0)
		if e != nil {
			fail(w, 500, "audit unavailable")
			return
		}
		auditID, _ := res.LastInsertId()
		status := s.relay(w, r, "PUT", "/ondemand/config", strings.NewReader(string(b)))
		if _, e = s.DB.Exec("UPDATE audit SET result=? WHERE id=?", status, auditID); e != nil {
			slog.Error("audit result update failed", "audit_id", auditID)
		}
	}))

	mux.HandleFunc("PUT /api/v1/ondemand/{id}", protected(func(w http.ResponseWriter, r *http.Request, v session) {
		id := r.PathValue("id")
		if id != "creative" && id != "survival" {
			fail(w, 404, "server is not managed on-demand")
			return
		}
		var in struct {
			Pinned      *bool `json:"pinned"`
			Maintenance *bool `json:"maintenance"`
		}
		if !decode(w, r, &in) {
			return
		}
		if in.Pinned == nil && in.Maintenance == nil {
			fail(w, 400, "pinned or maintenance required")
			return
		}
		b, _ := json.Marshal(in)
		res, e := s.DB.Exec("INSERT INTO audit(at,username,server,action,result) VALUES(?,?,?,?,?)",
			time.Now().UTC().Format(time.RFC3339), v.User, id, "ondemand-update", 0)
		if e != nil {
			fail(w, 500, "audit unavailable")
			return
		}
		auditID, _ := res.LastInsertId()
		status := s.relay(w, r, "PUT", "/ondemand/"+id, strings.NewReader(string(b)))
		if _, e = s.DB.Exec("UPDATE audit SET result=? WHERE id=?", status, auditID); e != nil {
			slog.Error("audit result update failed", "audit_id", auditID)
		}
	}))
}
