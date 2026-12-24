package core

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Each migration runs once, in order, inside one transaction, under an advisory lock.
// Append new migrations; never edit an applied one.
var migrations = []struct {
	version int
	name    string
	sql     string
}{
	{1, "initial schema", `
CREATE TABLE people(
  user_key    text PRIMARY KEY,
  name        text NOT NULL DEFAULT '',
  email       text NOT NULL DEFAULT '',
  host        text NOT NULL DEFAULT '',
  agent       text NOT NULL DEFAULT '',
  first_seen  timestamptz NOT NULL DEFAULT now(),
  last_seen   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE sessions(
  id            text PRIMARY KEY,
  user_key      text NOT NULL,
  user_name     text NOT NULL DEFAULT '',
  agent         text NOT NULL DEFAULT '',
  host          text NOT NULL DEFAULT '',
  repo          text NOT NULL DEFAULT '',
  task          text NOT NULL DEFAULT '',
  cwd           text NOT NULL DEFAULT '',
  goal          text NOT NULL DEFAULT '',
  plan          text NOT NULL DEFAULT '',
  progress      text NOT NULL DEFAULT '',
  status        text NOT NULL DEFAULT 'active',
  started_at    timestamptz NOT NULL DEFAULT now(),
  heartbeat_at  timestamptz NOT NULL DEFAULT now(),
  ended_at      timestamptz,
  event_cursor  bigint NOT NULL DEFAULT 0,
  turns         integer NOT NULL DEFAULT 0
);
CREATE INDEX sessions_repo_hb ON sessions(repo, heartbeat_at DESC);
CREATE INDEX sessions_user_hb ON sessions(user_key, heartbeat_at DESC);

CREATE TABLE events(
  id          bigserial PRIMARY KEY,
  ts          timestamptz NOT NULL DEFAULT now(),
  session_id  text NOT NULL DEFAULT '',
  user_key    text NOT NULL DEFAULT '',
  user_name   text NOT NULL DEFAULT '',
  repo        text NOT NULL DEFAULT '',
  task        text NOT NULL DEFAULT '',
  kind        text NOT NULL,
  text        text NOT NULL DEFAULT '',
  meta        jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX events_repo_id ON events(repo, id);
CREATE INDEX events_session ON events(session_id, id);

-- client event ids: a retried event replays the stored response
CREATE TABLE client_events(
  event_id    text PRIMARY KEY,
  req_hash    text NOT NULL,
  response    jsonb,
  ts          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX client_events_ts ON client_events(ts);

CREATE TABLE knowledge(
  id          bigserial PRIMARY KEY,
  ts          timestamptz NOT NULL DEFAULT now(),
  user_key    text NOT NULL,
  user_name   text NOT NULL DEFAULT '',
  repo        text NOT NULL DEFAULT '',
  task        text NOT NULL DEFAULT '',
  session_id  text NOT NULL DEFAULT '',
  kind        text NOT NULL DEFAULT 'decision',
  text        text NOT NULL,
  UNIQUE(user_key, repo, text)
);

-- status: pending -> delivered -> answered | expired (an expired question may still be answered)
CREATE TABLE inbox(
  id             bigserial PRIMARY KEY,
  ts             timestamptz NOT NULL DEFAULT now(),
  from_user      text NOT NULL,
  from_name      text NOT NULL DEFAULT '',
  to_user        text NOT NULL,
  to_name        text NOT NULL DEFAULT '',
  repo           text NOT NULL DEFAULT '',
  question       text NOT NULL,
  question_hash  text NOT NULL,
  auto_answer    text NOT NULL DEFAULT '',
  auto_sources   jsonb NOT NULL DEFAULT '[]'::jsonb,
  status         text NOT NULL DEFAULT 'pending',
  delivered_at   timestamptz,
  answer         text,
  answered_at    timestamptz,
  expires_at     timestamptz NOT NULL,
  outcome_seen   boolean NOT NULL DEFAULT false,
  hops           integer NOT NULL DEFAULT 0,
  parent_id      bigint REFERENCES inbox(id)
);
CREATE INDEX inbox_to ON inbox(to_user, status);
CREATE INDEX inbox_from ON inbox(from_user, status);
CREATE INDEX inbox_open_hash ON inbox(from_user, to_user, question_hash) WHERE status IN ('pending','delivered');

CREATE TABLE transcripts(
  session_id  text PRIMARY KEY,
  user_key    text NOT NULL,
  repo        text NOT NULL DEFAULT '',
  text        text NOT NULL,
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE docs(
  id          bigserial PRIMARY KEY,
  ts          timestamptz NOT NULL DEFAULT now(),
  user_key    text NOT NULL,
  repo        text NOT NULL DEFAULT '',
  source      text NOT NULL,
  ref         text NOT NULL DEFAULT '',
  text        text NOT NULL,
  tsv         tsvector GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED
);
CREATE INDEX docs_tsv ON docs USING gin(tsv);
CREATE INDEX docs_user_repo ON docs(user_key, repo);
CREATE INDEX docs_source_ref ON docs(source, ref);
`},
	{2, "concurrent writers: transaction-ordered cursors; indexes for the hot paths", `
-- Writers no longer share one lock, so ids are not committed in id order. Every event records
-- its transaction id. A session cursor is (cursor_tx, event_cursor) plus seen_tx: every
-- transaction older than cursor_tx is final (it was older than every transaction running at
-- the time, pg_snapshot_xmin), and seen_tx lists newer transactions already delivered.
-- Existing rows get tx = 1: for them the order stays the id order of the old serialised writes.
ALTER TABLE events ADD COLUMN tx xid8 NOT NULL DEFAULT '1';
ALTER TABLE events ALTER COLUMN tx SET DEFAULT pg_current_xact_id();
ALTER TABLE sessions ADD COLUMN cursor_tx xid8 NOT NULL DEFAULT '1';
ALTER TABLE sessions ADD COLUMN seen_tx xid8[] NOT NULL DEFAULT '{}';

-- feed and per-turn updates: (repo, tx, id) range scans; the feed without a repository
DROP INDEX events_repo_id;
CREATE INDEX events_repo_tx ON events(repo, tx, id);
CREATE INDEX events_tx ON events(tx, id);
-- digest: the latest subagent results of a session
CREATE INDEX events_session_subagent ON events(session_id, id) WHERE kind = 'subagent';

-- one decision per repository: norm_key is the normalised text (core.norm), so a decision
-- quoted by a teammate's session is recognised as the existing one and keeps its author
ALTER TABLE knowledge ADD COLUMN norm_key text NOT NULL DEFAULT '';
UPDATE knowledge SET norm_key = regexp_replace(
  lower(regexp_replace(regexp_replace(text, '[' || chr(96) || '*_«»"'']', '', 'g'), '^\s+|\s+$', '', 'g')),
  '^(decision|решение)\s*:\s*', '');
CREATE INDEX knowledge_repo_norm ON knowledge(repo, norm_key);

-- digest: latest decisions of a repository; ask: latest decisions of a person
CREATE INDEX knowledge_repo_id ON knowledge(repo, id);
CREATE INDEX knowledge_user_id ON knowledge(user_key, id);

-- team view without a repository; the idle-session sweep
CREATE INDEX sessions_hb ON sessions(heartbeat_at);
CREATE INDEX sessions_active_hb ON sessions(heartbeat_at) WHERE status = 'active';

-- inbox listings (latest first) and the per-turn claim of open questions and unseen outcomes
DROP INDEX inbox_to;
DROP INDEX inbox_from;
CREATE INDEX inbox_to_id ON inbox(to_user, id);
CREATE INDEX inbox_from_id ON inbox(from_user, id);
CREATE INDEX inbox_open_to ON inbox(to_user) WHERE status IN ('pending','delivered');
CREATE INDEX inbox_open_from ON inbox(from_user) WHERE status IN ('pending','delivered');
CREATE INDEX inbox_unseen ON inbox(from_user) WHERE NOT outcome_seen AND status IN ('answered','expired');
CREATE INDEX inbox_open_expiry ON inbox(expires_at) WHERE status IN ('pending','delivered');
`},
	{3, "work overlaps (touched files) and task handoffs", `
-- files a session changed, relative to the repository root; one row per (session, file)
CREATE TABLE touches(
  session_id  text NOT NULL,
  user_key    text NOT NULL,
  repo        text NOT NULL DEFAULT '',
  path        text NOT NULL,
  first_at    timestamptz NOT NULL DEFAULT now(),
  touched_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, repo, path)
);
-- "who else touched this file in this repository in the last N hours"
CREATE INDEX touches_repo_path_ts ON touches(repo, path, touched_at DESC);
-- the purge of old touches
CREATE INDEX touches_ts ON touches(touched_at);

-- "who else works on the same task in this repository right now"
CREATE INDEX sessions_repo_task_active ON sessions(repo, task, heartbeat_at) WHERE status = 'active';

-- overlaps already shown to a session (path '' = the same task): each is shown once
CREATE TABLE overlap_seen(
  session_id        text NOT NULL,
  other_session_id  text NOT NULL,
  path              text NOT NULL,
  ts                timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, other_session_id, path)
);
CREATE INDEX overlap_seen_ts ON overlap_seen(ts);

-- what a closed session leaves for the next session on the same task; claimed_by is the
-- first new session that received it in its digest
CREATE TABLE handoffs(
  session_id  text PRIMARY KEY,
  user_key    text NOT NULL,
  user_name   text NOT NULL DEFAULT '',
  agent       text NOT NULL DEFAULT '',
  repo        text NOT NULL DEFAULT '',
  task        text NOT NULL,
  goal        text NOT NULL DEFAULT '',
  result      text NOT NULL DEFAULT '',
  plan        text NOT NULL DEFAULT '',
  decisions   text[] NOT NULL DEFAULT '{}',
  files       text[] NOT NULL DEFAULT '{}',
  ended_at    timestamptz NOT NULL DEFAULT now(),
  claimed_by  text,
  claimed_at  timestamptz
);
CREATE INDEX handoffs_repo_task ON handoffs(repo, task, ended_at DESC);
-- a handoff lists the decisions its session recorded
CREATE INDEX knowledge_session ON knowledge(session_id, id) WHERE session_id <> '';
`},
	{4, "search over team knowledge: tsvector columns and GIN indexes on decisions and session cards", `
-- team_search: decisions/findings (knowledge.text) and session summaries (goal, plan, latest
-- result) across all repositories. 'simple' configuration: texts are Russian and English, so
-- no stemming; partial words are matched by prefix queries (word:*) instead of pg_trgm, which
-- needs a CREATE EXTENSION privilege and a shared schema.
ALTER TABLE knowledge ADD COLUMN tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED;
CREATE INDEX knowledge_tsv ON knowledge USING gin(tsv);
ALTER TABLE sessions ADD COLUMN tsv tsvector GENERATED ALWAYS AS
  (to_tsvector('simple', goal || ' ' || plan || ' ' || progress)) STORED;
CREATE INDEX sessions_tsv ON sessions USING gin(tsv);
`},
	{5, "standup indexes", `
-- GET /v1/standup reads decisions and questions by time
CREATE INDEX knowledge_ts ON knowledge(ts);
CREATE INDEX inbox_ts ON inbox(ts);
CREATE INDEX inbox_answered_at ON inbox(answered_at) WHERE answered_at IS NOT NULL;
`},
	{6, "overlap_seen.event_id: the touch whose answer claimed an overlap", `
-- a live touch whose answer was lost is redelivered from the spool under the same event id:
-- the overlaps that answer claimed are released so the session sees them on its next prompt
ALTER TABLE overlap_seen ADD COLUMN event_id text NOT NULL DEFAULT '';
CREATE INDEX overlap_seen_event ON overlap_seen(session_id, event_id) WHERE event_id <> '';
`},
	{7, "one person per name and host (merged keys); session kind, waiting and edits", `
-- keys of one person: the same git name on the same host. alias_of names the primary key; a
-- request with an alias key acts as the primary. Data of an alias moves to the primary.
ALTER TABLE people ADD COLUMN alias_of text;
CREATE INDEX people_name_host ON people(lower(name), host);
CREATE INDEX people_alias ON people(alias_of) WHERE alias_of IS NOT NULL;

-- kind 'cron': a scheduled run (Hermes cron job), left out of the team view and the digest
ALTER TABLE sessions ADD COLUMN kind text NOT NULL DEFAULT '';
-- the agent ended its turn with a question to its operator at this time (NULL: it did not)
ALTER TABLE sessions ADD COLUMN waiting_since timestamptz;
-- the session changed files: it is listed after its touches are purged
ALTER TABLE sessions ADD COLUMN edits boolean NOT NULL DEFAULT false;
UPDATE sessions SET kind='cron' WHERE goal LIKE '[IMPORTANT: You are running as a scheduled cron job%';
UPDATE sessions s SET edits=true WHERE EXISTS (SELECT 1 FROM touches t WHERE t.session_id=s.id);

-- teamx_merge_person moves everything of key k to the primary key p and makes k (and keys
-- that pointed to k) aliases of p. Idempotent; every statement is an index lookup.
CREATE OR REPLACE FUNCTION teamx_merge_person(k text, p text) RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
  IF k IS NULL OR p IS NULL OR k = p THEN
    RETURN;
  END IF;
  INSERT INTO people(user_key) VALUES (p) ON CONFLICT DO NOTHING;
  UPDATE people SET alias_of = p WHERE (user_key = k OR alias_of = k) AND user_key <> p;
  UPDATE people SET alias_of = NULL WHERE user_key = p AND alias_of IS NOT NULL;
  UPDATE events SET user_key = p WHERE user_key = k
    AND (session_id = '' OR session_id IN (SELECT id FROM sessions WHERE user_key = k));
  UPDATE transcripts SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE touches SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE handoffs SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE sessions SET user_key = p WHERE user_key = k;
  -- the same decision recorded under both keys: the primary's copy stays
  WITH dup AS (DELETE FROM knowledge kk WHERE kk.user_key = k AND EXISTS
      (SELECT 1 FROM knowledge o WHERE o.user_key = p AND o.repo = kk.repo AND o.text = kk.text)
    RETURNING kk.id, kk.kind)
  DELETE FROM docs d USING dup WHERE d.user_key = k AND d.source = dup.kind AND d.ref = dup.id::text;
  UPDATE knowledge SET user_key = p WHERE user_key = k;
  UPDATE docs SET user_key = p WHERE user_key = k;
  UPDATE inbox SET to_user = p WHERE to_user = k;
  UPDATE inbox SET from_user = p WHERE from_user = k;
END
$f$;

-- the keys of one person that already exist are merged by migration 10, once a merge records
-- the original keys and can be undone (teamx_unmerge_person)
`},
	{8, "decision keys: more labels, collapsed spaces; auto-recorded decisions; embedding bookkeeping", `
-- keep in step with decisionKey
UPDATE knowledge SET norm_key = regexp_replace(regexp_replace(
  btrim(regexp_replace(lower(regexp_replace(text, '[' || chr(96) || '*_«»"'']', '', 'g')), '\s+', ' ', 'g')),
  '^(decision|decided|agreed|решение|решили|решено|договорились)\s*:\s*', ''), '[\s.;!]+$', '');
-- origin 'auto': extracted from a turn summary; such a decision may be dropped later as a
-- near-duplicate by meaning (see embed.go)
ALTER TABLE knowledge ADD COLUMN origin text NOT NULL DEFAULT '';
-- the goal and result a session's embedding was computed from (md5)
ALTER TABLE sessions ADD COLUMN embed_hash text NOT NULL DEFAULT '';
`},
	{9, "one session of the recipient is woken by a question: its addressee", `
-- the asker's task, the repository and task the addressee session is chosen by (the asker's,
-- or the ones the asker named), the asking session (its answer wakes only that session) and
-- the session of the recipient the question is addressed to (NULL: none live; see target.go)
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS task text NOT NULL DEFAULT '';
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS to_repo text NOT NULL DEFAULT '';
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS to_task text NOT NULL DEFAULT '';
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS from_session text NOT NULL DEFAULT '';
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS target_session text;
UPDATE inbox SET to_repo = repo WHERE to_repo = '' AND repo <> '';
-- the last poll of the session's inbox follower: a session whose agent follows the inbox can
-- be woken even when its operator has been away for a while
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS follow_at timestamptz;
`},
	{10, "reversible person merges; near-duplicate decisions are marked, not dropped", `
-- the key a row was written under before a merge moved it to the primary key (NULL: never
-- moved, or moved before this migration: the original key is not known). Events, transcripts
-- and handoffs follow their session. teamx_unmerge_person moves the rows back.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS orig_user_key text;
ALTER TABLE knowledge ADD COLUMN IF NOT EXISTS orig_user_key text;
ALTER TABLE touches ADD COLUMN IF NOT EXISTS orig_user_key text;
ALTER TABLE docs ADD COLUMN IF NOT EXISTS orig_user_key text;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS orig_from_user text;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS orig_to_user text;
CREATE INDEX IF NOT EXISTS sessions_orig ON sessions(orig_user_key) WHERE orig_user_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS knowledge_orig ON knowledge(orig_user_key) WHERE orig_user_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS touches_orig ON touches(orig_user_key) WHERE orig_user_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS docs_orig ON docs(orig_user_key) WHERE orig_user_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS inbox_orig_from ON inbox(orig_from_user) WHERE orig_from_user IS NOT NULL;
CREATE INDEX IF NOT EXISTS inbox_orig_to ON inbox(orig_to_user) WHERE orig_to_user IS NOT NULL;
-- a key split off by teamx_unmerge_person is never merged automatically again
ALTER TABLE people ADD COLUMN IF NOT EXISTS no_merge boolean NOT NULL DEFAULT false;
-- an auto-recorded decision that says what an earlier one says: kept, left out of the digest,
-- search and answers
ALTER TABLE knowledge ADD COLUMN IF NOT EXISTS duplicate_of bigint;

CREATE OR REPLACE FUNCTION teamx_merge_person(k text, p text) RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
  IF k IS NULL OR p IS NULL OR k = p THEN
    RETURN;
  END IF;
  INSERT INTO people(user_key) VALUES (p) ON CONFLICT DO NOTHING;
  UPDATE people SET alias_of = p WHERE (user_key = k OR alias_of = k) AND user_key <> p;
  UPDATE people SET alias_of = NULL WHERE user_key = p AND alias_of IS NOT NULL;
  UPDATE events SET user_key = p WHERE user_key = k
    AND (session_id = '' OR session_id IN (SELECT id FROM sessions WHERE user_key = k));
  UPDATE transcripts SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE touches SET user_key = p, orig_user_key = COALESCE(orig_user_key, user_key)
    WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE handoffs SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE sessions SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  -- the same decision recorded under both keys: the primary's copy stays
  WITH dup AS (DELETE FROM knowledge kk WHERE kk.user_key = k AND EXISTS
      (SELECT 1 FROM knowledge o WHERE o.user_key = p AND o.repo = kk.repo AND o.text = kk.text)
    RETURNING kk.id, kk.kind)
  DELETE FROM docs d USING dup WHERE d.user_key = k AND d.source = dup.kind AND d.ref = dup.id::text;
  UPDATE knowledge SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  UPDATE docs SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  UPDATE inbox SET to_user = p, orig_to_user = COALESCE(orig_to_user, k) WHERE to_user = k;
  UPDATE inbox SET from_user = p, orig_from_user = COALESCE(orig_from_user, k) WHERE from_user = k;
END
$f$;

-- teamx_unmerge_person splits key k off its person: k is its own person again and is not
-- merged automatically any more. The rows written under k move back to it: those a merge
-- moved (orig_*) and those of k's sessions (a session records the key it was started with
-- when a merge maps it to the primary). Rows merged before migration 10 (original key not
-- known) and decisions dropped as copies of the primary's stay with the primary. Returns the
-- number of sessions moved back.
CREATE OR REPLACE FUNCTION teamx_unmerge_person(k text) RETURNS integer LANGUAGE plpgsql AS $f$
DECLARE s text[]; kn text[]; n integer;
BEGIN
  IF k IS NULL OR k = '' THEN
    RETURN 0;
  END IF;
  INSERT INTO people(user_key) VALUES (k) ON CONFLICT DO NOTHING;
  UPDATE people SET alias_of = NULL, no_merge = true WHERE user_key = k;
  SELECT COALESCE(array_agg(id), '{}') INTO s FROM sessions WHERE orig_user_key = k;
  n := cardinality(s);
  UPDATE docs SET user_key = k, orig_user_key = NULL WHERE orig_user_key = k
    OR (source = 'transcript' AND ref = ANY(s))
    OR (source IN ('summary', 'subagent') AND ref IN (SELECT id::text FROM events WHERE session_id = ANY(s)));
  UPDATE events SET user_key = k WHERE session_id = ANY(s);
  UPDATE transcripts SET user_key = k WHERE session_id = ANY(s);
  UPDATE handoffs SET user_key = k WHERE session_id = ANY(s);
  UPDATE touches SET user_key = k, orig_user_key = NULL WHERE orig_user_key = k OR session_id = ANY(s);
  WITH m AS (UPDATE knowledge kk SET user_key = k, orig_user_key = NULL
      WHERE (kk.orig_user_key = k OR (kk.session_id <> '' AND kk.session_id = ANY(s)))
        AND NOT EXISTS (SELECT 1 FROM knowledge o WHERE o.user_key = k AND o.repo = kk.repo AND o.text = kk.text)
      RETURNING kk.id, kk.kind)
  SELECT COALESCE(array_agg(kind || ':' || id), '{}') INTO kn FROM m;
  UPDATE docs d SET user_key = k, orig_user_key = NULL FROM unnest(kn) x
    WHERE d.source = split_part(x, ':', 1) AND d.ref = split_part(x, ':', 2);
  UPDATE sessions SET user_key = k, orig_user_key = NULL WHERE id = ANY(s);
  UPDATE inbox SET to_user = k, orig_to_user = NULL WHERE orig_to_user = k;
  UPDATE inbox SET from_user = k, orig_from_user = NULL WHERE orig_from_user = k OR from_session = ANY(s);
  RETURN n;
END
$f$;

-- existing keys of one person (the same git name on the same host): the most recently seen key
-- is the primary. The filters of the server's own merge (canon, service.go) apply: no shared
-- host (sharedHostRx: CI runners, containers, localhost, names of two letters or less), no key
-- split off by teamx_unmerge_person, and no group whose keys have an open question between
-- them (two people who share a name and a host ask each other). Keep in step with canon.
DO $m$
DECLARE g record; r record; pk text; ks text[];
BEGIN
  FOR g IN SELECT lower(name) AS n, host FROM people
           WHERE name <> '' AND host <> '' AND alias_of IS NULL AND NOT no_merge
             AND length(lower(btrim(host))) > 2
             AND lower(btrim(host)) !~ '^(?:localhost(?:\..*)?|runner.*|ci.*|github.*|gitlab.*|[0-9a-f]{12,})$'
           GROUP BY 1, 2 HAVING count(*) > 1 LOOP
    SELECT array_agg(user_key ORDER BY last_seen DESC, user_key) INTO ks FROM people
      WHERE lower(name) = g.n AND host = g.host AND alias_of IS NULL AND NOT no_merge;
    IF EXISTS (SELECT 1 FROM inbox WHERE status IN ('pending', 'delivered')
               AND from_user = ANY(ks) AND to_user = ANY(ks) AND from_user <> to_user) THEN
      CONTINUE;
    END IF;
    pk := ks[1];
    FOR r IN SELECT unnest(ks[2:]) AS user_key LOOP
      PERFORM teamx_merge_person(r.user_key, pk);
    END LOOP;
  END LOOP;
END
$m$;
`},
	{11, "push: NOTIFY on new feed events and on inbox changes that wake a follower (see push.go)", `
-- the payload names the row only (id, people, sessions, repository): a listener reads the row
-- itself; the channel is per schema, so schemas of one database do not hear each other
CREATE OR REPLACE FUNCTION teamx_notify_event() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  PERFORM pg_notify('teamx_' || TG_TABLE_SCHEMA, json_build_object('t', 'f', 'id', NEW.id, 'r', NEW.repo)::text);
  RETURN NULL;
END $f$;
DROP TRIGGER IF EXISTS events_notify ON events;
CREATE TRIGGER events_notify AFTER INSERT ON events FOR EACH ROW EXECUTE FUNCTION teamx_notify_event();
CREATE OR REPLACE FUNCTION teamx_notify_inbox() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  -- a new question, its answer, or a new addressee session; not delivery marks or expiry
  IF TG_OP = 'UPDATE' AND NEW.answer IS NOT DISTINCT FROM OLD.answer
     AND NEW.target_session IS NOT DISTINCT FROM OLD.target_session THEN
    RETURN NULL;
  END IF;
  PERFORM pg_notify('teamx_' || TG_TABLE_SCHEMA, json_build_object('t', 'i', 'id', NEW.id,
    'to', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.to_user), NEW.to_user),
    'from', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.from_user), NEW.from_user),
    'ts', COALESCE(NEW.target_session, ''), 'fs', NEW.from_session)::text);
  RETURN NULL;
END $f$;
DROP TRIGGER IF EXISTS inbox_notify ON inbox;
CREATE TRIGGER inbox_notify AFTER INSERT OR UPDATE ON inbox FOR EACH ROW EXECUTE FUNCTION teamx_notify_inbox();
`},
	{12, "fallback delivery: sessions whose teamx block showed a question; an answer readdressed to a follower notifies", `
-- the recipient's sessions whose teamx block has shown the question (while no session of theirs
-- follows the inbox, every live one shows it once; see inboxLines)
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS shown_in text[] NOT NULL DEFAULT '{}';
CREATE OR REPLACE FUNCTION teamx_notify_inbox() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  -- a new question, its answer, a new addressee session, or an answer readdressed to another
  -- asking session (see target.go); not delivery marks or expiry
  IF TG_OP = 'UPDATE' AND NEW.answer IS NOT DISTINCT FROM OLD.answer
     AND NEW.target_session IS NOT DISTINCT FROM OLD.target_session
     AND NEW.from_session IS NOT DISTINCT FROM OLD.from_session THEN
    RETURN NULL;
  END IF;
  PERFORM pg_notify('teamx_' || TG_TABLE_SCHEMA, json_build_object('t', 'i', 'id', NEW.id,
    'to', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.to_user), NEW.to_user),
    'from', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.from_user), NEW.from_user),
    'ts', COALESCE(NEW.target_session, ''), 'fs', NEW.from_session)::text);
  RETURN NULL;
END $f$;
`},
	{13, "a question goes to the session where its recipient last sent a message", `
-- set by a prompt the person typed (not a wake-up notification, not a scheduled run); the open
-- session with the latest one is the addressee of a question (see target.go)
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS last_prompt_at timestamptz;
CREATE INDEX IF NOT EXISTS sessions_user_prompt ON sessions(user_key, last_prompt_at DESC);
`},
	{14, "message kinds, several answers per question, threads, who started a message", `
-- kind: question | fyi | agreement
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'question';
-- agent | operator as the client declared it; '' unknown (all earlier rows)
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS initiator text NOT NULL DEFAULT '';
-- every answer, oldest first: [{ts, text, initiator}]; answer holds all their texts joined. Empty
-- for a question answered before this migration, until its next answer
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS answers jsonb NOT NULL DEFAULT '[]'::jsonb;
-- how many of them the asking session has seen
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS answers_seen integer NOT NULL DEFAULT 0;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS agreed_at timestamptz;
-- the first message of the thread; NULL for that message itself
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS thread_id bigint;
CREATE INDEX IF NOT EXISTS inbox_thread ON inbox(thread_id) WHERE thread_id IS NOT NULL;
`},
	{15, "questions passed to the operator, one reminder, addressee by topic, client versions", `
-- the agent showed the question to its operator, who answers; the asking session was told
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS handed_at timestamptz;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS handed_seen boolean NOT NULL DEFAULT false;
-- the one reminder of an unanswered question
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS reminded_at timestamptz;
-- the session closest to the topic (NULL: none; other than target_session: it slept and the
-- question went on), when the addressee was chosen (NULL: at ts), when its follower got it
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS topic_session text;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS routed_at timestamptz;
ALTER TABLE inbox ADD COLUMN IF NOT EXISTS woken_at timestamptz;
CREATE INDEX IF NOT EXISTS inbox_pending_target ON inbox(target_session) WHERE status = 'pending';
-- the teamx version of the client that last reported on the session ('': unknown)
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS client_version text NOT NULL DEFAULT '';
CREATE OR REPLACE FUNCTION teamx_notify_inbox() RETURNS trigger LANGUAGE plpgsql AS $f$
BEGIN
  -- a new question, its answer, a new addressee session, an answer readdressed to another asking
  -- session, or a question passed to the operator; not delivery marks or expiry
  IF TG_OP = 'UPDATE' AND NEW.answer IS NOT DISTINCT FROM OLD.answer
     AND NEW.target_session IS NOT DISTINCT FROM OLD.target_session
     AND NEW.from_session IS NOT DISTINCT FROM OLD.from_session
     AND NEW.handed_at IS NOT DISTINCT FROM OLD.handed_at THEN
    RETURN NULL;
  END IF;
  PERFORM pg_notify('teamx_' || TG_TABLE_SCHEMA, json_build_object('t', 'i', 'id', NEW.id,
    'to', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.to_user), NEW.to_user),
    'from', COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key = NEW.from_user), NEW.from_user),
    'ts', COALESCE(NEW.target_session, ''), 'fs', NEW.from_session)::text);
  RETURN NULL;
END $f$;
`},
	{16, "decisions: replacement, hiding, history; what a session has been shown", `
-- superseded_by: the decision that replaced this one; hidden_at: taken out of every list. Both
-- are undone by a restore; nothing is deleted. A server older than this migration deletes a
-- withdrawn agreement: what it had replaced is then current again, and its history goes with it
ALTER TABLE knowledge ADD COLUMN IF NOT EXISTS superseded_by bigint REFERENCES knowledge(id) ON DELETE SET NULL;
ALTER TABLE knowledge ADD COLUMN IF NOT EXISTS hidden_at timestamptz;
CREATE INDEX IF NOT EXISTS knowledge_superseded ON knowledge(superseded_by) WHERE superseded_by IS NOT NULL;
CREATE INDEX IF NOT EXISTS knowledge_duplicate ON knowledge(duplicate_of) WHERE duplicate_of IS NOT NULL;

-- one row per change of a decision: edit | supersede | hide | restore. user_key is the key the
-- change was made under (people.alias_of names the person after a merge); old_key is the
-- normalised text before an edit, so that a session quoting it does not record it again;
-- other_id is the replacement (supersede)
CREATE TABLE IF NOT EXISTS knowledge_history(
  id            bigserial PRIMARY KEY,
  knowledge_id  bigint NOT NULL REFERENCES knowledge(id) ON DELETE CASCADE,
  ts            timestamptz NOT NULL DEFAULT now(),
  repo          text NOT NULL DEFAULT '',
  user_key      text NOT NULL,
  user_name     text NOT NULL DEFAULT '',
  session_id    text NOT NULL DEFAULT '',
  action        text NOT NULL,
  old_text      text NOT NULL DEFAULT '',
  new_text      text NOT NULL DEFAULT '',
  old_key       text NOT NULL DEFAULT '',
  other_id      bigint REFERENCES knowledge(id) ON DELETE SET NULL,
  reason        text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS knowledge_history_of ON knowledge_history(knowledge_id, id);
CREATE INDEX IF NOT EXISTS knowledge_history_repo ON knowledge_history(repo, id);
CREATE INDEX IF NOT EXISTS knowledge_history_other ON knowledge_history(other_id) WHERE other_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS knowledge_history_key ON knowledge_history(repo, old_key) WHERE action = 'edit';

-- decisions a session's teamx block has shown: each is shown to a session once
CREATE TABLE IF NOT EXISTS knowledge_seen(
  session_id    text NOT NULL,
  knowledge_id  bigint NOT NULL REFERENCES knowledge(id) ON DELETE CASCADE,
  ts            timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, knowledge_id)
);
CREATE INDEX IF NOT EXISTS knowledge_seen_of ON knowledge_seen(knowledge_id);
CREATE INDEX IF NOT EXISTS knowledge_seen_ts ON knowledge_seen(ts);

-- as in migration 10, and: when both keys recorded the same decision, everything that refers to
-- the copy that goes (replacements, duplicates, history, what sessions were shown) refers to the
-- one that stays
CREATE OR REPLACE FUNCTION teamx_merge_person(k text, p text) RETURNS void LANGUAGE plpgsql AS $f$
DECLARE d record; o knowledge%ROWTYPE;
BEGIN
  IF k IS NULL OR p IS NULL OR k = p THEN
    RETURN;
  END IF;
  INSERT INTO people(user_key) VALUES (p) ON CONFLICT DO NOTHING;
  UPDATE people SET alias_of = p WHERE (user_key = k OR alias_of = k) AND user_key <> p;
  UPDATE people SET alias_of = NULL WHERE user_key = p AND alias_of IS NOT NULL;
  UPDATE events SET user_key = p WHERE user_key = k
    AND (session_id = '' OR session_id IN (SELECT id FROM sessions WHERE user_key = k));
  UPDATE transcripts SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE touches SET user_key = p, orig_user_key = COALESCE(orig_user_key, user_key)
    WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE handoffs SET user_key = p WHERE session_id IN (SELECT id FROM sessions WHERE user_key = k);
  UPDATE sessions SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  -- the same decision recorded under both keys: the primary's copy stays
  FOR d IN SELECT kk.* FROM knowledge kk WHERE kk.user_key = k AND EXISTS
      (SELECT 1 FROM knowledge x WHERE x.user_key = p AND x.repo = kk.repo AND x.text = kk.text) ORDER BY kk.id LOOP
    SELECT * INTO o FROM knowledge x WHERE x.user_key = p AND x.repo = d.repo AND x.text = d.text;
    -- d again: an earlier turn of the loop may have changed what it refers to
    SELECT * INTO d FROM knowledge x WHERE x.id = d.id;
    IF d.superseded_by IS NULL AND d.hidden_at IS NULL AND d.duplicate_of IS NULL THEN
      -- one copy was current: the decision is
      UPDATE knowledge SET superseded_by = NULL, hidden_at = NULL, duplicate_of = NULL WHERE id = o.id;
      INSERT INTO docs(user_key, repo, source, ref, text) SELECT p, o.repo, o.kind, o.id::text, o.text
        WHERE NOT EXISTS (SELECT 1 FROM docs x WHERE x.source = o.kind AND x.ref = o.id::text);
    ELSE
      -- the chain of replacements from o may lead through d: skip d in it, or it would be a ring
      IF EXISTS (WITH RECURSIVE c(id) AS (SELECT o.superseded_by UNION
          SELECT x.superseded_by FROM knowledge x JOIN c ON x.id = c.id) SELECT 1 FROM c WHERE c.id = d.id) THEN
        UPDATE knowledge SET superseded_by = d.superseded_by,
          hidden_at = CASE WHEN d.superseded_by IS NULL THEN COALESCE(hidden_at, d.hidden_at, now()) ELSE hidden_at END
          WHERE id = o.id;
      END IF;
      UPDATE knowledge SET duplicate_of = NULLIF(d.duplicate_of, o.id) WHERE id = o.id AND duplicate_of = d.id;
    END IF;
    UPDATE knowledge SET superseded_by = o.id WHERE superseded_by = d.id AND id <> o.id;
    UPDATE knowledge SET duplicate_of = o.id WHERE duplicate_of = d.id AND id <> o.id;
    UPDATE knowledge_history SET knowledge_id = o.id WHERE knowledge_id = d.id;
    UPDATE knowledge_history SET other_id = o.id WHERE other_id = d.id;
    INSERT INTO knowledge_seen(session_id, knowledge_id, ts) SELECT session_id, o.id, ts FROM knowledge_seen
      WHERE knowledge_id = d.id ON CONFLICT DO NOTHING;
    DELETE FROM docs x WHERE x.source = d.kind AND x.ref = d.id::text;
    DELETE FROM knowledge WHERE id = d.id;
  END LOOP;
  UPDATE knowledge SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  UPDATE docs SET user_key = p, orig_user_key = COALESCE(orig_user_key, k) WHERE user_key = k;
  UPDATE inbox SET to_user = p, orig_to_user = COALESCE(orig_to_user, k) WHERE to_user = k;
  UPDATE inbox SET from_user = p, orig_from_user = COALESCE(orig_from_user, k) WHERE from_user = k;
END
$f$;
`},
	{17, "why a client's version is not known; versions of MCP processes and of people without a session", `
-- true: a request of the session was recorded by a server that keeps versions, so an empty
-- client_version means that the client sent none; false: the last one came before that
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS version_tracked boolean NOT NULL DEFAULT false;
-- since migration 15 every event that moves the heartbeat writes client_version too
UPDATE sessions SET version_tracked = true WHERE client_version <> ''
  OR heartbeat_at > (SELECT applied_at FROM schema_migrations WHERE version = 15);
-- the version of the session's MCP process, from its own requests (NULL: none seen, '': it sent none)
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS mcp_version text;
-- the version named by the person's last request, for those without a session (NULL: before this
-- migration, '': it named none)
ALTER TABLE people ADD COLUMN IF NOT EXISTS client_version text;
`},
}

const migrateLockKey = 0x7465616d78310001 // "teamx1"

// Migrate applies pending migrations and returns the versions applied.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]int, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(migrateLockKey)); err != nil {
		return nil, err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", int64(migrateLockKey)) //nolint:errcheck
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations(
		version integer PRIMARY KEY, name text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	done, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	for _, v := range done {
		seen[v] = true
	}
	var applied []int
	for _, m := range migrations {
		if seen[m.version] {
			continue
		}
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations(version, name) VALUES ($1, $2)", m.version, m.name)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migration %d (%s): %w", m.version, m.name, err)
		}
		applied = append(applied, m.version)
	}
	// optional, outside the numbered migrations: pgvector may be installed later
	ensureVector(ctx, conn)
	return applied, nil
}
