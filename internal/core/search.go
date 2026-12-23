package core

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/jackc/pgx/v5"
)

const (
	searchDefaultLimit = 8
	searchMaxLimit     = 25
	searchMaxWords     = 12
	searchSnippetRunes = 320
	// searchCandidates bounds what each source (knowledge, sessions) contributes before the
	// final ranking; the final list is cut to the requested limit.
	searchCandidates = 60
)

var searchWordRx = regexp.MustCompile(`[\p{L}\p{N}]{2,}`)

// searchTerms turns a free-text query into prefix terms: lower-cased words, a long word cut
// to its first 6 letters (so "решения" finds "решение"), each matched as a prefix. Only
// letters and digits survive, so the terms are safe inside a tsquery.
func searchTerms(q string) []string {
	var out []string
	for _, w := range searchWordRx.FindAllString(strings.ToLower(q), -1) {
		w = prefix(w, 6)
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
		if len(out) == searchMaxWords {
			break
		}
	}
	return out
}

func tsquery(terms []string, op string) string {
	parts := make([]string, len(terms))
	for i, t := range terms {
		parts[i] = "'" + t + "':*"
	}
	return strings.Join(parts, op)
}

// Search finds decisions, findings and lessons (team_remember, "Decision:" lines) and session
// summaries (goal, plan, latest result) in every repository, or in repo when given. Words
// are AND-ed; when nothing contains all of them, any word matches. Ranking is ts_rank
// weighted by recency; snippets come from ts_headline. With semantic search on (embed.go)
// the nearest items by meaning are fused in by reciprocal rank fusion. Replaced decisions come
// after everything else, with what replaced them; hidden ones are left out.
func (s *Service) Search(ctx context.Context, query, repo string, limit int) (api.SearchResponse, error) {
	query = redact.String(query) // clients do it too; the query goes to the embedding API
	out := api.SearchResponse{Query: strings.TrimSpace(query), Hits: []api.SearchHit{}}
	terms := searchTerms(query)
	if len(terms) == 0 {
		return out, errf(400, "q needs at least one word of 2+ letters or digits")
	}
	if limit <= 0 {
		limit = searchDefaultLimit
	}
	limit = min(limit, searchMaxLimit)
	// the query embedding (at most queryEmbedTimeout) runs while full-text search does; with
	// semantic search on, more full-text candidates go into the fusion
	n := limit
	var semc chan []semHit
	if s.cfg.Embed.enabled() {
		n = min(limit*3, searchCandidates)
		semc = make(chan []semHit, 1)
		go func() { semc <- s.semantic(ctx, query, repo, "", n, true) }()
	}
	for _, op := range []string{" & ", " | "} {
		if op == " | " && len(terms) == 1 {
			break
		}
		hits, err := s.search(ctx, tsquery(terms, op), repo, n)
		if err != nil {
			if semc != nil {
				<-semc
			}
			return out, err
		}
		if len(hits) > 0 {
			out.Hits = hits
			break
		}
	}
	var sem []semHit
	if semc != nil {
		sem = <-semc
	}
	if len(sem) > 0 {
		out.Hits = s.fuse(out.Hits, sem, limit)
	} else if len(out.Hits) > limit {
		out.Hits = out.Hits[:limit]
	}
	return out, s.markReplaced(ctx, out.Hits)
}

func (s *Service) search(ctx context.Context, tsq, repo string, limit int) ([]api.SearchHit, error) {
	// score: rank, up to 1.5x for fresh items falling to 0.5x for old ones (half-life ~30 days)
	const score = `ts_rank(tsv, $1::tsquery) * (0.5 + 1.0 / (1 + extract(epoch FROM now() - %s) / 2592000))`
	// arguments: $1 tsquery, $2 candidates per source, $3 limit, $4 repository
	where := "tsv @@ $1::tsquery"
	args := []any{pgx.QueryExecModeExec, tsq, searchCandidates, limit}
	if repo != "" {
		where += " AND repo = $4"
		args = append(args, repo)
	}
	// $1 is cast to tsquery rather than built by to_tsquery in FROM: the planner then sees a
	// constant, estimates its selectivity and uses the GIN indexes. Plan per call
	// (QueryExecModeExec): a generic plan ignores the selectivity too.
	sql := `WITH k AS (SELECT kind, id::text AS id, ts, user_name, repo, task, text, ` + strings.Replace(score, "%s", "ts", 1) + ` AS score,
	             COALESCE(superseded_by, 0) AS by
	      FROM knowledge WHERE ` + where + ` AND duplicate_of IS NULL AND hidden_at IS NULL
	      ORDER BY superseded_by IS NOT NULL, score DESC LIMIT $2),
	s AS (SELECT 'session' AS kind, id, heartbeat_at AS ts, user_name, repo, task,
	             'goal: ' || goal || ' | plan: ' || plan || ' | latest result: ' || progress AS text,
	             ` + strings.Replace(score, "%s", "heartbeat_at", 1) + ` AS score, 0::bigint AS by
	      FROM sessions WHERE ` + where + ` ORDER BY score DESC LIMIT $2),
	top AS (SELECT * FROM (SELECT * FROM k UNION ALL SELECT * FROM s) u ORDER BY by<>0, score DESC, ts DESC LIMIT $3)
	SELECT kind, id, ts, user_name, repo, task,
	       ts_headline('simple', text, $1::tsquery, 'StartSel=«,StopSel=»,MaxWords=40,MinWords=12,MaxFragments=2,FragmentDelimiter= … '), by
	FROM top ORDER BY by<>0, score DESC, ts DESC`
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	now := s.now()
	hits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.SearchHit, error) {
		var h api.SearchHit
		var ts time.Time
		var snippet string
		err := r.Scan(&h.Kind, &h.ID, &ts, &h.User, &h.Repo, &h.Task, &snippet, &h.ReplacedBy)
		h.Snippet = clip(oneLine(snippet, searchSnippetRunes*2), searchSnippetRunes)
		h.TS = ts.UTC().Format(time.RFC3339)
		h.When = ago(now, ts)
		return h, err
	})
	return hits, err
}
