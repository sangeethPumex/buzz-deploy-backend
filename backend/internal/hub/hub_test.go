package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"quizbuzzer/internal/quiz"
)

type fakeStore struct {
	mu    sync.Mutex
	n     int
	logs  []quiz.BuzzLog
	games []quiz.GameRecord
}

func (f *fakeStore) InsertTeam(_ context.Context, t *quiz.Team) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	t.ID = fmt.Sprintf("team-%d", f.n)
	return nil
}
func (f *fakeStore) DeleteTeam(context.Context, string) error          { return nil }
func (f *fakeStore) SetScore(context.Context, string, int) error       { return nil }
func (f *fakeStore) ResetScores(context.Context) error                 { return nil }
func (f *fakeStore) SaveSettings(context.Context, quiz.Settings) error { return nil }
func (f *fakeStore) LogBuzz(_ context.Context, e quiz.BuzzLog) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, e)
	return nil
}

func (f *fakeStore) SaveGame(_ context.Context, g quiz.GameRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.games = append(f.games, g)
	return nil
}

type testClient struct {
	*Client
	closed atomic.Bool
}

func newClient(role Role) *testClient {
	tc := &testClient{}
	tc.Client = &Client{Role: role, Send: make(chan []byte, 256), Close: func() { tc.closed.Store(true) }}
	return tc
}

// messages drains everything queued for the client.
func (c *testClient) messages() []Msg {
	var out []Msg
	for {
		select {
		case b := <-c.Send:
			var m Msg
			_ = json.Unmarshal(b, &m)
			out = append(out, m)
		default:
			return out
		}
	}
}

func count(ms []Msg, typ string) int {
	n := 0
	for _, m := range ms {
		if m.Type == typ {
			n++
		}
	}
	return n
}

func send(h *Hub, c *testClient, typ string, data any) {
	b, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	h.Handle(c.Client, b)
}

func (h *Hub) phaseNow() Phase { h.mu.Lock(); defer h.mu.Unlock(); return h.phase }

func newGame(t *testing.T, maxTeams, armMS int) (*Hub, *testClient) {
	t.Helper()
	h := New(&fakeStore{})
	three := 1
	h.Load(nil, []quiz.Question{
		{ID: "q1", Type: "mcq", Body: "?", Options: []string{"a", "b"}, CorrectIndex: &three, Points: 10, ArmDelayMS: armMS, OrderNo: 1},
		{ID: "q2", Type: "text", Body: "second", Points: 5, ArmDelayMS: armMS, OrderNo: 2},
	}, quiz.Settings{MaxTeams: maxTeams, FalseStartPenaltyMS: 200, WrongPenalty: 3})
	admin := newClient(RoleAdmin)
	h.Connect(admin.Client, "")
	return h, admin
}

func joinTeam(t *testing.T, h *Hub, name string) (*testClient, string) {
	t.Helper()
	c := newClient(RoleTeam)
	h.Connect(c.Client, "")
	send(h, c, "register", map[string]any{"name": name, "members": []string{"x"}})
	for _, m := range c.messages() {
		if m.Type == "registered" {
			var d struct{ Token string }
			_ = json.Unmarshal(m.Data, &d)
			return c, d.Token
		}
	}
	t.Fatalf("team %q failed to register", name)
	return nil, ""
}

func waitPhase(t *testing.T, h *Hub, p Phase) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if h.phaseNow() == p {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("phase never became %s (is %s)", p, h.phaseNow())
}

