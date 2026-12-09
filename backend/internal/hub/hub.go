// Package hub owns the single in-memory game state. Everything is guarded by one mutex;
// the server decides the winner by arrival order under that mutex, never by client time.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"quizbuzzer/internal/quiz"
)

type Phase string

const (
	Lobby   Phase = "LOBBY"
	Pending Phase = "QUESTION_PENDING"
	Armed   Phase = "ARMED"
	Buzzed  Phase = "BUZZED"
	Judged  Phase = "JUDGED"
	Ended   Phase = "ENDED"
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
	SetScore(ctx context.Context, id string, score int) error
	ResetScores(ctx context.Context) error
	SaveSettings(ctx context.Context, s quiz.Settings) error
	LogBuzz(ctx context.Context, e quiz.BuzzLog) error
	SaveGame(ctx context.Context, g quiz.GameRecord) error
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

type judgeResult struct {
	TeamID  string `json:"team_id"`
	Correct bool   `json:"correct"`
	Delta   int    `json:"delta"`
}

type Hub struct {
	mu       sync.Mutex
	store    Store
	settings quiz.Settings

	teams     map[string]*quiz.Team
	byHash    map[string]*quiz.Team
	questions []quiz.Question // sorted by OrderNo
	clients   map[*Client]struct{}
	teamConn  map[string]*Client

	phase     Phase
	cur       *quiz.Question
	lastOrder int
	buzzed    string
	queue     []string // teams that buzzed after the winner, in server arrival order
	lockout   map[string]time.Time
	answered  map[string]bool
	revealed  bool
	lastJudge *judgeResult
	gen       int
	timer     *time.Timer
	startedAt time.Time

	logCh chan quiz.BuzzLog
}

func New(store Store) *Hub {
	h := &Hub{
		store:     store,
		settings:  quiz.Settings{MaxTeams: 10, FalseStartPenaltyMS: 3000},
		teams:     map[string]*quiz.Team{},
		byHash:    map[string]*quiz.Team{},
		clients:   map[*Client]struct{}{},
		teamConn:  map[string]*Client{},
		phase:     Lobby,
		lastOrder: math.MinInt,
		lockout:   map[string]time.Time{},
		answered:  map[string]bool{},
		logCh:     make(chan quiz.BuzzLog, 512),
	}
	go h.logWorker()
	return h
}

// Load seeds state from the database at startup.
func (h *Hub) Load(teams []quiz.Team, qs []quiz.Question, s quiz.Settings) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range teams {
		t := teams[i]
		h.teams[t.ID], h.byHash[t.TokenHash] = &t, &t
	}
	h.settings = s
	h.setQuestions(qs)
}

func (h *Hub) SetQuestions(qs []quiz.Question) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setQuestions(qs)
	h.pushState()
}

func (h *Hub) setQuestions(qs []quiz.Question) {
	h.questions = append([]quiz.Question(nil), qs...)
	sort.Slice(h.questions, func(i, j int) bool { return h.questions[i].OrderNo < h.questions[j].OrderNo })
}

func (h *Hub) Settings() quiz.Settings {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.settings
}

func (h *Hub) UpdateSettings(s quiz.Settings) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.updateSettings(s)
}

func (h *Hub) updateSettings(s quiz.Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.MaxTeams < len(h.teams) {
		return fmt.Errorf("max_teams cannot be below the %d teams already registered", len(h.teams))
	}
	if err := h.store.SaveSettings(ctx5(), s); err != nil {
		return errors.New("could not save settings")
	}
	h.settings = s
	h.pushState()
	return nil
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
		if c.teamID != "" {
			h.buzz(c.teamID)
		}
	case "register":
		if c.teamID != "" {
			return errors.New("already registered")
		}
		var d struct {
			Name    string   `json:"name"`
			Members []string `json:"members"`
		}
		if json.Unmarshal(m.Data, &d) != nil {
			return errors.New("bad request")
		}
		return h.register(c, d.Name, d.Members)
	}
	return nil
}

