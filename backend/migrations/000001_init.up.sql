CREATE TABLE teams (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name       text NOT NULL,
  name_norm  text NOT NULL UNIQUE,
  members    text[] NOT NULL DEFAULT '{}',
  score      int NOT NULL DEFAULT 0,
  token_hash text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE questions (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  type          text NOT NULL CHECK (type IN ('text','mcq')),
  body          text NOT NULL,
  options       jsonb,
  correct_index int,
  answer        text,
  points        int NOT NULL DEFAULT 10,
  arm_delay_ms  int NOT NULL DEFAULT 1500,
  order_no      int NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now()
);

-- No foreign keys: the log must survive team/question deletion.
CREATE TABLE buzz_log (
  id          bigserial PRIMARY KEY,
  question_id uuid NOT NULL,
  team_id     uuid NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('buzz','false_start')),
  result      text,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE game_settings (
  id                    int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  max_teams             int NOT NULL DEFAULT 10,
  false_start_penalty_ms int NOT NULL DEFAULT 3000,
  wrong_penalty         int NOT NULL DEFAULT 0,
  reopen_after_wrong    boolean NOT NULL DEFAULT false
);
INSERT INTO game_settings (id) VALUES (1);
