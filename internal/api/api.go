// Package api exposes the bus service as JSON over HTTP under /v1.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/store"
)

// Version is set by main.
var Version = "dev"

// Server holds the handlers.
type Server struct {
	svc *bus.Service
}

// New returns a Server.
func New(svc *bus.Service) *Server { return &Server{svc: svc} }

// Auth wraps h with bearer-token checking. Paths in open are served without a token.
func Auth(token string, h http.Handler, open ...string) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, p := range open {
			if r.URL.Path == p {
				h.ServeHTTP(w, r)
				return
			}
		}
		got := []byte(r.Header.Get("Authorization"))
		if token == "" || subtle.ConstantTimeCompare(got, want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="claude-bus"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid bearer token"})
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Register adds the /v1 routes to mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/health", s.health)
	mux.HandleFunc("POST /v1/sessions", s.register)
	mux.HandleFunc("GET /v1/sessions/{id}", s.getSession)
	mux.HandleFunc("POST /v1/sessions/{id}/heartbeat", s.heartbeat)
	mux.HandleFunc("POST /v1/sessions/{id}/end", s.end)
	mux.HandleFunc("POST /v1/sessions/{id}/join", s.join)
	mux.HandleFunc("GET /v1/who", s.who)
	mux.HandleFunc("POST /v1/messages", s.post)
	mux.HandleFunc("GET /v1/messages", s.history)
	mux.HandleFunc("POST /v1/read", s.read)
	mux.HandleFunc("POST /v1/wait", s.wait)
	mux.HandleFunc("POST /v1/leases/acquire", s.acquire)
	mux.HandleFunc("POST /v1/leases/{id}/renew", s.renew)
	mux.HandleFunc("DELETE /v1/leases/{id}", s.release)
	mux.HandleFunc("GET /v1/leases", s.status)
	mux.HandleFunc("GET /v1/notes", s.noteList)
	mux.HandleFunc("GET /v1/note", s.noteGet)
	mux.HandleFunc("PUT /v1/note", s.noteSet)
	mux.HandleFunc("DELETE /v1/note", s.noteDelete)
	mux.HandleFunc("POST /v1/digest", s.digest)
	mux.HandleFunc("GET /v1/overview", s.overview)
	mux.HandleFunc("GET /v1/events", s.events)
	s.registerContinuity(mux)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr maps service errors to status codes.
func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, bus.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, bus.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, bus.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, context.Canceled):
		code = 499
	}
	body := map[string]any{"error": err.Error()}
	var ce *bus.ConflictError
	if errors.As(err, &ce) {
		body["current_version"] = ce.Current
	}
	writeJSON(w, code, body)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad JSON: " + err.Error()})
		return false
	}
	return true
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version, "time": time.Now().UTC()})
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var req bus.RegisterRequest
	if !decode(w, r, &req) {
		return
	}
	sess, err := s.svc.Register(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.svc.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Status string `json:"status"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.svc.Heartbeat(r.Context(), r.PathValue("id"), req.Status); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) end(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.svc.End(r.Context(), r.PathValue("id"), req.Reason); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel string `json:"channel"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.svc.Join(r.Context(), r.PathValue("id"), req.Channel); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) who(w http.ResponseWriter, r *http.Request) {
	out, err := s.svc.Who(r.Context(), r.URL.Query().Get("channel"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	var req bus.PostRequest
	if !decode(w, r, &req) {
		return
	}
	m, err := s.svc.Post(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	msgs, err := s.svc.History(r.Context(), q.Get("session"), q["channel"], limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	var req bus.ReadRequest
	if !decode(w, r, &req) {
		return
	}
	msgs, err := s.svc.Read(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

// WaitRequest is a ReadRequest plus a timeout.
type WaitRequest struct {
	bus.ReadRequest
	TimeoutSeconds float64 `json:"timeout_seconds"`
}

func (s *Server) wait(w http.ResponseWriter, r *http.Request) {
	var req WaitRequest
	if !decode(w, r, &req) {
		return
	}
	if req.TimeoutSeconds <= 0 {
		req.TimeoutSeconds = 30
	}
	msgs, err := s.svc.Wait(r.Context(), req.ReadRequest, time.Duration(req.TimeoutSeconds*float64(time.Second)))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "timed_out": len(msgs) == 0})
}

func (s *Server) acquire(w http.ResponseWriter, r *http.Request) {
	var req bus.AcquireRequest
	if !decode(w, r, &req) {
		return
	}
	resp, err := s.svc.Acquire(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TTLSeconds float64 `json:"ttl_seconds"`
	}
	if !decode(w, r, &req) {
		return
	}
	l, err := s.svc.Renew(r.Context(), r.PathValue("id"), req.TTLSeconds)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (s *Server) release(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Release(r.Context(), r.PathValue("id")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	out, err := s.svc.Status(r.Context(), r.URL.Query().Get("resource"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resources": out})
}

func (s *Server) noteList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	out, err := s.svc.NoteList(r.Context(), r.URL.Query().Get("prefix"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": out})
}

func (s *Server) noteGet(w http.ResponseWriter, r *http.Request) {
	n, err := s.svc.NoteGet(r.Context(), r.URL.Query().Get("key"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) noteSet(w http.ResponseWriter, r *http.Request) {
	var req bus.NoteSetRequest
	if !decode(w, r, &req) {
		return
	}
	n, err := s.svc.NoteSet(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) noteDelete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var ifv *int64
	if v := q.Get("if_version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad if_version"})
			return
		}
		ifv = &n
	}
	if err := s.svc.NoteDelete(r.Context(), q.Get("key"), q.Get("session"), ifv); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	hist, err := time.ParseDuration(r.URL.Query().Get("history"))
	if err != nil || hist < 0 {
		hist = time.Hour
	}
	o, err := s.svc.Overview(r.Context(), hist, 200)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	to, _ := strconv.ParseFloat(q.Get("timeout"), 64)
	if to <= 0 {
		to = 25
	}
	ms, err := s.svc.WaitEvents(r.Context(), after, time.Duration(to*float64(time.Second)))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": ms})
}

// DigestRequest asks for everything a session-start digest needs, in one round trip.
type DigestRequest struct {
	Session      string   `json:"session"`
	Channels     []string `json:"channels,omitempty"`
	Project      string   `json:"project,omitempty"`
	MaxMessages  int      `json:"max_messages,omitempty"`
	NotePrefixes []string `json:"note_prefixes,omitempty"`
}

// Digest is the response of /v1/digest.
type Digest struct {
	Self      store.Session        `json:"self"`
	Peers     []store.Session      `json:"peers"`
	Messages  []store.Message      `json:"messages"`
	Unread    int                  `json:"unread"`
	Resources []bus.ResourceStatus `json:"resources"`
	Notes     []store.Note         `json:"notes"`
	// Continuities are the open work queues the session is in or could join.
	Continuities []bus.ContinuityMine `json:"continuities"`
}

func (s *Server) digest(w http.ResponseWriter, r *http.Request) {
	var req DigestRequest
	if !decode(w, r, &req) {
		return
	}
	ctx := r.Context()
	var d Digest
	var err error
	if d.Self, err = s.svc.Session(ctx, req.Session); err != nil {
		writeErr(w, err)
		return
	}
	chs := req.Channels
	if len(chs) == 0 {
		chs = d.Self.Channels
	}
	seen := map[string]bool{req.Session: true}
	d.Peers = []store.Session{}
	for _, c := range chs {
		ps, err := s.svc.Who(ctx, c)
		if err != nil {
			writeErr(w, err)
			return
		}
		for _, p := range ps {
			if !seen[p.ID] {
				seen[p.ID] = true
				d.Peers = append(d.Peers, p)
			}
		}
	}
	msgs, err := s.svc.Read(ctx, bus.ReadRequest{Session: req.Session, Channels: chs, Limit: 500, SkipLeaseEvents: true, SkipPresenceEvents: true, SkipContinuityProgress: true})
	if err != nil {
		writeErr(w, err)
		return
	}
	d.Unread = len(msgs)
	max := req.MaxMessages
	if max <= 0 {
		max = 15
	}
	if len(msgs) > max {
		msgs = msgs[len(msgs)-max:]
	}
	d.Messages = msgs
	if d.Resources, err = s.svc.Status(ctx, ""); err != nil {
		writeErr(w, err)
		return
	}
	if d.Continuities, err = s.svc.ContinuityMineFor(ctx, req.Session); err != nil {
		writeErr(w, err)
		return
	}
	d.Notes = []store.Note{}
	for _, p := range req.NotePrefixes {
		ns, err := s.svc.NoteList(ctx, p, 50)
		if err != nil {
			writeErr(w, err)
			return
		}
		d.Notes = append(d.Notes, ns...)
	}
	writeJSON(w, http.StatusOK, d)
}
