package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/golang-jwt/jwt/v5"

	"quizbuzzer/internal/auth"
	"quizbuzzer/internal/hub"
	"quizbuzzer/internal/quiz"
)

const origin = "http://app.test"

type memStore struct{ n atomic.Int64 }

func (m *memStore) InsertTeam(_ context.Context, t *quiz.Team) error {
	t.ID = fmt.Sprintf("t%d", m.n.Add(1))
	return nil
}
func (*memStore) DeleteTeam(context.Context, string) error          { return nil }
func (*memStore) SaveSettings(context.Context, quiz.Settings) error { return nil }

func server(t *testing.T) *httptest.Server {
	t.Helper()
	h := hub.New(&memStore{})
	handler, err := New(h, nil, auth.New("admin", "pw", "secret"), origin)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	return s
}

func request(t *testing.T, method, url, body string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	r, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func login(t *testing.T, s *httptest.Server) string {
	t.Helper()
	res, body := request(t, "POST", s.URL+"/api/admin/login", `{"username":"admin","password":"pw"}`, nil)
	var out struct{ Token string }
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Token == "" {
		t.Fatalf("login failed: %d %s", res.StatusCode, body)
	}
	return out.Token
}

func dial(s *httptest.Server, query, from string) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(s.URL, "http")+"/ws?"+query,
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {from}}})
}

func open(t *testing.T, s *httptest.Server, query string) *websocket.Conn {
	t.Helper()
	c, _, err := dial(s, query, origin)
	if err != nil {
		t.Fatalf("dial %s: %v", query, err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func write(t *testing.T, c *websocket.Conn, msg string) {
	t.Helper()
	if err := c.Write(context.Background(), websocket.MessageText, []byte(msg)); err != nil {
		t.Fatal(err)
	}
}

// until reads messages until one of the given type satisfies ok.
func until(t *testing.T, c *websocket.Conn, typ string, ok func(json.RawMessage) bool) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", typ, err)
		}
		var m hub.Msg
		_ = json.Unmarshal(b, &m)
		if m.Type == typ && (ok == nil || ok(m.Data)) {
			return m.Data
		}
	}
}

func state(t *testing.T, c *websocket.Conn, ok func(hub.Snapshot) bool) (s hub.Snapshot) {
	t.Helper()
	until(t, c, "state", func(d json.RawMessage) bool {
		s = hub.Snapshot{}
		return json.Unmarshal(d, &s) == nil && ok(s)
	})
	return s
}

func TestAuthAndHTTPGuards(t *testing.T) {
	s := server(t)
	if res, body := request(t, "GET", s.URL+"/healthz", "", nil); res.StatusCode != 200 || body != "ok" {
		t.Fatal("healthz")
	}
	tok := login(t, s)
	sign := func(secret string, exp time.Duration) string {
		x, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(exp))}).SignedString([]byte(secret))
		return x
	}
	for name, c := range map[string]struct {
		token string
		want  int
	}{
		"valid": {tok, 204}, "none": {"", 401}, "garbage": {"abc", 401}, "tampered": {tok + "x", 401},
		"wrong secret": {sign("other", time.Hour), 401}, "expired": {sign("secret", -time.Hour), 401},
	} {
		if res, _ := request(t, "GET", s.URL+"/api/admin/me", "", map[string]string{"Authorization": "Bearer " + c.token}); res.StatusCode != c.want {
			t.Errorf("%s token: got %d want %d", name, res.StatusCode, c.want)
		}
	}
	for body, want := range map[string]int{
		`{"username":"admin","password":"no"}`: 401, `{"username":"no","password":"pw"}`: 401, `not json`: 400,
	} {
		if res, _ := request(t, "POST", s.URL+"/api/admin/login", body, nil); res.StatusCode != want {
			t.Errorf("login %s: got %d want %d", body, res.StatusCode, want)
		}
	}
	request(t, "POST", s.URL+"/api/admin/login", `{}`, nil) // 5th attempt
	if res, _ := request(t, "POST", s.URL+"/api/admin/login", `{"username":"admin","password":"pw"}`, nil); res.StatusCode != 429 {
		t.Errorf("6th attempt in a minute: got %d want 429", res.StatusCode)
	}
	if res, _ := request(t, "OPTIONS", s.URL+"/api/admin/login", "", map[string]string{"Origin": origin}); res.Header.Get("Access-Control-Allow-Origin") != origin {
		t.Error("CORS missing for the allowed origin")
	}
	if res, _ := request(t, "OPTIONS", s.URL+"/api/admin/login", "", map[string]string{"Origin": "http://evil.test"}); res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS granted to a foreign origin")
	}
	for query, want := range map[string]int{"role=admin": 401, "role=admin&auth=bad": 401, "role=root": 400, "": 400} {
		if _, res, err := dial(s, query, origin); err == nil || res == nil || res.StatusCode != want {
			t.Errorf("ws %q should fail with %d (%v)", query, want, err)
		}
	}
	if _, _, err := dial(s, "role=team", "http://evil.test"); err == nil {
		t.Error("foreign origin opened a websocket")
	}
}

func TestFullGameOverWebSockets(t *testing.T) {
	s := server(t)
	admin := open(t, s, "role=admin&auth="+login(t, s))
	display := open(t, s, "role=display")

	var conns []*websocket.Conn
	var tokens []string
	for _, name := range []string{"Red", "Blue", "Green"} {
		c := open(t, s, "role=team")
		write(t, c, `{"type":"register","data":{"name":"`+name+`"}}`)
		var d struct{ Token string }
		_ = json.Unmarshal(until(t, c, "registered", nil), &d)
		conns, tokens = append(conns, c), append(tokens, d.Token)
	}
	dup := open(t, s, "role=team")
	write(t, dup, `{"type":"register","data":{"name":" r-e-d "}}`)
	until(t, dup, "error", nil)

	// junk, display and team messages must change nothing
	write(t, conns[0], `not json`)
	write(t, display, `{"type":"buzz"}`)
	write(t, display, `{"type":"remove_all_teams"}`)
	write(t, conns[0], `{"type":"remove_all_teams"}`)

	for n, i := range []int{2, 0, 1} { // Green, Red, Blue
		write(t, conns[i], `{"type":"buzz"}`)
		state(t, display, func(s hub.Snapshot) bool { return len(s.Order) == n+1 })
	}
	got := state(t, admin, func(s hub.Snapshot) bool { return len(s.Order) == 3 })
	if got.TeamCount != 3 || got.Order[0].Name != "Green" || got.Order[1].Name != "Red" || got.Order[2].Name != "Blue" {
		t.Fatalf("wrong order: %+v", got)
	}

	again := open(t, s, "role=team&token="+tokens[0]) // refresh
	me := state(t, again, func(s hub.Snapshot) bool { return s.You != nil })
	if me.You.Name != "Red" || me.You.Pos != 2 {
		t.Fatalf("reconnect lost state: %+v", me.You)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conns[0].Read(ctx); err != nil {
			break // old socket closed by the server
		}
	}
	if ctx.Err() != nil {
		t.Fatal("old connection was not replaced")
	}

	write(t, admin, `{"type":"reset_buzzer"}`)
	state(t, display, func(s hub.Snapshot) bool { return s.Round == 2 && len(s.Order) == 0 })
	write(t, again, `{"type":"buzz"}`)
	state(t, admin, func(s hub.Snapshot) bool { return len(s.Order) == 1 && s.Order[0].Name == "Red" })
}
