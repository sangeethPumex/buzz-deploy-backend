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
		r.Post("/logout", a.Logout)
		r.Group(func(r chi.Router) {
			r.Use(a.Require)
			r.Get("/me", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }) // auth probe for the admin UI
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
			hd.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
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
