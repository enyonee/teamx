package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Semantic memory: embeddings of decisions (knowledge.text) and session summaries (goal and
// latest result) in pgvector columns, used by Search next to full-text search and to drop
// auto-recorded decisions that repeat an earlier one in other words.
//
// Everything here is optional and off the hooks' path: without pgvector, or without an
// embedding API (URL and key), teamx works with full-text search only. Embeddings are
// computed in the background (EmbedPending, from Sweep) in bounded batches; a failed batch
// stays pending and is retried on the next sweep, so existing rows are backfilled the same way.

// embedDims is the size of the vector columns (text-embedding-3-small).
const embedDims = 1536

// EmbedConfig configures the embedding API: an OpenAI-compatible POST {URL}/embeddings.
type EmbedConfig struct {
	URL    string // e.g. https://openrouter.ai/api/v1; default https://api.openai.com/v1 when a key is set
	Model  string // default text-embedding-3-small; must return embedDims numbers
	APIKey string
	// Batch: texts per request; PerSweep: texts embedded per EmbedPending at most
	Batch, PerSweep int
	// Timeout of one embedding request
	Timeout time.Duration
	// DedupDistance: an auto-recorded decision within this cosine distance of a decision of
	// the same repository from the last DedupDays days is a duplicate: it is marked
	// (duplicate_of) and left out of the digest, search and answers
	DedupDistance float64
	DedupDays     int
	// SearchDistance: semantic search hits farther than this are left out
	SearchDistance float64
}

// EmbedConfigFromEnv reads TEAMX_EMBED_URL, TEAMX_EMBED_MODEL and TEAMX_EMBED_API_KEY.
func EmbedConfigFromEnv() EmbedConfig {
	return EmbedConfig{URL: os.Getenv("TEAMX_EMBED_URL"), Model: os.Getenv("TEAMX_EMBED_MODEL"),
		APIKey: os.Getenv("TEAMX_EMBED_API_KEY")}
}

func (c EmbedConfig) withDefaults() EmbedConfig {
	if c.APIKey != "" && c.URL == "" {
		c.URL = "https://api.openai.com/v1"
	}
	c.URL = strings.TrimRight(c.URL, "/")
	if c.Model == "" {
		c.Model = "text-embedding-3-small"
	}
	if c.Batch <= 0 {
		c.Batch = 32
	}
	if c.PerSweep <= 0 {
		c.PerSweep = 256
	}
	if c.Timeout <= 0 {
		c.Timeout = 20 * time.Second
	}
	if c.DedupDistance <= 0 {
		c.DedupDistance = 0.04
	}
	if c.DedupDays <= 0 {
		c.DedupDays = 30
	}
	if c.SearchDistance <= 0 {
		c.SearchDistance = 0.6
	}
	return c
}

func (c EmbedConfig) enabled() bool { return c.URL != "" && c.APIKey != "" }

// vectorState caches the schema of the pgvector extension once the vector columns exist.
type vectorState struct {
	mu      sync.Mutex
	schema  string
	checked time.Time
}

const vectorProbe = `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace
	WHERE e.extname='vector' AND EXISTS (SELECT 1 FROM information_schema.columns
	  WHERE table_schema=current_schema() AND table_name='knowledge' AND column_name='embedding')`

// vectorSchema returns the quoted schema of pgvector when the vector columns exist ("" when
// not; checked again at most once a minute).
func (s *Service) vectorSchema(ctx context.Context) string {
	s.vec.mu.Lock()
	defer s.vec.mu.Unlock()
	if s.vec.schema != "" || time.Since(s.vec.checked) < time.Minute {
		return s.vec.schema
	}
	s.vec.checked = time.Now()
	var n string
	if err := s.pool.QueryRow(ctx, vectorProbe).Scan(&n); err == nil {
		s.vec.schema = pgx.Identifier{n}.Sanitize()
	}
	return s.vec.schema
}

// ensureVector installs pgvector when the database user may, and adds the vector columns and
// indexes when the extension exists. It never fails the start: without pgvector one line is
// logged and semantic search stays off. Runs on every start under the migration lock, so an
// extension installed later (by the cluster operator) is picked up by the next start. The
// extension goes to the public schema, so a server bound to its own schema (tests) does not
// own it.
func ensureVector(ctx context.Context, conn *pgxpool.Conn) {
	var v int
	if err := conn.QueryRow(ctx, "SELECT COALESCE(max(version), 0) FROM schema_migrations").Scan(&v); err != nil || v < 8 {
		return // the columns it indexes (migration 8) are not there yet
	}
	_, _ = conn.Exec(ctx, `DO $$ BEGIN CREATE EXTENSION IF NOT EXISTS vector SCHEMA public;
		EXCEPTION WHEN OTHERS THEN RAISE NOTICE 'pgvector: %', SQLERRM; END $$`)
	var n string
	if err := conn.QueryRow(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace
		WHERE e.extname='vector'`).Scan(&n); err != nil {
		slog.Warn("teamx: pgvector is not installed: semantic search is off (full-text search only)")
		return
	}
	var have bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema()
		AND table_name='sessions' AND column_name='embedding')`).Scan(&have); err == nil && have {
		return // no ALTER TABLE (and its exclusive lock) on every start
	}
	q := pgx.Identifier{n}.Sanitize()
	_, err := conn.Exec(ctx, fmt.Sprintf(`
ALTER TABLE knowledge ADD COLUMN IF NOT EXISTS embedding %[1]s.vector(%[2]d);
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS embedding %[1]s.vector(%[2]d);
CREATE INDEX IF NOT EXISTS knowledge_embedding ON knowledge USING hnsw (embedding %[1]s.vector_cosine_ops);
CREATE INDEX IF NOT EXISTS sessions_embedding ON sessions USING hnsw (embedding %[1]s.vector_cosine_ops);
CREATE INDEX IF NOT EXISTS knowledge_embed_pending ON knowledge(id) WHERE embedding IS NULL;
CREATE INDEX IF NOT EXISTS sessions_embed_pending ON sessions(heartbeat_at)
  WHERE embed_hash <> md5(goal || '|' || progress) AND kind <> 'cron';`, q, embedDims))
	if err != nil {
		slog.Warn("teamx: vector columns not added: semantic search is off", "err", err)
	}
}

// embed calls the embedding API for texts.
func (s *Service) embed(ctx context.Context, texts []string) ([][]float32, error) {
	c := s.cfg.Embed
	body, _ := json.Marshal(map[string]any{"model": c.Model, "input": texts})
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embeddings: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("embeddings: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings: HTTP %d: %s", resp.StatusCode, clip(string(raw), 200))
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("embeddings: %w", err)
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings: %d vectors for %d texts", len(out.Data), len(texts))
	}
	vs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(texts) || len(d.Embedding) != embedDims {
			return nil, fmt.Errorf("embeddings: model %s returned %d numbers at %d; the columns need %d",
				c.Model, len(d.Embedding), d.Index, embedDims)
		}
		vs[d.Index] = d.Embedding
	}
	return vs, nil
}

