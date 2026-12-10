// Package hub owns the single in-memory buzzer state. Everything is guarded by one mutex;
// the order of buzzes is the order they acquire that mutex on the server, never client time.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"quizbuzzer/internal/quiz"
)

type Role string

const (
	RoleTeam    Role = "team"
	RoleAdmin   Role = "admin"
	RoleDisplay Role = "display"
)

// Store is the persistence the hub needs. Memory is authoritative while running.
type Store interface {
	InsertTeam(ctx context.Context, t *quiz.Team) error // sets t.ID; returns quiz.ErrDuplicateName
	DeleteTeam(ctx context.Context, id string) error
	SaveSettings(ctx context.Context, s quiz.Settings) error
}

type Client struct {
	Role   Role
	Send   chan []byte
	Close  func() // must not block; called with the hub lock held
	teamID string
}

type Msg struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

type buzzEntry struct {
	teamID string
	at     time.Time // monotonic server arrival time
}

type Hub struct {
	mu       sync.Mutex
	store    Store
	settings quiz.Settings

	teams    map[string]*quiz.Team
	byHash   map[string]*quiz.Team
	clients  map[*Client]struct{}
	teamConn map[string]*Client

	order []buzzEntry // this round's buzzes, first to arrive first; one per team
	round int
}

func New(store Store) *Hub {
	return &Hub{
		store:    store,
		settings: quiz.Settings{MaxTeams: 10},
		teams:    map[string]*quiz.Team{},
		byHash:   map[string]*quiz.Team{},
		clients:  map[*Client]struct{}{},
		teamConn: map[string]*Client{},
		round:    1,
	}
}

// Load seeds state from the database at startup. Slots are numbered in registration order.
func (h *Hub) Load(teams []quiz.Team, s quiz.Settings) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range teams {
		t := teams[i]
		t.Slot = i + 1
		h.teams[t.ID], h.byHash[t.TokenHash] = &t, &t
	}
	h.settings = s
}

// ---- connections ----

func (h *Hub) Connect(c *Client, token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[c] = struct{}{}
	if c.Role == RoleTeam && token != "" {
		if t := h.byHash[quiz.HashToken(token)]; t != nil {
			h.attach(c, t)
		}
	}
	h.sendSnapshot(c)
	h.pushTeams()
}

func (h *Hub) Disconnect(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.drop(c)
	h.pushTeams()
}

func (h *Hub) drop(c *Client) {
	delete(h.clients, c)
	if c.teamID != "" && h.teamConn[c.teamID] == c {
		delete(h.teamConn, c.teamID)
	}
}

// attach binds a connection to a team; a newer connection replaces the old one.
func (h *Hub) attach(c *Client, t *quiz.Team) {
	if old := h.teamConn[t.ID]; old != nil && old != c {
		h.drop(old)
		old.Close()
	}
	h.teamConn[t.ID], c.teamID = c, t.ID
}

// ---- inbound messages ----

func (h *Hub) Handle(c *Client, raw []byte) {
	var m Msg
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var err error
	switch c.Role {
	case RoleTeam:
		err = h.teamMsg(c, m)
	case RoleAdmin:
		err = h.adminMsg(m)
	}
	if err != nil {
		h.send(c, enc("error", map[string]string{"message": err.Error()}))
	}
}

func (h *Hub) teamMsg(c *Client, m Msg) error {
	switch m.Type {
	case "buzz":
		if h.teams[c.teamID] != nil { // a removed team may still have a buzz in flight
			h.buzz(c.teamID)
		}
	case "register":
		if c.teamID != "" {
			return errors.New("already registered")
		}
		var d struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(m.Data, &d) != nil {
			return errors.New("bad request")
		}
		return h.register(c, d.Name)
	}
	return nil
}

func (h *Hub) adminMsg(m Msg) error {
	var d struct {
		Max    int    `json:"max"`
		TeamID string `json:"team_id"`
	}
	if len(m.Data) > 0 && json.Unmarshal(m.Data, &d) != nil {
		return errors.New("bad request")
	}
	switch m.Type {
	case "set_max_teams":
		return h.setSlots(d.Max)
	case "reset_buzzer":
		h.order, h.round = nil, h.round+1
		h.pushState()
	case "remove_team":
		return h.removeTeam(d.TeamID)
	case "remove_all_teams":
		for id := range h.teams { // reuses removeTeam; stops at the first DB error
			if err := h.removeTeam(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- logic (all called with h.mu held) ----

// buzz is the hot path: it only touches memory. A team can buzz once per round.
func (h *Hub) buzz(teamID string) {
	for _, e := range h.order {
		if e.teamID == teamID {
			return
		}
	}
	h.order = append(h.order, buzzEntry{teamID, time.Now()})
	h.pushState()
}

func (h *Hub) setSlots(n int) error {
	s := h.settings
	s.MaxTeams = n
	if err := s.Validate(); err != nil {
		return err
	}
	for _, t := range h.teams {
		if t.Slot > n {
			return fmt.Errorf("slot %d is in use by %q; remove that team first", t.Slot, t.Name)
		}
	}
	if err := h.store.SaveSettings(context.Background(), s); err != nil {
		return errors.New("could not save slots")
	}
	h.settings = s
	h.pushState()
	return nil
}

func (h *Hub) freeSlot() int {
	used := map[int]bool{}
	for _, t := range h.teams {
		used[t.Slot] = true
	}
	for n := 1; n <= h.settings.MaxTeams; n++ {
		if !used[n] {
			return n
		}
	}
	return 0
}

func (h *Hub) register(c *Client, name string) error {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || utf8.RuneCountInString(name) > 40 {
		return errors.New("team name must be 1-40 characters")
	}
	norm := quiz.NormName(name)
	if norm == "" {
		return errors.New("team name must contain letters or numbers")
	}
	slot := h.freeSlot()
	if slot == 0 {
		return errors.New("registration is closed: all team slots are full")
	}
	for _, t := range h.teams { // recomputed, so names saved under an older rule still collide
		if quiz.NormName(t.Name) == norm {
			return quiz.ErrDuplicateName
		}
	}
	raw, hash, err := quiz.NewToken()
	if err != nil {
		return errors.New("could not create token")
	}
	t := &quiz.Team{Name: name, NameNorm: norm, Members: []string{}, TokenHash: hash, Slot: slot}
	if err := h.store.InsertTeam(context.Background(), t); err != nil {
		if errors.Is(err, quiz.ErrDuplicateName) {
			return err
		}
		return errors.New("could not register team")
	}
	h.teams[t.ID], h.byHash[hash] = t, t
	h.attach(c, t)
	h.send(c, enc("registered", map[string]string{"team_id": t.ID, "token": raw, "name": t.Name}))
	h.pushState()
	return nil
}

func (h *Hub) removeTeam(id string) error {
	t := h.teams[id]
	if t == nil {
		return errors.New("unknown team")
	}
	if err := h.store.DeleteTeam(context.Background(), id); err != nil {
		return errors.New("could not remove team")
	}
	delete(h.teams, id)
	delete(h.byHash, t.TokenHash)
	for i, e := range h.order {
		if e.teamID == id {
			h.order = append(h.order[:i], h.order[i+1:]...)
			break
		}
	}
	if c := h.teamConn[id]; c != nil {
		h.drop(c)
		c.Close()
	}
	h.pushState()
	return nil
}
