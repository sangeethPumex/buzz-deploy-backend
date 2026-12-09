// Package auth implements env-credential admin login with a signed JWT sent as a bearer token.
// set
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	tokenTTL = 12 * time.Hour
)

type Auth struct {
	user, pass [32]byte
	secret     []byte
	mu         sync.Mutex
	attempts   map[string][]time.Time
}

func New(username, password, secret string) *Auth {
	return &Auth{user: sha256.Sum256([]byte(username)), pass: sha256.Sum256([]byte(password)),
		secret: []byte(secret), attempts: map[string][]time.Time{}}
}

// allow permits 5 login attempts per minute per IP.
func (a *Auth) allow(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoff := time.Now().Add(-time.Minute)
	recent := a.attempts[ip][:0]
	for _, t := range a.attempts[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= 5 {
		a.attempts[ip] = recent
		return false
	}
	a.attempts[ip] = append(recent, time.Now())
	return true
}

func (a *Auth) Login(w http.ResponseWriter, r *http.Request) {
	if !a.allow(r.RemoteAddr) { // RealIP middleware rewrites RemoteAddr to the client IP
		http.Error(w, "too many attempts, try again in a minute", http.StatusTooManyRequests)
		return
	}
	var in struct{ Username, Password string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	u, p := sha256.Sum256([]byte(in.Username)), sha256.Sum256([]byte(in.Password))
	// Both compared unconditionally so timing does not reveal which field was wrong.
	okU, okP := subtle.ConstantTimeCompare(u[:], a.user[:]), subtle.ConstantTimeCompare(p[:], a.pass[:])
	if okU&okP != 1 {
		http.Error(w, "invalid credentials", http.StatusUnauthorized)
		return
	}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject: "admin", IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(tokenTTL)),
	}).SignedString(a.secret)
	if err != nil {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"token": tok})
}

func (a *Auth) Valid(r *http.Request) bool {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		tok = r.URL.Query().Get("auth") // browsers cannot set headers on a WebSocket
	}
	t, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return a.secret, nil }, jwt.WithValidMethods([]string{"HS256"}))
	return err == nil && t.Valid
}

func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Valid(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