func (h *Hub) adminMsg(m Msg) error {
	var d struct {
		Max     int    `json:"max"`
		Correct bool   `json:"correct"`
		TeamID  string `json:"team_id"`
		Delta   int    `json:"delta"`
	}
	if len(m.Data) > 0 && json.Unmarshal(m.Data, &d) != nil {
		return errors.New("bad request")
	}
	switch m.Type {
	case "set_max_teams":
		s := h.settings
		s.MaxTeams = d.Max
		return h.updateSettings(s)
	case "start":
		if h.phase != Lobby {
			return errors.New("game already started")
		}
		return h.next()
	case "next":
		if h.phase == Lobby || h.phase == Ended {
			return errors.New("nothing to advance")
		}
		return h.next()
	case "end_game":
		if h.phase == Lobby || h.phase == Ended {
			return errors.New("no game in progress")
		}
		h.endGame()
		return nil
	case "judge":
		return h.judge(d.Correct)
	case "reopen_buzzer":
		return h.reopen()
	case "pass_next":
		return h.passNext()
	case "reveal":
		if h.cur == nil {
			return errors.New("no active question")
		}
		h.revealed = true
		h.broadcast(enc("reveal", h.revealData()))
		h.pushState()
	case "adjust_score":
		t := h.teams[d.TeamID]
		if t == nil {
			return errors.New("unknown team")
		}
		return h.setScore(t, t.Score+d.Delta)
	case "remove_team":
		return h.removeTeam(d.TeamID)
	case "reset_game":
		return h.reset()
	}
	return nil
}

// ---- game logic (all called with h.mu held) ----

