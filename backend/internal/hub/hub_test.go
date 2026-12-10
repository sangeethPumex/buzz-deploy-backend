package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"quizbuzzer/internal/quiz"
)

type fakeStore struct {
	mu sync.Mutex
	n  int
}

func (f *fakeStore) InsertTeam(_ context.Context, t *quiz.Team) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	t.ID = fmt.Sprintf("team-%d", f.n)
	return nil
}
func (f *fakeStore) DeleteTeam(context.Context, string) error          { return nil }
func (f *fakeStore) SaveSettings(context.Context, quiz.Settings) error { return nil }

type testClient struct {
	*Client
	closed atomic.Bool
}

func newClient(role Role) *testClient {
	tc := &testClient{}
	tc.Client = &Client{Role: role, Send: make(chan []byte, 1024), Close: func() { tc.closed.Store(true) }}
	return tc
}

// last returns the newest state snapshot queued for the client.
func (c *testClient) last(t *testing.T) Snapshot {
	t.Helper()
	var s Snapshot
	found := false
	for {
		select {
		case b := <-c.Send:
			var m Msg
			_ = json.Unmarshal(b, &m)
			if m.Type == "state" {
				s, found = Snapshot{}, true
				_ = json.Unmarshal(m.Data, &s)
			}
		default:
			if !found {
				t.Fatal("no state message received")
			}
			return s
		}
	}
}

func send(h *Hub, c *testClient, typ string, data any) {
	b, _ := json.Marshal(map[string]any{"type": typ, "data": data})
	h.Handle(c.Client, b)
}

func newHub(slots int) (*Hub, *testClient) {
	h := New(&fakeStore{})
	h.Load(nil, quiz.Settings{MaxTeams: slots})
	admin := newClient(RoleAdmin)
	h.Connect(admin.Client, "")
	return h, admin
}

func join(t *testing.T, h *Hub, name string) (*testClient, string, error) {
	t.Helper()
	c := newClient(RoleTeam)
	h.Connect(c.Client, "")
	send(h, c, "register", map[string]any{"name": name})
	for {
		select {
		case b := <-c.Send:
			var m Msg
			_ = json.Unmarshal(b, &m)
			switch m.Type {
			case "registered":
				var d struct{ Token string }
				_ = json.Unmarshal(m.Data, &d)
				return c, d.Token, nil
			case "error":
				var d struct{ Message string }
				_ = json.Unmarshal(m.Data, &d)
				return nil, "", fmt.Errorf("%s", d.Message)
			}
		default:
			t.Fatalf("no reply registering %q", name)
		}
	}
}

func mustJoin(t *testing.T, h *Hub, name string) *testClient {
	t.Helper()
	c, _, err := join(t, h, name)
	if err != nil {
		t.Fatalf("join %q: %v", name, err)
	}
	return c
}

func TestBuzzOrderIsArrivalOrderAndOncePerTeam(t *testing.T) {
	h, admin := newHub(5)
	a, b, c := mustJoin(t, h, "A"), mustJoin(t, h, "B"), mustJoin(t, h, "C")
	send(h, b, "buzz", nil)
	send(h, c, "buzz", nil)
	send(h, b, "buzz", nil) // second press ignored
	send(h, a, "buzz", nil)
	s := admin.last(t)
	if len(s.Order) != 3 || s.Order[0].Name != "B" || s.Order[1].Name != "C" || s.Order[2].Name != "A" {
		t.Fatalf("wrong order: %+v", s.Order)
	}
	if s.Order[0].GapMS != 0 || s.Order[1].GapMS < 0 || s.Order[2].GapMS < s.Order[1].GapMS {
		t.Fatalf("gaps must grow with arrival: %+v", s.Order)
	}
	if y := a.last(t).You; y == nil || !y.Buzzed || y.Pos != 3 {
		t.Fatalf("team A should see itself in 3rd place: %+v", y)
	}
}

func TestConcurrentBuzzesEachRecordedOnce(t *testing.T) {
	h, admin := newHub(40)
	var cs []*testClient
	for i := 0; i < 40; i++ {
		const letters = "abcdefghjkmnopqrstuvwxyz" // no i or l: those fold together by design
		cs = append(cs, mustJoin(t, h, fmt.Sprintf("Team %c%c", letters[i%24], letters[i/24])))
	}
	var wg sync.WaitGroup
	for _, c := range cs {
		wg.Add(2)
		for j := 0; j < 2; j++ {
			go func() { defer wg.Done(); send(h, c, "buzz", nil) }()
		}
	}
	wg.Wait()
	s := admin.last(t)
	seen := map[string]bool{}
	for _, e := range s.Order {
		if seen[e.ID] {
			t.Fatalf("team %s listed twice", e.Name)
		}
		seen[e.ID] = true
	}
	if len(s.Order) != 40 {
		t.Fatalf("want 40 buzzes, got %d", len(s.Order))
	}
}

func TestResetBuzzerStartsNewRound(t *testing.T) {
	h, admin := newHub(5)
	a := mustJoin(t, h, "A")
	send(h, a, "buzz", nil)
	send(h, admin, "reset_buzzer", nil)
	s := admin.last(t)
	if len(s.Order) != 0 || s.Round != 2 {
		t.Fatalf("reset should clear the order: %+v", s)
	}
	send(h, a, "buzz", nil)
	if len(admin.last(t).Order) != 1 {
		t.Fatal("team must be able to buzz again after reset")
	}
	send(h, a, "reset_buzzer", nil) // wrong role: ignored
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.order) != 1 || h.round != 2 {
		t.Fatal("only the admin may reset")
	}
}

