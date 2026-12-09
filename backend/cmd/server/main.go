package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"quizbuzzer/internal/auth"
	apphttp "quizbuzzer/internal/http"
	"quizbuzzer/internal/hub"
	"quizbuzzer/internal/store"
)

// loadDotEnv reads KEY=VALUE lines from .env for local dev; real env vars win.
func loadDotEnv() {
	b, err := os.ReadFile(".env")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if os.Getenv(k) == "" {
			os.Setenv(strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
}

func must(key string) string {
	v := os.Getenv(key)
	if v == "" {
		log.Fatalf("missing required env var %s", key)
	}
	return v
}

func main() {
	loadDotEnv()
	dbURL, user, pass, secret, origin := must("DATABASE_URL"), must("ADMIN_USERNAME"), must("ADMIN_PASSWORD"), must("JWT_SECRET"), must("ALLOWED_ORIGIN")
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	if err := store.Migrate(dbURL); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	ctx := context.Background()
	st, err := store.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer st.Close()

	teams, err := st.LoadTeams(ctx)
	if err != nil {
		log.Fatal(err)
	}
	qs, err := st.ListQuestions(ctx)
	if err != nil {
		log.Fatal(err)
	}
	settings, err := st.LoadSettings(ctx)
	if err != nil {
		log.Fatal(err)
	}
	h := hub.New(st)
	h.Load(teams, qs, settings)

	handler, err := apphttp.New(h, st, auth.New(user, pass, secret, os.Getenv("COOKIE_INSECURE") == "true"), origin)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: ":" + port, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("listening on :%s", port)
	log.Fatal(srv.ListenAndServe())
}
