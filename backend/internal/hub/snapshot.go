package hub

import (
	"encoding/json"
	"sort"
)

type TeamRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slot int    `json:"slot"`
}

// BuzzEntry is one line of the round's buzz order. GapMS is how long after the first buzz it arrived at the server.
type BuzzEntry struct {
	Pos   int     `json:"pos"`
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Slot  int     `json:"slot"`
	GapMS float64 `json:"gap_ms"`
}

type You struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Slot   int    `json:"slot"`
	Buzzed bool   `json:"buzzed"`
	Pos    int    `json:"pos"` // 1-based place in this round's order, 0 if not buzzed yet
}

type Snapshot struct {
	MaxTeams  int         `json:"max_teams"`
	TeamCount int         `json:"team_count"`
	Round     int         `json:"round"`
	Teams     []TeamRef   `json:"teams"`
	Order     []BuzzEntry `json:"order"`
	You       *You        `json:"you"`
}

type AdminTeam struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Slot   int    `json:"slot"`
	Online bool   `json:"online"`
}

func enc(typ string, data any) []byte {
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	b, _ := json.Marshal(Msg{Type: typ, Data: raw})
	return b
}

func (h *Hub) snapshot(c *Client) Snapshot {
	s := Snapshot{
		MaxTeams: h.settings.MaxTeams, TeamCount: len(h.teams), Round: h.round,
		Teams: make([]TeamRef, 0, len(h.teams)), Order: make([]BuzzEntry, 0, len(h.order)),
	}
	for _, t := range h.teams {
		s.Teams = append(s.Teams, TeamRef{t.ID, t.Name, t.Slot})
	}
	sort.Slice(s.Teams, func(i, j int) bool { return s.Teams[i].Slot < s.Teams[j].Slot })
	for i, e := range h.order {
		if t := h.teams[e.teamID]; t != nil {
			gap := float64(e.at.Sub(h.order[0].at).Microseconds()) / 1000
			s.Order = append(s.Order, BuzzEntry{i + 1, t.ID, t.Name, t.Slot, gap})
		}
	}
	if t := h.teams[c.teamID]; t != nil {
		y := &You{ID: t.ID, Name: t.Name, Slot: t.Slot}
		for i, e := range h.order {
			if e.teamID == t.ID {
				y.Buzzed, y.Pos = true, i+1
			}
		}
		s.You = y
	}
	return s
}

func (h *Hub) sendSnapshot(c *Client) { h.send(c, enc("state", h.snapshot(c))) }

// pushState sends every client its own snapshot (and the roster to admins).
func (h *Hub) pushState() {
	for c := range h.clients {
		h.sendSnapshot(c)
	}
	h.pushTeams()
}

func (h *Hub) pushTeams() {
	var b []byte
	for c := range h.clients {
		if c.Role != RoleAdmin {
			continue
		}
		if b == nil {
			rows := make([]AdminTeam, 0, len(h.teams))
			for _, t := range h.teams {
				rows = append(rows, AdminTeam{t.ID, t.Name, t.Slot, h.teamConn[t.ID] != nil})
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Slot < rows[j].Slot })
			b = enc("teams", rows)
		}
		h.send(c, b)
	}
}

func (h *Hub) broadcast(b []byte) {
	for c := range h.clients {
		h.send(c, b)
	}
}

// send never blocks: a client that cannot keep up is dropped and reconnects.
func (h *Hub) send(c *Client, b []byte) {
	select {
	case c.Send <- b:
	default:
		h.drop(c)
		c.Close()
	}
}
