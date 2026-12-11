package core

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A question to a person is addressed to one of their sessions, so that only that session's
// inbox follower wakes up (one agent reacts, not every open one). The addressee is the best of
// the person's sessions that can take it:
//
//  1. the same repository and task as the question (the asker's, or the ones the asker named),
//  2. the same repository,
//  3. the most recently active one.
//
// A session can take a question while it is open and not a scheduled run, and either works
// (fresh heartbeat) or follows the inbox (fresh follower poll, sessions.follow_at). With none,
// the question has no addressee: no follower wakes, the teamx block still shows it, and the
// first session that can take it becomes the addressee on the next inbox poll. An addressee
// that closes or goes quiet is replaced the same way.
//
// Only a follower wakes on a question, so a session that follows comes before every one that
// does not (the ranks above apply within each group), and an addressee that does not follow
// is replaced by a session that does as soon as one follows. While no session of the person
// follows, nothing wakes: every live session shows the question in its teamx block once (see
// inboxLines) until it is answered.
//
// An answer wakes the asking session (inbox.from_session). When that session does not follow
// the inbox and another session of the asker does, the answer not yet seen is readdressed to
// the follower that best fits the question's repository and task (readdressAnswers).

// followRefresh: a follower poll records itself at most this often.
const followRefresh = time.Minute

// sessionCanTake is the condition on sessions s (user_key $1, liveness cutoff $2).
const sessionCanTake = `s.user_key=$1 AND s.kind<>'cron'
	AND ((s.status='active' AND s.heartbeat_at > $2) OR s.follow_at > $2)`

// sessionFollows: session s follows the inbox (a fresh follower poll; liveness cutoff $2).
const sessionFollows = `COALESCE(s.follow_at > $2, false)`

// anyFollows: a session of user $1 that can take a question follows the inbox.
const anyFollows = `EXISTS (SELECT 1 FROM sessions s WHERE ` + sessionCanTake + ` AND ` + sessionFollows + `)`

// sessionRank orders sessions s for a question wanting repository r and task t (liveness
// cutoff $2, as in sessionCanTake): a session whose inbox follower polls (fresh follow_at)
// comes first, since only a follower wakes on the question; then the same repository and
// task, the same repository; then the latest heartbeat.
func sessionRank(r, t string) string {
	return sessionFollows + ` DESC, CASE WHEN ` + t + `<>'' AND s.task=` + t + ` AND (` + r + `='' OR s.repo=` + r + `) THEN 0
		WHEN ` + r + `<>'' AND s.repo=` + r + ` THEN 1 ELSE 2 END, s.heartbeat_at DESC, s.id`
}

// targetTask is the task a session is chosen by: a default branch says nothing about the work.
func targetTask(t string) string {
	t = strings.TrimSpace(t)
	if trivialTask(t) {
		return ""
	}
	return t
}

// pickSession returns the session of user that best fits repo and task ("": none can take it).
func (s *Service) pickSession(ctx context.Context, q db, user, repo, task string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT s.id FROM sessions s WHERE `+sessionCanTake+`
		ORDER BY `+sessionRank("$3::text", "$4::text")+` LIMIT 1`,
		user, s.now().Add(-liveWindow), repo, task).Scan(&id)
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

// retarget addresses user's open questions that have no addressee, one that can no longer
// take them, or one that does not follow the inbox while another session of user does, to the
// best session that can (see above); and readdresses the answers to user's questions (see
// readdressAnswers). It writes only what changes.
func (s *Service) retarget(ctx context.Context, q db, user string) error {
	now := s.now()
	if _, err := q.Exec(ctx, `WITH c AS (
		SELECT i.id, (SELECT s.id FROM sessions s WHERE `+sessionCanTake+`
			ORDER BY `+sessionRank("i.to_repo", "i.to_task")+` LIMIT 1) AS sid
		FROM inbox i WHERE i.to_user=$1 AND i.status IN ('pending','delivered') AND i.expires_at > $3
		  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=i.target_session AND `+sessionCanTake+`
		    AND (`+sessionFollows+` OR NOT `+anyFollows+`)))
		UPDATE inbox SET target_session=c.sid FROM c WHERE inbox.id=c.id AND inbox.target_session IS DISTINCT FROM c.sid`,
		user, now.Add(-liveWindow), now); err != nil {
		return err
	}
	return s.readdressAnswers(ctx, q, user, 0)
}

// readdressAnswers: an answer to user's question that user has not seen yet wakes the asking
// session; when that session does not follow the inbox and another session of user does, the
// answer is readdressed to the follower that best fits the question's repository and task, so
// that some agent of the asker wakes on it. id > 0 limits it to one question.
func (s *Service) readdressAnswers(ctx context.Context, q db, user string, id int64) error {
	_, err := q.Exec(ctx, `WITH c AS (
		SELECT i.id, (SELECT s.id FROM sessions s WHERE `+sessionCanTake+` AND `+sessionFollows+`
			ORDER BY `+sessionRank("i.repo", "i.task")+` LIMIT 1) AS sid
		FROM inbox i WHERE i.from_user=$1 AND i.status='answered' AND NOT i.outcome_seen AND ($3::bigint=0 OR i.id=$3::bigint)
		  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id=i.from_session AND `+sessionFollows+`))
		UPDATE inbox SET from_session=c.sid FROM c WHERE inbox.id=c.id AND c.sid IS NOT NULL AND inbox.from_session<>c.sid`,
		user, s.now().Add(-liveWindow), id)
	return err
}

// anyFollower reports whether a session of user that can take a question follows the inbox.
func (s *Service) anyFollower(ctx context.Context, q db, user string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT `+anyFollows, user, s.now().Add(-liveWindow)).Scan(&ok)
	return ok, err
}
