// Package quiz holds the shared domain types and validation.
package quiz

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrDuplicateName = errors.New("team name already taken")

type Team struct {
	ID        string
	Name      string
	NameNorm  string
	Members   []string
	Score     int
	TokenHash string
}

type Question struct {
	ID           string   `json:"id"`
	Type         string   `json:"type"` // "text" | "mcq"
	Body         string   `json:"body"`
	Options      []string `json:"options,omitempty"`
	CorrectIndex *int     `json:"correct_index,omitempty"`
	Answer       string   `json:"answer,omitempty"`
	Points       int      `json:"points"`
	ArmDelayMS   int      `json:"arm_delay_ms"`
	OrderNo      int      `json:"order_no"`
}

type Settings struct {
	MaxTeams            int  `json:"max_teams"`
	FalseStartPenaltyMS int  `json:"false_start_penalty_ms"`
	WrongPenalty        int  `json:"wrong_penalty"` // points deducted on a wrong answer (>= 0)
	ReopenAfterWrong    bool `json:"reopen_after_wrong"`
}

type BuzzLog struct {
	QuestionID string
	TeamID     string
	Kind       string // "buzz" | "false_start"
	Result     string // set only when judging; "" on the initial insert
}

// GameRecord is a finished (or reset) game kept for the admin history page.
type GameRecord struct {
	ID        int64       `json:"id"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   time.Time   `json:"ended_at"`
	Finished  bool        `json:"finished"`
	Winner    string      `json:"winner"`
	Results   []TeamScore `json:"results"`
}

type TeamScore struct {
	Name  string `json:"name"`
	Score int    `json:"score"`
}

func NormName(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func (q *Question) Validate() error {
	q.Body = strings.TrimSpace(q.Body)
	if q.Body == "" {
		return errors.New("question body is required")
	}
	if q.Points < 0 || q.ArmDelayMS < 0 || q.ArmDelayMS > 60000 {
		return errors.New("points must be >= 0 and arm_delay_ms between 0 and 60000")
	}
	switch q.Type {
	case "text":
		q.Options, q.CorrectIndex = nil, nil
	case "mcq":
		if n := len(q.Options); n < 2 || n > 6 {
			return errors.New("mcq needs 2 to 6 options")
		}
		for i, o := range q.Options {
			if q.Options[i] = strings.TrimSpace(o); q.Options[i] == "" {
				return fmt.Errorf("option %d is empty", i+1)
			}
		}
		if q.CorrectIndex == nil || *q.CorrectIndex < 0 || *q.CorrectIndex >= len(q.Options) {
			return errors.New("correct_index is out of range")
		}
	default:
		return errors.New("type must be text or mcq")
	}
	return nil
}

func (s Settings) Validate() error {
	if s.MaxTeams < 1 || s.MaxTeams > 200 {
		return errors.New("max_teams must be between 1 and 200")
	}
	if s.FalseStartPenaltyMS < 0 || s.WrongPenalty < 0 {
		return errors.New("penalties must be >= 0")
	}
	return nil
}

// NewToken returns a random 32-byte token (base64url) and its SHA-256 hash.
func NewToken() (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw), nil
}

func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