func TestFirstBuzzWinsConcurrent(t *testing.T) {
	h, admin := newGame(t, 30, 20)
	var teams []*testClient
	for i := 0; i < 25; i++ {
		c, _ := joinTeam(t, h, fmt.Sprintf("team%d", i))
		teams = append(teams, c)
	}
	send(h, admin, "start", nil)
	waitPhase(t, h, Armed)
	for _, c := range teams {
		c.messages()
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, c := range teams {
		wg.Add(1)
		go func(c *testClient) {
			defer wg.Done()
			<-start
			send(h, c, "buzz", nil)
		}(c)
	}
	close(start)
	wg.Wait()

	winner := ""
	for _, c := range teams {
		ms := c.messages()
		if n := count(ms, "buzzed"); n != 1 {
			t.Fatalf("each client must see exactly one buzzed event, got %d", n)
		}
		for _, m := range ms {
			if m.Type == "buzzed" {
				var d struct {
					TeamID string `json:"team_id"`
				}
				_ = json.Unmarshal(m.Data, &d)
				if winner != "" && winner != d.TeamID {
					t.Fatalf("clients disagree on winner: %s vs %s", winner, d.TeamID)
				}
				winner = d.TeamID
			}
		}
	}
	if h.phaseNow() != Buzzed {
		t.Fatalf("phase = %s, want BUZZED", h.phaseNow())
	}
}

func TestArmingDelayAndFalseStart(t *testing.T) {
	h, admin := newGame(t, 5, 150)
	early, _ := joinTeam(t, h, "Early")
	other, _ := joinTeam(t, h, "Other")
	send(h, admin, "start", nil)

	if h.phaseNow() != Pending {
		t.Fatalf("want PENDING right after start, got %s", h.phaseNow())
	}
	early.messages()
	send(h, early, "buzz", nil) // before armed -> false start, must not win
	if h.phaseNow() != Pending {
		t.Fatal("a pending buzz must not win")
	}
	if count(early.messages(), "false_start") != 1 {
		t.Fatal("expected a false_start broadcast")
	}
	waitPhase(t, h, Armed)

	send(h, early, "buzz", nil) // still locked out (200ms penalty > remaining time)
	if h.phaseNow() != Armed {
		t.Fatal("locked-out team must not be able to buzz")
	}
	send(h, other, "buzz", nil)
	if h.phaseNow() != Buzzed {
		t.Fatalf("other team should win, phase=%s", h.phaseNow())
	}
}

func TestJudgeWrongReopenExcludesAnswered(t *testing.T) {
	h, admin := newGame(t, 5, 10)
	a, _ := joinTeam(t, h, "A")
	b, _ := joinTeam(t, h, "B")
	send(h, admin, "start", nil)
	waitPhase(t, h, Armed)
	send(h, a, "buzz", nil)
	send(h, admin, "judge", map[string]any{"correct": false})
	send(h, admin, "reopen_buzzer", nil)
	if h.phaseNow() != Armed {
		t.Fatalf("want ARMED after reopen, got %s", h.phaseNow())
	}
	send(h, a, "buzz", nil) // already answered
	if h.phaseNow() != Armed {
		t.Fatal("team that answered wrong must stay excluded")
	}
	send(h, b, "buzz", nil)
	send(h, admin, "judge", map[string]any{"correct": true})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.teams["team-1"].Score != -3 || h.teams["team-2"].Score != 10 {
		t.Fatalf("scores wrong: %d %d", h.teams["team-1"].Score, h.teams["team-2"].Score)
	}
}

func TestReconnectToken(t *testing.T) {
	h, _ := newGame(t, 5, 10)
	first, token := joinTeam(t, h, "Reco")

	second := newClient(RoleTeam)
	h.Connect(second.Client, token)
	if !first.closed.Load() {
		t.Fatal("old connection should be replaced")
	}
	var snap struct{ You *You }
	for _, m := range second.messages() {
		if m.Type == "state" {
			_ = json.Unmarshal(m.Data, &snap)
		}
	}
	if snap.You == nil || snap.You.Name != "Reco" {
		t.Fatalf("reconnect should restore the team slot, got %+v", snap.You)
	}

	bad := newClient(RoleTeam)
	h.Connect(bad.Client, "not-a-real-token")
	for _, m := range bad.messages() {
		if m.Type == "state" {
			snap.You = nil
			_ = json.Unmarshal(m.Data, &snap)
			if snap.You != nil {
				t.Fatal("invalid token must be treated as a new visitor")
			}
		}
	}
}

func TestDuplicateNameAndMaxTeams(t *testing.T) {
	h, _ := newGame(t, 2, 10)
	joinTeam(t, h, "Red Team")

	dup := newClient(RoleTeam)
	h.Connect(dup.Client, "")
	send(h, dup, "register", map[string]any{"name": "  red   TEAM ", "members": []string{"x"}})
	if count(dup.messages(), "error") != 1 {
		t.Fatal("case-insensitive duplicate name must be rejected")
	}

	joinTeam(t, h, "Blue")
	full := newClient(RoleTeam)
	h.Connect(full.Client, "")
	send(h, full, "register", map[string]any{"name": "Green", "members": []string{"x"}})
	if count(full.messages(), "error") != 1 {
		t.Fatal("registration must close when max_teams is reached")
	}
}

func TestAnswerNeverLeaksBeforeReveal(t *testing.T) {
	h, admin := newGame(t, 5, 10)
	team, _ := joinTeam(t, h, "Spy")
	send(h, admin, "start", nil)
	for _, m := range team.messages() {
		if (m.Type == "question" || m.Type == "state") && (json.Valid(m.Data)) {
			var d map[string]any
			_ = json.Unmarshal(m.Data, &d)
			if q, ok := d["question"].(map[string]any); ok {
				if _, leak := q["correct_index"]; leak {
					t.Fatal("correct_index leaked to team")
				}
			}
			if _, leak := d["correct_index"]; leak {
				t.Fatal("correct_index leaked to team")
			}
			if d["current"] != nil || d["reveal"] != nil {
				t.Fatal("admin/reveal data leaked to team")
			}
		}
	}
}

func TestGameSavedWhenEnded(t *testing.T) {
	fs := &fakeStore{}
	h := New(fs)
	h.Load(nil, []quiz.Question{{ID: "q1", Type: "text", Body: "?", Points: 7, ArmDelayMS: 5, OrderNo: 1}}, quiz.Settings{MaxTeams: 3})
	admin := newClient(RoleAdmin)
	h.Connect(admin.Client, "")
	a, _ := joinTeam(t, h, "Ace")
	joinTeam(t, h, "Bob")
	send(h, admin, "start", nil)
	waitPhase(t, h, Armed)
	send(h, a, "buzz", nil)
	send(h, admin, "judge", map[string]any{"correct": true})
	send(h, admin, "next", nil)       // no questions left -> ENDED
	send(h, admin, "reset_game", nil) // must not save a second record
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.games) != 1 || fs.games[0].Winner != "Ace" || !fs.games[0].Finished || fs.games[0].Results[0].Score != 7 {
		t.Fatalf("unexpected game records: %+v", fs.games)
	}
}