// vecText renders a vector as pgvector's text input.
func vecText(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(x), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// embedText is what is sent to the API for one text: without secrets, bounded.
func embedText(s string) string { return clip(redact.String(s), 2000) }

// EmbedPending embeds decisions and session summaries that have no current embedding, at most
// PerSweep texts, and drops auto-recorded decisions that repeat an earlier one by meaning.
// Without the API or pgvector it does nothing. The first failed batch ends the call with its
// error; the rows stay pending for the next call.
func (s *Service) EmbedPending(ctx context.Context) error {
	if !s.cfg.Embed.enabled() {
		return nil
	}
	vs := s.vectorSchema(ctx)
	if vs == "" {
		return nil
	}
	c := s.cfg.Embed
	for done := 0; done < c.PerSweep; {
		n, err := s.embedKnowledge(ctx, vs, min(c.Batch, c.PerSweep-done))
		if err != nil {
			return err
		}
		done += n
		if n == 0 {
			break
		}
	}
	for done := 0; done < c.PerSweep; {
		n, err := s.embedSessions(ctx, vs, min(c.Batch, c.PerSweep-done))
		if err != nil {
			return err
		}
		done += n
		if n == 0 {
			break
		}
	}
	return nil
}

func (s *Service) embedKnowledge(ctx context.Context, vs string, n int) (int, error) {
	type row struct {
		ID   int64
		Text string
		Auto bool
	}
	rows, err := s.pool.Query(ctx, `SELECT id, text, origin='auto' FROM knowledge WHERE embedding IS NULL ORDER BY id LIMIT $1`, n)
	if err != nil {
		return 0, err
	}
	rs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil || len(rs) == 0 {
		return 0, err
	}
	texts, of := make([]string, len(rs)), make([]string, len(rs))
	ids := make([]int64, len(rs))
	for i, r := range rs {
		texts[i], of[i], ids[i] = embedText(r.Text), r.Text, r.ID
	}
	vecs, err := s.embed(ctx, texts)
	if err != nil {
		return 0, err
	}
	es := make([]string, len(vecs))
	for i, v := range vecs {
		es[i] = vecText(v)
	}
	// a text edited meanwhile stays pending
	if _, err := s.pool.Exec(ctx, `UPDATE knowledge k SET embedding = v.e::`+vs+`.vector
		FROM unnest($1::bigint[], $2::text[], $3::text[]) v(id, e, t) WHERE k.id = v.id AND k.text = v.t`, ids, es, of); err != nil {
		return 0, err
	}
	for _, r := range rs {
		if r.Auto {
			if err := s.markDuplicateDecision(ctx, vs, r.ID); err != nil {
				return 0, err
			}
		}
	}
	return len(rs), nil
}

// markDuplicateDecision marks the auto-recorded decision id as a duplicate (duplicate_of) of
// the nearest earlier decision of its repository from the last DedupDays days that says the
// same in other words; its search document goes, the decision stays. The repository's
// recent decisions are compared exactly (knowledge_repo_id), not through the approximate
// index, so a rare repository is not missed.
func (s *Service) markDuplicateDecision(ctx context.Context, vs string, id int64) error {
	_, err := s.pool.Exec(ctx, `WITH d AS (UPDATE knowledge k SET duplicate_of = o.orig
		FROM (SELECT COALESCE(o.duplicate_of, o.id) AS orig FROM knowledge o, knowledge k WHERE k.id=$1
		    AND o.repo=k.repo AND o.id < k.id AND o.embedding IS NOT NULL
		    AND o.ts > now() - make_interval(days => $2)
		    AND (o.embedding OPERATOR(`+vs+`.<=>) k.embedding) < $3
		  ORDER BY o.embedding OPERATOR(`+vs+`.<=>) k.embedding LIMIT 1) o
		WHERE k.id=$1 AND k.origin='auto' AND k.duplicate_of IS NULL AND k.superseded_by IS NULL AND k.hidden_at IS NULL
		RETURNING k.id, k.kind)
		DELETE FROM docs USING d WHERE docs.source=d.kind AND docs.ref=d.id::text`,
		id, s.cfg.Embed.DedupDays, s.cfg.Embed.DedupDistance)
	return err
}

func (s *Service) embedSessions(ctx context.Context, vs string, n int) (int, error) {
	type row struct {
		ID, Goal, Progress, Hash string
	}
	// a session is embedded when its summary changed and it is idle (no re-embedding per turn)
	rows, err := s.pool.Query(ctx, `SELECT id, goal, progress, md5(goal || '|' || progress) FROM sessions
		WHERE embed_hash <> md5(goal || '|' || progress) AND kind <> 'cron'
		  AND (status <> 'active' OR heartbeat_at < now() - interval '10 minutes')
		ORDER BY heartbeat_at DESC LIMIT $1`, n)
	if err != nil {
		return 0, err
	}
	rs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil || len(rs) == 0 {
		return 0, err
	}
	var texts []string
	var idx []int
	for i, r := range rs {
		if t := strings.TrimSpace(r.Goal + "\n" + r.Progress); t != "" {
			texts = append(texts, embedText("goal: "+r.Goal+"\nlatest result: "+r.Progress))
			idx = append(idx, i)
		}
	}
	es := make([]*string, len(rs))
	if len(texts) > 0 {
		vecs, err := s.embed(ctx, texts)
		if err != nil {
			return 0, err
		}
		for j, v := range vecs {
			e := vecText(v)
			es[idx[j]] = &e
		}
	}
	ids, hashes := make([]string, len(rs)), make([]string, len(rs))
	for i, r := range rs {
		ids[i], hashes[i] = r.ID, r.Hash
	}
	_, err = s.pool.Exec(ctx, `UPDATE sessions s SET embedding = v.e::`+vs+`.vector, embed_hash = v.h
		FROM unnest($1::text[], $2::text[], $3::text[]) v(id, e, h) WHERE s.id = v.id`, ids, es, hashes)
	return len(rs), err
}

// queryEmbedTimeout bounds the embedding of a search query: a slower API leaves full-text
// search alone rather than delaying the answer.
const queryEmbedTimeout = 800 * time.Millisecond

// semantic returns the decisions and sessions nearest to query by meaning, nearest first,
// within SearchDistance; nil when semantic search is off or the API fails (full-text
// search then stands alone). With user only that person's items are compared, exactly: the
// approximate index would first pick the nearest of the whole team and could miss them.
func (s *Service) semantic(ctx context.Context, query, repo, user string, n int, replaced bool) []semHit {
	if !s.cfg.Embed.enabled() {
		return nil
	}
	vs := s.vectorSchema(ctx)
	if vs == "" {
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, min(s.cfg.Embed.Timeout, queryEmbedTimeout))
	defer cancel()
	vecs, err := s.embed(ectx, []string{embedText(query)})
	if err != nil {
		slog.Warn("teamx: query embedding failed: full-text search only", "err", err)
		return nil
	}
	dist := `embedding OPERATOR(` + vs + `.<=>) $1::text::` + vs + `.vector`
	order := dist
	if user != "" {
		order = "(" + dist + ") + 0" // not an index expression
	}
	rows, err := s.pool.Query(ctx, `WITH k AS (SELECT kind, id::text AS id, ts, user_name, repo, task, text, `+dist+` AS d, 0::bigint AS by
		  FROM knowledge WHERE embedding IS NOT NULL AND `+knowledgeActive+` AND ($3 = '' OR repo = $3)
		    AND ($5 = '' OR user_key = $5) ORDER BY `+order+` LIMIT $2),
		r AS (SELECT kind, id::text AS id, ts, user_name, repo, task, text, `+dist+` AS d, superseded_by AS by
		  FROM knowledge WHERE $6 AND superseded_by IS NOT NULL AND embedding IS NOT NULL AND duplicate_of IS NULL AND hidden_at IS NULL
		    AND ($3 = '' OR repo = $3) AND ($5 = '' OR user_key = $5) ORDER BY (`+dist+`) + 0 LIMIT $2),
		s AS (SELECT 'session' AS kind, id, heartbeat_at AS ts, user_name, repo, task,
		    'goal: ' || goal || ' | latest result: ' || progress AS text, `+dist+` AS d, 0::bigint AS by
		  FROM sessions WHERE embedding IS NOT NULL AND kind <> 'cron' AND ($3 = '' OR repo = $3)
		    AND ($5 = '' OR user_key = $5) ORDER BY `+order+` LIMIT $2)
		SELECT * FROM (SELECT * FROM k UNION ALL SELECT * FROM r UNION ALL SELECT * FROM s) u WHERE d < $4 ORDER BY by<>0, d`,
		vecText(vecs[0]), n, repo, s.cfg.Embed.SearchDistance, user, replaced)
	if err != nil {
		slog.Warn("teamx: semantic search failed", "err", err)
		return nil
	}
	hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[semHit])
	if err != nil {
		slog.Warn("teamx: semantic search failed", "err", err)
		return nil
	}
	return hits
}

