// Package store is the pgx/plain-SQL persistence layer.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"quizbuzzer/internal/quiz"
	"quizbuzzer/migrations"
)

var ErrNotFound = errors.New("not found")

type Store struct{ pool *pgxpool.Pool }

func timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 5*time.Second)
}

// Migrate applies embedded migrations (idempotent).
func Migrate(databaseURL string) error {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return err
	}
	url := strings.Replace(strings.Replace(databaseURL, "postgresql://", "pgx5://", 1), "postgres://", "pgx5://", 1)
	m, err := migrate.NewWithSourceInstance("iofs", src, url)
	if err != nil {
		return err
	}
	defer m.Close()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

func New(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		return nil, err
	}
	return &Store{pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

// ---- teams ----

func (s *Store) LoadTeams(ctx context.Context) ([]quiz.Team, error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT id, name, name_norm, members, score, token_hash FROM teams ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quiz.Team
	for rows.Next() {
		var t quiz.Team
		if err := rows.Scan(&t.ID, &t.Name, &t.NameNorm, &t.Members, &t.Score, &t.TokenHash); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// InsertTeam relies on the UNIQUE(name_norm) index, so duplicates are rejected atomically.
func (s *Store) InsertTeam(ctx context.Context, t *quiz.Team) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	err := s.pool.QueryRow(ctx,
		`INSERT INTO teams (name, name_norm, members, token_hash) VALUES ($1,$2,$3,$4) RETURNING id`,
		t.Name, t.NameNorm, t.Members, t.TokenHash).Scan(&t.ID)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return quiz.ErrDuplicateName
	}
	return err
}

func (s *Store) DeleteTeam(ctx context.Context, id string) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	_, err := s.pool.Exec(ctx, `DELETE FROM teams WHERE id=$1`, id)
	return err
}

func (s *Store) SetScore(ctx context.Context, id string, score int) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	_, err := s.pool.Exec(ctx, `UPDATE teams SET score=$2 WHERE id=$1`, id, score)
	return err
}

func (s *Store) ResetScores(ctx context.Context) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	_, err := s.pool.Exec(ctx, `UPDATE teams SET score=0`)
	return err
}

// ---- settings ----

func (s *Store) LoadSettings(ctx context.Context) (st quiz.Settings, err error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	err = s.pool.QueryRow(ctx, `SELECT max_teams, false_start_penalty_ms, wrong_penalty, reopen_after_wrong FROM game_settings WHERE id=1`).
		Scan(&st.MaxTeams, &st.FalseStartPenaltyMS, &st.WrongPenalty, &st.ReopenAfterWrong)
	return
}

func (s *Store) SaveSettings(ctx context.Context, st quiz.Settings) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	_, err := s.pool.Exec(ctx, `UPDATE game_settings SET max_teams=$1, false_start_penalty_ms=$2, wrong_penalty=$3, reopen_after_wrong=$4 WHERE id=1`,
		st.MaxTeams, st.FalseStartPenaltyMS, st.WrongPenalty, st.ReopenAfterWrong)
	return err
}

// ---- buzz log ----

// LogBuzz inserts a row, or (when e.Result is set) records the judge result on the latest buzz row.
func (s *Store) LogBuzz(ctx context.Context, e quiz.BuzzLog) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	if e.Result == "" {
		_, err := s.pool.Exec(ctx, `INSERT INTO buzz_log (question_id, team_id, kind) VALUES ($1,$2,$3)`, e.QuestionID, e.TeamID, e.Kind)
		return err
	}
	_, err := s.pool.Exec(ctx, `UPDATE buzz_log SET result=$3 WHERE id=(
		SELECT max(id) FROM buzz_log WHERE question_id=$1 AND team_id=$2 AND kind='buzz')`, e.QuestionID, e.TeamID, e.Result)
	return err
}

// ---- questions ----

const qCols = `id, type, body, options, correct_index, answer, points, arm_delay_ms, order_no`

