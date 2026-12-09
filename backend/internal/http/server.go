// Package http wires the REST routes and the WebSocket endpoint.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"quizbuzzer/internal/auth"
	"quizbuzzer/internal/hub"
	"quizbuzzer/internal/quiz"
	"quizbuzzer/internal/store"
)

type Server struct {
	hub           *hub.Hub
	store         *store.Store
	auth          *auth.Auth
	allowedOrigin string
	originHost    string
}

func New(h *hub.Hub, st *store.Store, a *auth.Auth, allowedOrigin string) (http.Handler, error) {
	u, err := url.Parse(allowedOrigin)
	if err != nil || u.Host == "" {
		return nil, errors.New("ALLOWED_ORIGIN must be a full URL like https://app.example.com")
	}
	s := &Server{h, st, a, allowedOrigin, u.Host}
	r := chi.NewRouter()
	r.Use(middleware.RealIP, middleware.Recoverer, s.cors)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	r.Get("/ws", s.ws)
	r.Route("/api/admin", func(r chi.Router) {
		r.Post("/login", a.Login)
		r.Group(func(r chi.Router) {
			r.Use(a.Require)
			r.Get("/questions", s.listQuestions)
			r.Post("/questions", s.saveQuestion)
			r.Post("/questions/import", s.importQuestions)
			r.Post("/questions/reorder", s.reorder)
			r.Put("/questions/{id}", s.saveQuestion)
			r.Delete("/questions/{id}", s.deleteQuestion)
			r.Get("/games", s.listGames)
			r.Get("/settings", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, h.Settings()) })
			r.Put("/settings", s.putSettings)
		})
	})
	return r, nil
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") == s.allowedOrigin {
			hd := w.Header()
			hd.Set("Access-Control-Allow-Origin", s.allowedOrigin)
			hd.Set("Access-Control-Allow-Credentials", "true")
			hd.Set("Access-Control-Allow-Headers", "Content-Type")
			hd.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			hd.Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

// refresh pushes the question list into the hub so the live game and admin UI see edits.
func (s *Server) refresh(w http.ResponseWriter, r *http.Request) bool {
	qs, err := s.store.ListQuestions(r.Context())
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return false
	}
	s.hub.SetQuestions(qs)
	return true
}

func (s *Server) listQuestions(w http.ResponseWriter, r *http.Request) {
	qs, err := s.store.ListQuestions(r.Context())
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, 200, qs)
}

func (s *Server) listGames(w http.ResponseWriter, r *http.Request) {
	gs, err := s.store.ListGames(r.Context())
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, 200, gs)
}

// saveQuestion handles POST (create) and PUT /{id} (update).
func (s *Server) saveQuestion(w http.ResponseWriter, r *http.Request) {
	var q quiz.Question
	if !decode(w, r, &q) {
		return
	}
	if err := q.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	var out quiz.Question
	var err error
	if id := chi.URLParam(r, "id"); id != "" {
		q.ID = id
		out, err = s.store.UpdateQuestion(r.Context(), q)
	} else {
		out, err = s.store.CreateQuestion(r.Context(), q)
	}
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if s.refresh(w, r) {
		writeJSON(w, 200, out)
	}
}

// importQuestions takes a raw CSV body; it is all-or-nothing and reports every bad row.
func (s *Server) importQuestions(w http.ResponseWriter, r *http.Request) {
	qs, errs := quiz.ParseCSV(http.MaxBytesReader(w, r.Body, 1<<20))
	if len(errs) > 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"errors": errs})
		return
	}
	if err := s.store.CreateQuestions(r.Context(), qs); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if s.refresh(w, r) {
		writeJSON(w, 200, map[string]int{"imported": len(qs)})
	}
}

func (s *Server) deleteQuestion(w http.ResponseWriter, r *http.Request) {
	if err := s.store.DeleteQuestion(r.Context(), chi.URLParam(r, "id")); errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if s.refresh(w, r) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) reorder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &in) {
		return
	}
	if err := s.store.ReorderQuestions(r.Context(), in.IDs); err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	if s.refresh(w, r) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	var in quiz.Settings
	if !decode(w, r, &in) {
		return
	}
	if err := s.hub.UpdateSettings(in); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	writeJSON(w, 200, in)
}

// ---- WebSocket ----

func (s *Server) ws(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	role := hub.Role(q.Get("role"))
	switch role {
	case hub.RoleTeam, hub.RoleDisplay:
	case hub.RoleAdmin:
		if !s.auth.Valid(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	default:
		http.Error(w, "bad role", http.StatusBadRequest)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{s.originHost}})
	if err != nil {
		return
	}
	conn.SetReadLimit(16 << 10)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	c := &hub.Client{Role: role, Send: make(chan []byte, 64)}
	c.Close = func() { cancel(); go conn.Close(websocket.StatusPolicyViolation, "replaced or too slow") }
	s.hub.Connect(c, q.Get("token"))
	defer s.hub.Disconnect(c)

	go func() { // writer + 20s keepalive (needed behind nginx/ALB)
		defer cancel()
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-c.Send:
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Write(wctx, websocket.MessageText, b)
				wcancel()
				if err != nil {
					return
				}
			case <-tick.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			conn.Close(websocket.StatusNormalClosure, "")
			return
		}
		s.hub.Handle(c, data)
	}
}