type semHit struct {
	Kind, ID         string
	TS               time.Time
	User, Repo, Task string
	Text             string
	D                float64
	ReplacedBy       int64
}

// rrfK is the constant of reciprocal rank fusion.
const rrfK = 60

// fuse merges full-text hits (in rank order) and semantic hits (nearest first) by reciprocal
// rank fusion and keeps the best limit, replaced decisions last.
func (s *Service) fuse(fts []api.SearchHit, sem []semHit, limit int) []api.SearchHit {
	type cand struct {
		hit   api.SearchHit
		score float64
		order int
	}
	byKey := map[string]*cand{}
	var all []*cand
	add := func(h api.SearchHit, rank int) {
		k := h.Kind + "\x00" + h.ID
		if h.Kind != "session" {
			k = "k\x00" + h.ID
		}
		c := byKey[k]
		if c == nil {
			c = &cand{hit: h, order: len(all)}
			byKey[k] = c
			all = append(all, c)
		}
		c.score += 1 / float64(rrfK+rank+1)
	}
	for i, h := range fts {
		add(h, i)
	}
	now := s.now()
	for i, x := range sem {
		add(api.SearchHit{Kind: x.Kind, ID: x.ID, Snippet: clip(oneLine(x.Text, searchSnippetRunes*2), searchSnippetRunes),
			User: x.User, Repo: x.Repo, Task: x.Task, TS: x.TS.UTC().Format(time.RFC3339), When: ago(now, x.TS), ReplacedBy: x.ReplacedBy}, i)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if a, b := all[i].hit.ReplacedBy != 0, all[j].hit.ReplacedBy != 0; a != b {
			return b // replaced decisions last
		}
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return all[i].order < all[j].order
	})
	out := make([]api.SearchHit, 0, min(len(all), limit))
	for _, c := range all[:min(len(all), limit)] {
		out = append(out, c.hit)
	}
	return out
}
