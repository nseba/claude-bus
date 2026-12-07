package api

import (
	"net/http"
	"strconv"

	"github.com/nseba/claude-bus/internal/bus"
)

func (s *Server) registerContinuity(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/continuities", s.contList)
	mux.HandleFunc("POST /v1/continuities", s.contCreate)
	mux.HandleFunc("GET /v1/continuities/{id}", s.contGet)
	mux.HandleFunc("DELETE /v1/continuities/{id}", s.contDelete)
	mux.HandleFunc("POST /v1/continuities/{id}/status", s.contStatus)
	mux.HandleFunc("POST /v1/continuities/{id}/join", s.contJoin)
	mux.HandleFunc("POST /v1/continuities/{id}/leave", s.contLeave)
	mux.HandleFunc("POST /v1/continuities/{id}/next", s.contNext)
	mux.HandleFunc("POST /v1/continuities/{id}/items", s.contAdd)
	mux.HandleFunc("PATCH /v1/continuities/{id}/items/{item}", s.contEdit)
	mux.HandleFunc("DELETE /v1/continuities/{id}/items/{item}", s.contRemove)
	mux.HandleFunc("GET /v1/continuities/{id}/items/{item}/log", s.contItemLog)
	mux.HandleFunc("POST /v1/continuities/{id}/items/{item}/progress", s.contProgress)
	mux.HandleFunc("POST /v1/continuities/{id}/items/{item}/finish", s.contFinish)
	mux.HandleFunc("GET /v1/continuity/mine", s.contMine)
}

func (s *Server) contList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out, err := s.svc.ContinuityList(r.Context(), q.Get("channel"), q.Get("all") == "1" || q.Get("all") == "true")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"continuities": out})
}

func (s *Server) contCreate(w http.ResponseWriter, r *http.Request) {
	var req bus.ContinuityCreateRequest
	if !decode(w, r, &req) {
		return
	}
	v, err := s.svc.ContinuityCreate(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) contGet(w http.ResponseWriter, r *http.Request) {
	limit, err := strconv.Atoi(r.URL.Query().Get("log"))
	if err != nil || limit < 0 || limit > 1000 {
		limit = 100
	}
	v, err := s.svc.ContinuityGet(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) contDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.ContinuityDelete(r.Context(), r.PathValue("id"), r.URL.Query().Get("session")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ContinuityStatusRequest changes a continuity's status.
type ContinuityStatusRequest struct {
	Session string `json:"session"`
	Status  string `json:"status"`
	Note    string `json:"note,omitempty"`
}

func (s *Server) contStatus(w http.ResponseWriter, r *http.Request) {
	var req ContinuityStatusRequest
	if !decode(w, r, &req) {
		return
	}
	v, err := s.svc.ContinuitySetStatus(r.Context(), r.PathValue("id"), req.Session, req.Status, req.Note)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// ContinuityJoinRequest joins or leaves a continuity.
type ContinuityJoinRequest struct {
	Session string `json:"session"`
	NoHold  bool   `json:"no_hold,omitempty"`
}

func (s *Server) contJoin(w http.ResponseWriter, r *http.Request) {
	var req ContinuityJoinRequest
	if !decode(w, r, &req) {
		return
	}
	v, err := s.svc.ContinuityJoin(r.Context(), r.PathValue("id"), req.Session, !req.NoHold)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) contLeave(w http.ResponseWriter, r *http.Request) {
	var req ContinuityJoinRequest
	if !decode(w, r, &req) {
		return
	}
	if err := s.svc.ContinuityLeave(r.Context(), r.PathValue("id"), req.Session); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) contNext(w http.ResponseWriter, r *http.Request) {
	var req bus.NextRequest
	if !decode(w, r, &req) {
		return
	}
	resp, err := s.svc.ContinuityNext(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ContinuityAddRequest appends items.
type ContinuityAddRequest struct {
	Session string         `json:"session"`
	Items   []bus.ItemSpec `json:"items"`
}

func (s *Server) contAdd(w http.ResponseWriter, r *http.Request) {
	var req ContinuityAddRequest
	if !decode(w, r, &req) {
		return
	}
	items, err := s.svc.ContinuityAdd(r.Context(), r.PathValue("id"), req.Session, req.Items)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) contEdit(w http.ResponseWriter, r *http.Request) {
	var req bus.ItemPatch
	if !decode(w, r, &req) {
		return
	}
	it, err := s.svc.ContinuityEdit(r.Context(), r.PathValue("id"), r.PathValue("item"), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

func (s *Server) contRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.ContinuityRemove(r.Context(), r.PathValue("id"), r.PathValue("item"), r.URL.Query().Get("session")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) contItemLog(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	log, err := s.svc.ContinuityItemLog(r.Context(), r.PathValue("id"), r.PathValue("item"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"log": log})
}

// ContinuityProgressRequest reports progress on an item.
type ContinuityProgressRequest struct {
	Session string `json:"session"`
	Text    string `json:"text"`
	Pct     int    `json:"pct,omitempty"`
}

func (s *Server) contProgress(w http.ResponseWriter, r *http.Request) {
	var req ContinuityProgressRequest
	if !decode(w, r, &req) {
		return
	}
	it, err := s.svc.ContinuityProgress(r.Context(), r.PathValue("id"), r.PathValue("item"), req.Session, req.Text, req.Pct)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

// ContinuityFinishRequest closes work on an item.
type ContinuityFinishRequest struct {
	Session string `json:"session"`
	// Outcome: done, failed, blocked, released or skipped.
	Outcome string `json:"outcome"`
	Text    string `json:"text,omitempty"`
}

func (s *Server) contFinish(w http.ResponseWriter, r *http.Request) {
	var req ContinuityFinishRequest
	if !decode(w, r, &req) {
		return
	}
	it, counts, err := s.svc.ContinuityFinish(r.Context(), r.PathValue("id"), r.PathValue("item"), req.Session, req.Outcome, req.Text)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": it, "counts": counts})
}

func (s *Server) contMine(w http.ResponseWriter, r *http.Request) {
	out, err := s.svc.ContinuityMineFor(r.Context(), r.URL.Query().Get("session"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"continuities": out})
}
