package hub

import (
	"encoding/json"
	"sort"
	"time"

	"quizbuzzer/internal/quiz"
)

type PublicQuestion struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`
	Body    string   `json:"body"`
	Options []string `json:"options,omitempty"`
	Points  int      `json:"points"`
	Number  int      `json:"number"`
	Total   int      `json:"total"`
}

type ScoreRow struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Score int    `json:"score"`
}

type You struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Members  []string `json:"members"`
	Score    int      `json:"score"`
	LockedMS int      `json:"locked_ms"` // remaining false-start lockout
	Answered bool     `json:"answered"`  // already answered wrong on this question
}

type Snapshot struct {
	Phase      Phase           `json:"phase"`
	Settings   quiz.Settings   `json:"settings"`
	TeamCount  int             `json:"team_count"`
	Question   *PublicQuestion `json:"question"`
	Buzzed     *ScoreRow       `json:"buzzed"`
	Queue      []ScoreRow      `json:"queue"` // teams waiting behind the current answerer
	LastJudge  *judgeResult    `json:"last_judge"`
	Reveal     map[string]any  `json:"reveal"`
	Scoreboard []ScoreRow      `json:"scoreboard"`
	You        *You            `json:"you"`
	// Admin only:
	Current   *quiz.Question  `json:"current,omitempty"`
	Questions []quiz.Question `json:"questions,omitempty"`
}

type AdminTeam struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Score   int      `json:"score"`
	Online  bool     `json:"online"`
}

func enc(typ string, data any) []byte {
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	b, _ := json.Marshal(Msg{Type: typ, Data: raw})
	return b
}

func (h *Hub) publicQuestion() *PublicQuestion {
	if h.cur == nil {
		return nil
	}
	n := 0
	for _, q := range h.questions {
		if q.OrderNo <= h.cur.OrderNo {
			n++
		}
	}
	return &PublicQuestion{h.cur.ID, h.cur.Type, h.cur.Body, h.cur.Options, h.cur.Points, n, len(h.questions)}
}

// revealData is only ever produced after the admin reveals.
func (h *Hub) revealData() map[string]any {
	return map[string]any{"correct_index": h.cur.CorrectIndex, "answer": h.cur.Answer}
}

func (h *Hub) scoreboard() []ScoreRow {
	rows := make([]ScoreRow, 0, len(h.teams))
	for _, t := range h.teams {
		rows = append(rows, ScoreRow{t.ID, t.Name, t.Score})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Score != rows[j].Score {
			return rows[i].Score > rows[j].Score
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

func (h *Hub) snapshot(c *Client) Snapshot {
	s := Snapshot{
		Phase: h.phase, Settings: h.settings, TeamCount: len(h.teams),
		Question: h.publicQuestion(), LastJudge: h.lastJudge, Scoreboard: h.scoreboard(), Queue: []ScoreRow{},
	}
	for _, id := range h.queue {
		if t := h.teams[id]; t != nil {
			s.Queue = append(s.Queue, ScoreRow{t.ID, t.Name, t.Score})
		}
	}
	if t := h.teams[h.buzzed]; t != nil {
		s.Buzzed = &ScoreRow{t.ID, t.Name, t.Score}
	}
	if h.revealed && h.cur != nil {
		s.Reveal = h.revealData()
	}
	if t := h.teams[c.teamID]; t != nil {
		y := &You{ID: t.ID, Name: t.Name, Members: t.Members, Score: t.Score, Answered: h.answered[t.ID]}
		if d := time.Until(h.lockout[t.ID]); d > 0 {
			y.LockedMS = int(d.Milliseconds())
		}
		s.You = y
	}
	if c.Role == RoleAdmin {
		s.Current, s.Questions = h.cur, h.questions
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
				rows = append(rows, AdminTeam{t.ID, t.Name, t.Members, t.Score, h.teamConn[t.ID] != nil})
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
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
