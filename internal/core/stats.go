package core

import (
	"context"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
)

// Stats counts the messages teammates sent each other in the last window: who started and
// answered them, how fast, and what is left unanswered. user (name, e-mail or key) keeps the
// messages sent by or to that person. Who started what is what the agents declared; rows without
// a declaration (older clients) count as unknown.
func (s *Service) Stats(ctx context.Context, window time.Duration, user string) (api.StatsResponse, error) {
	from := s.now().Add(-window)
	out := api.StatsResponse{Since: from.UTC().Format(time.RFC3339)}
	if strings.TrimSpace(user) != "" {
		k, _, err := s.resolveUser(ctx, s.pool, user)
		if err != nil {
			return out, err
		}
		out.User = k
	}
	st, an := &out.StartedDeclared, &out.AnsweredDeclared
	err := s.pool.QueryRow(ctx, `WITH m AS (SELECT initiator AS started, kind = 'fyi' AS fyi,
		    kind <> 'fyi' AND answer IS NOT NULL AS answered, COALESCE(answers->0->>'initiator', '') AS answerer,
		    agreed_at IS NOT NULL AS agreed, extract(epoch FROM answered_at - ts)::float8 AS secs,
		    kind <> 'fyi' AND answer IS NULL AS waiting, expires_at > now() AS fresh,
		    handed_at IS NOT NULL AS handed
		  FROM inbox WHERE ts >= $1 AND ($2 = '' OR from_user = $2 OR to_user = $2))
		SELECT count(*), count(*) FILTER (WHERE fyi),
		  count(*) FILTER (WHERE started = 'agent'), count(*) FILTER (WHERE started = 'operator'), count(*) FILTER (WHERE started = ''),
		  count(*) FILTER (WHERE answered), count(*) FILTER (WHERE answered AND answerer = 'agent'),
		  count(*) FILTER (WHERE answered AND answerer = 'operator'), count(*) FILTER (WHERE answered AND answerer = ''),
		  count(*) FILTER (WHERE answered AND started = 'agent' AND answerer = 'agent'), count(*) FILTER (WHERE agreed),
		  percentile_cont(0.5) WITHIN GROUP (ORDER BY secs) FILTER (WHERE answered),
		  count(*) FILTER (WHERE waiting), count(*) FILTER (WHERE waiting AND fresh),
		  count(*) FILTER (WHERE waiting AND fresh AND handed) FROM m`, from, out.User).Scan(
		&out.Messages, &out.FYI, &st.Agent, &st.Operator, &st.Unknown, &out.Answered, &an.Agent, &an.Operator, &an.Unknown,
		&out.Autonomous, &out.Agreed, &out.MedianAnswerSeconds, &out.Unanswered, &out.StillOpen, &out.WithOperator)
	return out, err
}