func TestLateBuzzesQueueInOrderAndPassNext(t *testing.T) {
	h, admin := newGame(t, 5, 10)
	a, _ := joinTeam(t, h, "A")
	b, _ := joinTeam(t, h, "B")
	c, _ := joinTeam(t, h, "C")
	send(h, admin, "start", nil)
	waitPhase(t, h, Armed)
	send(h, b, "buzz", nil) // winner
	send(h, c, "buzz", nil)
	send(h, a, "buzz", nil)
	send(h, c, "buzz", nil) // duplicate ignored
	h.mu.Lock()
	if h.buzzed != "team-2" || len(h.queue) != 2 || h.queue[0] != "team-3" || h.queue[1] != "team-1" {
		t.Fatalf("bad order: winner=%s queue=%v", h.buzzed, h.queue)
	}
	h.mu.Unlock()
	send(h, admin, "pass_next", nil) // not judged yet: rejected
	if h.phaseNow() != Buzzed {
		t.Fatal("pass_next must be rejected before a wrong judgement")
	}
	send(h, admin, "judge", map[string]any{"correct": false})
	send(h, admin, "pass_next", nil)
	h.mu.Lock()
	if h.phase != Buzzed || h.buzzed != "team-3" || len(h.queue) != 1 {
		t.Fatalf("want C answering with A waiting, got phase=%s buzzed=%s queue=%v", h.phase, h.buzzed, h.queue)
	}
	h.mu.Unlock()
	send(h, admin, "judge", map[string]any{"correct": true})
	send(h, admin, "pass_next", nil) // correct: no passing
	if h.phaseNow() != Judged {
		t.Fatal("must stay judged after a correct answer")
	}
}

func TestEndGameShowsFinalScoresToEveryone(t *testing.T) {
	h, admin := newGame(t, 5, 10)
	a, _ := joinTeam(t, h, "A")
	send(h, admin, "end_game", nil) // lobby: rejected
	if h.phaseNow() != Lobby {
		t.Fatal("cannot end a game that has not started")
	}
	send(h, admin, "start", nil)
	waitPhase(t, h, Armed)
	send(h, a, "buzz", nil)
	send(h, admin, "judge", map[string]any{"correct": true})
	a.messages()
	send(h, admin, "end_game", nil)
	if h.phaseNow() != Ended {
		t.Fatalf("want ENDED, got %s", h.phaseNow())
	}
	var st struct {
		Phase      Phase
		Scoreboard []ScoreRow
	}
	for _, m := range a.messages() {
		if m.Type == "state" {
			_ = json.Unmarshal(m.Data, &st)
		}
	}
	if st.Phase != Ended || len(st.Scoreboard) != 1 || st.Scoreboard[0].Score != 10 {
		t.Fatalf("team did not receive final state: %+v", st)
	}
}
