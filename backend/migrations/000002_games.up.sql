CREATE TABLE games (
  id         bigserial PRIMARY KEY,
  started_at timestamptz NOT NULL,
  ended_at   timestamptz NOT NULL DEFAULT now(),
  finished   boolean NOT NULL,          -- true: all questions played; false: admin reset mid-game
  winner     text NOT NULL DEFAULT '',  -- top-scoring team name(s), comma separated
  results    jsonb NOT NULL             -- final scoreboard [{name, score}]
);
