package core

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Which session a question or an answer reaches (v0.3.6).
//
// A question to a person is addressed to one of their sessions: the one where the person last
// sent a message (sessions.last_prompt_at, set by a prompt the person typed; not by a wake-up
// notification or a scheduled run). Only that session's inbox follower wakes on it and only its
// teamx block shows it; the person's other sessions neither show it nor wake. A session can take
// a question while it is open (not closed by its agent; one closed by Sweep for an idle operator
// counts while its inbox follower still polls) and is not a scheduled run (kind cron). With no
// such session the question has no addressee and nothing shows it until one opens.
//
// A follow-up (a question with a parent) belongs to a conversation: it goes to the person's
// session that took part in the parent question, as the asking or the asked one, while that
// session can take it; else the rule above applies.
//
// An addressee that closes before the question was delivered is replaced by the open session
// with the next latest prompt (retarget); a delivered question stays where it was shown.
//
// An answer reaches only the session that asked (inbox.from_session, which the MCP server and
// the CLI name). There is no other delivery: when the asking session is unknown (an older
// client) or closed, the answer wakes no one and no teamx block shows it; it stays in the inbox
// (team_inbox, `teamx inbox`).

// followRefresh: a follower poll records itself at most this often.
const followRefresh = time.Minute

// sessionOpen is the condition on sessions s (user_key $1, liveness cutoff $2) that can take a
// question: open and not a scheduled run. sessionEnd clears follow_at, and followPoll does not
// record a poll of a session closed by its agent.
const sessionOpen = `s.user_key=$1 AND s.kind<>'cron' AND (s.status='active' OR s.follow_at > $2)`

// sessionOrder orders the sessions that can take a question: the latest prompt of the person
// first; sessions without one after, the latest heartbeat first.
const sessionOrder = `s.last_prompt_at DESC NULLS LAST, s.heartbeat_at DESC, s.id`

// targetTask is the task recorded with a question: a default branch says nothing about the work.
func targetTask(t string) string {
	t = strings.TrimSpace(t)
	if trivialTask(t) {
		return ""
	}
	return t
}

// pickSession returns the session of user a question goes to ("": none can take it).
func (s *Service) pickSession(ctx context.Context, q db, user string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT s.id FROM sessions s WHERE `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 1`,
		user, s.now().Add(-liveWindow)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// threadSession returns the session of user that took part in question parent, as the asking or
// the asked one ("": none that can take a question now).
func (s *Service) threadSession(ctx context.Context, q db, user string, parent int64) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT s.id FROM inbox i JOIN sessions s ON s.id IN (i.from_session, i.target_session)
		WHERE i.id=$3 AND `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 1`,
		user, s.now().Add(-liveWindow), parent).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ownedSession returns id when it names a session of user ("" otherwise).
func ownedSession(ctx context.Context, q db, user, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	var owner string
	err := q.QueryRow(ctx, "SELECT user_key FROM sessions WHERE id=$1", id).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || owner != user {
		return "", nil
	}
	return id, err
}

// followPoll records a poll of session's inbox follower. A session closed by its agent stays
// closed; one closed by Sweep for an idle operator (ended_at = heartbeat_at) still follows.
// A session of another person is refused; an unknown one is not recorded.
func (s *Service) followPoll(ctx context.Context, q db, user, session string) error {
	var owner string
	err := q.QueryRow(ctx, "SELECT user_key FROM sessions WHERE id=$1", session).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if owner != user {
		return errf(http.StatusForbidden, "session belongs to another user")
	}
	now := s.now()
	_, err = q.Exec(ctx, `UPDATE sessions SET follow_at=$2 WHERE id=$1
		AND (status='active' OR ended_at=heartbeat_at) AND (follow_at IS NULL OR follow_at < $3)`,
		session, now, now.Add(-followRefresh))
	return err
}

// retarget addresses user's questions not delivered yet that have no addressee or one that can
// no longer take them to the open session with the latest prompt (see above). It writes only
// what changes.
func (s *Service) retarget(ctx context.Context, q db, user string) error {
	now := s.now()
	_, err := q.Exec(ctx, `WITH c AS (
		SELECT i.id, (SELECT s.id FROM sessions s WHERE `+sessionOpen+` ORDER BY `+sessionOrder+` LIMIT 1) AS sid
		FROM inbox i WHERE i.to_user=$1 AND i.status='pending' AND i.expires_at > $3
		  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=i.target_session AND `+sessionOpen+`))
		UPDATE inbox SET target_session=c.sid FROM c WHERE inbox.id=c.id AND inbox.target_session IS DISTINCT FROM c.sid`,
		user, now.Add(-liveWindow), now)
	return err
}