func (h *Hub) register(c *Client, name string, members []string) error {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len(name) > 40 {
		return errors.New("team name must be 1-40 characters")
	}
	var clean []string
	for _, m := range members {
		if m = strings.TrimSpace(m); m != "" {
			clean = append(clean, m)
		}
	}
	if len(clean) == 0 || len(clean) > 10 {
		return errors.New("add 1 to 10 team members")
	}
	for _, m := range clean {
		if len(m) > 40 {
			return errors.New("member names must be at most 40 characters")
		}
	}
	if len(h.teams) >= h.settings.MaxTeams {
		return errors.New("registration is closed: all team slots are full")
	}
	norm := quiz.NormName(name)
	for _, t := range h.teams {
		if t.NameNorm == norm {
			return quiz.ErrDuplicateName
		}
	}
	raw, hash, err := quiz.NewToken()
	if err != nil {
		return errors.New("could not create token")
	}
	t := &quiz.Team{Name: name, NameNorm: norm, Members: clean, TokenHash: hash}
	if err := h.store.InsertTeam(ctx5(), t); err != nil {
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

// next loads the following question by order_no (or ends the game) and starts the arming delay.
func (h *Hub) next() error {
	var q *quiz.Question
	for i := range h.questions {
		if h.questions[i].OrderNo > h.lastOrder {
			cp := h.questions[i]
			q = &cp
			break
		}
	}
	h.stopTimer()
	h.buzzed, h.queue, h.revealed, h.lastJudge = "", nil, false, nil
	h.lockout, h.answered = map[string]time.Time{}, map[string]bool{}
	if q == nil {
		if h.lastOrder == math.MinInt {
			return errors.New("add at least one question first")
		}
		h.endGame()
		return nil
	}
	if h.phase == Lobby {
		h.startedAt = time.Now()
	}
	h.cur, h.lastOrder, h.phase = q, q.OrderNo, Pending
	gen := h.gen
	h.timer = time.AfterFunc(time.Duration(q.ArmDelayMS)*time.Millisecond, func() { h.arm(gen) })
	h.broadcast(enc("question", h.publicQuestion()))
	h.pushState()
	return nil
}

// endGame finishes the game now (also used when the questions run out): saves the result and shows final scores to everyone.
func (h *Hub) endGame() {
	h.stopTimer()
	h.buzzed, h.queue, h.lastJudge = "", nil, nil
	h.phase, h.cur = Ended, nil
	h.saveGame(true)
	h.pushState()
}

func (h *Hub) stopTimer() {
	h.gen++ // invalidates any timer already firing
	if h.timer != nil {
		h.timer.Stop()
	}
}

func (h *Hub) arm(gen int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if gen != h.gen || h.phase != Pending {
		return
	}
	h.phase = Armed
	h.broadcast(enc("armed", nil))
	h.pushState()
}

// buzz is the hot path: it only touches memory; persistence is queued.
func (h *Hub) buzz(teamID string) {
	if h.answered[teamID] || h.cur == nil {
		return
	}
	now := time.Now()
	switch h.phase {
	case Armed:
		if now.Before(h.lockout[teamID]) {
			return
		}
		h.phase, h.buzzed = Buzzed, teamID
		h.queueLog(quiz.BuzzLog{QuestionID: h.cur.ID, TeamID: teamID, Kind: "buzz"})
		h.broadcast(enc("buzzed", map[string]string{"team_id": teamID, "name": h.teams[teamID].Name}))
		h.pushState()
	case Buzzed, Judged:
		// Late buzzes wait in line behind the current answerer; server arrival order is the line order.
		if h.phase == Judged && (h.lastJudge == nil || h.lastJudge.Correct) {
			return
		}
		if teamID == h.buzzed || h.queued(teamID) || now.Before(h.lockout[teamID]) {
			return
		}
		h.queue = append(h.queue, teamID)
		h.queueLog(quiz.BuzzLog{QuestionID: h.cur.ID, TeamID: teamID, Kind: "buzz"})
		h.pushState()
	case Pending:
		p := h.settings.FalseStartPenaltyMS
		if p <= 0 || now.Before(h.lockout[teamID]) {
			return
		}
		h.lockout[teamID] = now.Add(time.Duration(p) * time.Millisecond)
		h.queueLog(quiz.BuzzLog{QuestionID: h.cur.ID, TeamID: teamID, Kind: "false_start"})
		h.broadcast(enc("false_start", map[string]any{"team_id": teamID, "name": h.teams[teamID].Name, "penalty_ms": p}))
		h.pushState()
	}
}

func (h *Hub) queued(id string) bool {
	for _, q := range h.queue {
		if q == id {
			return true
		}
	}
	return false
}

// promote makes the first still-eligible queued team the current answerer. False when none is left.
func (h *Hub) promote() bool {
	for len(h.queue) > 0 {
		id := h.queue[0]
		h.queue = h.queue[1:]
		if t := h.teams[id]; t != nil && !h.answered[id] {
			h.phase, h.buzzed, h.lastJudge = Buzzed, id, nil
			h.broadcast(enc("buzzed", map[string]string{"team_id": id, "name": t.Name}))
			return true
		}
	}
	return false
}

// passNext hands the question to the next team in line after a wrong answer.
func (h *Hub) passNext() error {
	if h.phase != Judged || h.lastJudge == nil || h.lastJudge.Correct {
		return errors.New("can only pass after a wrong answer")
	}
	if !h.promote() {
		return errors.New("no other team has buzzed")
	}
	h.pushState()
	return nil
}

func (h *Hub) judge(correct bool) error {
	if h.phase != Buzzed {
		return errors.New("nobody has buzzed")
	}
	t := h.teams[h.buzzed]
	if t == nil {
		return errors.New("buzzed team no longer exists")
	}
	delta := h.cur.Points
	if !correct {
		delta = -h.settings.WrongPenalty
	}
	if err := h.setScoreQuiet(t, t.Score+delta); err != nil {
		return err
	}
	h.phase = Judged
	h.lastJudge = &judgeResult{TeamID: t.ID, Correct: correct, Delta: delta}
	res := "wrong"
	if correct {
		res = "correct"
	} else {
		h.answered[t.ID] = true
	}
	h.queueLog(quiz.BuzzLog{QuestionID: h.cur.ID, TeamID: t.ID, Kind: "buzz", Result: res})
	h.broadcast(enc("judged", h.lastJudge))
	h.broadcast(enc("scoreboard", h.scoreboard()))
	if !correct && h.settings.ReopenAfterWrong && len(h.queue) == 0 {
		_ = h.reopen() // no-op error when nobody is left
	}
	h.pushState()
	return nil
}

func (h *Hub) reopen() error {
	if h.phase != Judged || h.lastJudge == nil || h.lastJudge.Correct {
		return errors.New("can only reopen after a wrong answer")
	}
	if len(h.answered) >= len(h.teams) {
		return errors.New("no teams left to answer")
	}
	h.stopTimer()
	h.phase, h.buzzed, h.queue, h.lastJudge = Armed, "", nil, nil
	h.broadcast(enc("armed", nil))
	h.pushState()
	return nil
}

func (h *Hub) setScore(t *quiz.Team, score int) error {
	if err := h.setScoreQuiet(t, score); err != nil {
		return err
	}
	h.broadcast(enc("scoreboard", h.scoreboard()))
	h.pushState()
	return nil
}

func (h *Hub) setScoreQuiet(t *quiz.Team, score int) error {
	if err := h.store.SetScore(ctx5(), t.ID, score); err != nil {
		return errors.New("could not save score")
	}
	t.Score = score
	return nil
}

func (h *Hub) removeTeam(id string) error {
	t := h.teams[id]
	if t == nil {
		return errors.New("unknown team")
	}
	if err := h.store.DeleteTeam(ctx5(), id); err != nil {
		return errors.New("could not remove team")
	}
	delete(h.teams, id)
	delete(h.byHash, t.TokenHash)
	if c := h.teamConn[id]; c != nil {
		h.drop(c)
		c.Close()
	}
	for i, q := range h.queue {
		if q == id {
			h.queue = append(h.queue[:i], h.queue[i+1:]...)
			break
		}
	}
	if h.buzzed == id && h.phase == Buzzed && !h.promote() {
		h.phase, h.buzzed = Armed, ""
		h.broadcast(enc("armed", nil))
	}
	h.pushState()
	return nil
}

func (h *Hub) reset() error {
	if h.phase != Lobby && h.phase != Ended { // an ended game was already saved
		h.saveGame(false)
	}
	if err := h.store.ResetScores(ctx5()); err != nil {
		return errors.New("could not reset scores")
	}
	h.stopTimer()
	for _, t := range h.teams {
		t.Score = 0
	}
	h.phase, h.cur, h.lastOrder, h.buzzed, h.queue, h.revealed, h.lastJudge = Lobby, nil, math.MinInt, "", nil, false, nil
	h.lockout, h.answered = map[string]time.Time{}, map[string]bool{}
	h.pushState()
	return nil
}

// ---- async buzz log ----

func (h *Hub) queueLog(e quiz.BuzzLog) {
	select {
	case h.logCh <- e:
	default: // never block the game on logging
	}
}

func (h *Hub) logWorker() {
	for e := range h.logCh {
		_ = h.store.LogBuzz(ctx5(), e)
	}
}

// ctx5 is the context for store calls; the store applies its own timeout.
func ctx5() context.Context { return context.Background() }

// saveGame records the final scoreboard. Called with the lock held; one-off, so a sync write is fine.
func (h *Hub) saveGame(finished bool) {
	g := quiz.GameRecord{StartedAt: h.startedAt, EndedAt: time.Now(), Finished: finished, Results: []quiz.TeamScore{}}
	rows := h.scoreboard()
	for _, r := range rows {
		g.Results = append(g.Results, quiz.TeamScore{Name: r.Name, Score: r.Score})
		if r.Score == rows[0].Score {
			if g.Winner != "" {
				g.Winner += ", "
			}
			g.Winner += r.Name
		}
	}
	_ = h.store.SaveGame(ctx5(), g)
}