func scanQ(r pgx.Row) (q quiz.Question, err error) {
	var opts []byte
	var ans *string
	if err = r.Scan(&q.ID, &q.Type, &q.Body, &opts, &q.CorrectIndex, &ans, &q.Points, &q.ArmDelayMS, &q.OrderNo); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return
	}
	if opts != nil {
		err = json.Unmarshal(opts, &q.Options)
	}
	if ans != nil {
		q.Answer = *ans
	}
	return
}

// qArgs maps empty optional fields to SQL NULL.
func qArgs(q quiz.Question) (opts any, ans any) {
	if q.Options != nil {
		b, _ := json.Marshal(q.Options)
		opts = b
	}
	if q.Answer != "" {
		ans = q.Answer
	}
	return
}

func (s *Store) ListQuestions(ctx context.Context) ([]quiz.Question, error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT `+qCols+` FROM questions ORDER BY order_no`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []quiz.Question{}
	for rows.Next() {
		q, err := scanQ(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func (s *Store) CreateQuestion(ctx context.Context, q quiz.Question) (quiz.Question, error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	opts, ans := qArgs(q)
	return scanQ(s.pool.QueryRow(ctx, `INSERT INTO questions (type, body, options, correct_index, answer, points, arm_delay_ms, order_no)
		VALUES ($1,$2,$3,$4,$5,$6,$7, COALESCE((SELECT max(order_no) FROM questions),0)+1) RETURNING `+qCols,
		q.Type, q.Body, opts, q.CorrectIndex, ans, q.Points, q.ArmDelayMS))
}

func (s *Store) UpdateQuestion(ctx context.Context, q quiz.Question) (quiz.Question, error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	opts, ans := qArgs(q)
	return scanQ(s.pool.QueryRow(ctx, `UPDATE questions SET type=$2, body=$3, options=$4, correct_index=$5, answer=$6, points=$7, arm_delay_ms=$8
		WHERE id=$1 RETURNING `+qCols, q.ID, q.Type, q.Body, opts, q.CorrectIndex, ans, q.Points, q.ArmDelayMS))
}

func (s *Store) DeleteQuestion(ctx context.Context, id string) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	tag, err := s.pool.Exec(ctx, `DELETE FROM questions WHERE id=$1`, id)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return err
}

// ReorderQuestions rewrites order_no to follow the given id order.
func (s *Store) ReorderQuestions(ctx context.Context, ids []string) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for i, id := range ids {
		if _, err := tx.Exec(ctx, `UPDATE questions SET order_no=$2 WHERE id=$1`, id, i+1); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---- games ----

func (s *Store) SaveGame(ctx context.Context, g quiz.GameRecord) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	res, _ := json.Marshal(g.Results)
	_, err := s.pool.Exec(ctx, `INSERT INTO games (started_at, ended_at, finished, winner, results) VALUES ($1,$2,$3,$4,$5)`,
		g.StartedAt, g.EndedAt, g.Finished, g.Winner, res)
	return err
}

func (s *Store) ListGames(ctx context.Context) ([]quiz.GameRecord, error) {
	ctx, cancel := timeout(ctx)
	defer cancel()
	rows, err := s.pool.Query(ctx, `SELECT id, started_at, ended_at, finished, winner, results FROM games ORDER BY ended_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []quiz.GameRecord{}
	for rows.Next() {
		var g quiz.GameRecord
		var res []byte
		if err := rows.Scan(&g.ID, &g.StartedAt, &g.EndedAt, &g.Finished, &g.Winner, &res); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(res, &g.Results); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// CreateQuestions inserts all questions in one transaction (all or nothing), appended after the existing ones.
func (s *Store) CreateQuestions(ctx context.Context, qs []quiz.Question) error {
	ctx, cancel := timeout(ctx)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, q := range qs {
		opts, ans := qArgs(q)
		if _, err := tx.Exec(ctx, `INSERT INTO questions (type, body, options, correct_index, answer, points, arm_delay_ms, order_no)
			VALUES ($1,$2,$3,$4,$5,$6,$7, COALESCE((SELECT max(order_no) FROM questions),0)+1)`,
			q.Type, q.Body, opts, q.CorrectIndex, ans, q.Points, q.ArmDelayMS); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