func TestDuplicateTeamNamesIncludingLookalikes(t *testing.T) {
	h, _ := newHub(20)
	mustJoin(t, h, "Team A")
	for _, dup := range []string{"team a", "TEAM A", "  Team   A ", "TeamA", "Team-A", "team_a.", "T e a m A"} {
		if _, _, err := join(t, h, dup); err == nil {
			t.Fatalf("%q must be rejected as a duplicate of 'Team A'", dup)
		}
	}
	mustJoin(t, h, "Team 1")
	for _, dup := range []string{"Team I", "team l", "TEAM 1"} {
		if _, _, err := join(t, h, dup); err == nil {
			t.Fatalf("%q must be rejected as a lookalike of 'Team 1'", dup)
		}
	}
	mustJoin(t, h, "Team B") // genuinely different
	if _, _, err := join(t, h, "  ...  "); err == nil {
		t.Fatal("a name with no letters or digits must be rejected")
	}
}

func TestSlotsFillFreeAndReuse(t *testing.T) {
	h, admin := newHub(2)
	a, b := mustJoin(t, h, "A"), mustJoin(t, h, "B")
	if a.last(t).You.Slot != 1 || b.last(t).You.Slot != 2 {
		t.Fatal("slots must be handed out in order")
	}
	if _, _, err := join(t, h, "C"); err == nil {
		t.Fatal("registration must close when all slots are taken")
	}
	send(h, admin, "set_max_teams", map[string]any{"max": 3})
	c := mustJoin(t, h, "C")
	if c.last(t).You.Slot != 3 {
		t.Fatal("new slot should be usable right away")
	}
	send(h, admin, "set_max_teams", map[string]any{"max": 2}) // slot 3 is used: refused
	if admin.last(t).MaxTeams != 3 {
		t.Fatal("cannot shrink below a slot that is in use")
	}
	send(h, admin, "remove_team", map[string]any{"team_id": "team-1"})
	if !a.closed.Load() {
		t.Fatal("removed team must be disconnected")
	}
	d := mustJoin(t, h, "D")
	if d.last(t).You.Slot != 1 {
		t.Fatal("a freed slot must be reused")
	}
}

func TestRemovedTeamLeavesTheOrder(t *testing.T) {
	h, admin := newHub(3)
	a, b := mustJoin(t, h, "A"), mustJoin(t, h, "B")
	send(h, a, "buzz", nil)
	send(h, b, "buzz", nil)
	send(h, admin, "remove_team", map[string]any{"team_id": "team-1"})
	s := admin.last(t)
	if len(s.Order) != 1 || s.Order[0].Name != "B" || s.Order[0].Pos != 1 {
		t.Fatalf("order after removal: %+v", s.Order)
	}
}

func TestReconnectToken(t *testing.T) {
	h, _ := newHub(3)
	a, tok, err := join(t, h, "A")
	if err != nil {
		t.Fatal(err)
	}
	again := newClient(RoleTeam)
	h.Connect(again.Client, tok)
	if y := again.last(t).You; y == nil || y.Name != "A" || y.Slot != 1 {
		t.Fatalf("token should restore the team: %+v", y)
	}
	if !a.closed.Load() {
		t.Fatal("the old connection must be replaced")
	}
	bad := newClient(RoleTeam)
	h.Connect(bad.Client, "nope")
	if bad.last(t).You != nil {
		t.Fatal("invalid token must be treated as a new visitor")
	}
}

func TestNameLengthCountsCharactersNotBytes(t *testing.T) {
	h, _ := newHub(5)
	mustJoin(t, h, strings.Repeat("க", 40)) // 120 bytes, 40 characters
	mustJoin(t, h, strings.Repeat("a", 40))
	for _, long := range []string{strings.Repeat("b", 41), strings.Repeat("ख", 41), ""} {
		if _, _, err := join(t, h, long); err == nil {
			t.Fatalf("%q must be rejected", long)
		}
	}
}

func TestLateBuzzFromRemovedTeamIsIgnored(t *testing.T) {
	h, admin := newHub(3)
	a, b := mustJoin(t, h, "A"), mustJoin(t, h, "B")
	send(h, admin, "remove_team", map[string]any{"team_id": "team-1"})
	send(h, a, "buzz", nil) // already in flight when the team was removed
	send(h, b, "buzz", nil)
	s := admin.last(t)
	if len(s.Order) != 1 || s.Order[0].Pos != 1 {
		t.Fatalf("ghost buzz in order: %+v", s.Order)
	}
}

func TestRemoveAllTeams(t *testing.T) {
	h, admin := newHub(5)
	a, b := mustJoin(t, h, "A"), mustJoin(t, h, "B")
	send(h, a, "buzz", nil)
	send(h, admin, "remove_all_teams", nil)
	s := admin.last(t)
	if s.TeamCount != 0 || len(s.Order) != 0 || !a.closed.Load() || !b.closed.Load() {
		t.Fatalf("remove all incomplete: %+v", s)
	}
	mustJoin(t, h, "A")
}
