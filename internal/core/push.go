package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Push: instead of polling, an inbox follower or a feed watcher holds a WebSocket (GET /v1/ws)
// and the server pushes what it would have listed. Writers do nothing for it: triggers of
// migration 11 send a Postgres NOTIFY from the transaction that writes a feed event or changes
// an inbox row the follow stream reports (a new question, its answer, a new addressee). The
// notification arrives at commit; its payload only names the row. Each server process holds
// one LISTEN connection (Listen) and reads each notified row once (InboxItemByID,
// FeedItemByID) for all its subscribers.

// PushNote is the payload of one notification.
type PushNote struct {
	// T: "i" an inbox row, "f" a feed event.
	T  string `json:"t"`
	ID int64  `json:"id"`
	// inbox: the recipient and the asker (primary keys), the addressee session and the asking one
	To          string `json:"to,omitempty"`
	From        string `json:"from,omitempty"`
	Target      string `json:"ts,omitempty"`
	FromSession string `json:"fs,omitempty"`
	// feed: the event's repository
	Repo string `json:"r,omitempty"`
}

// PushFrame is one WebSocket message from the server. An inbox frame carries what GET
// /v1/inbox lists for the subscriber (Snapshot: the whole list, else one changed item); a feed
// frame carries events as GET /v1/feed returns them.
type PushFrame struct {
	Type     string      `json:"type"` // inbox | feed
	Snapshot bool        `json:"snapshot,omitempty"`
	ToMe     []InboxItem `json:"to_me,omitempty"`
	FromMe   []InboxItem `json:"from_me,omitempty"`
	Events   []FeedItem  `json:"events,omitempty"`
}

// Inbox returns the frame as the map GET /v1/inbox answers with.
func (f PushFrame) Inbox() map[string][]InboxItem {
	return map[string][]InboxItem{"to_me": f.ToMe, "from_me": f.FromMe}
}

// listenWait bounds one wait for a notification; then the connection is checked.
var listenWait = 30 * time.Second

// Listen holds one dedicated connection that listens to this schema's channel and calls fn
// with each notification, in commit order, until ctx ends or the connection fails (the error
// is returned; the caller reconnects and resynchronises its subscribers: notifications sent
// while no one listens are lost). ready is called once LISTEN is in effect.
func (s *Service) Listen(ctx context.Context, ready func(), fn func(PushNote)) error {
	cfg := s.pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = "teamx-listen"
	cfg.RuntimeParams["statement_timeout"] = "5s"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()
	var schema string
	if err := conn.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{"teamx_" + schema}.Sanitize()); err != nil {
		return err
	}
	ready()
	for {
		wctx, cancel := context.WithTimeout(ctx, listenWait)
		n, err := conn.WaitForNotification(wctx)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || (err != nil && strings.Contains(err.Error(), "timeout")) {
			// quiet: make sure the connection is still there (a dead peer sends nothing)
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = conn.Ping(pctx)
			cancel()
			if err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		var note PushNote
		if json.Unmarshal([]byte(n.Payload), &note) == nil && note.ID > 0 {
			fn(note)
		}
	}
}

// inboxSelect lists inbox rows for scanInbox.
const inboxSelect = `SELECT id, ts, from_user, to_user, repo, question, auto_answer,
	CASE WHEN status IN ('pending','delivered') AND expires_at < now() THEN 'expired' ELSE status END,
	answer, answered_at, expires_at, hops, COALESCE(target_session,''), from_session,
	kind, initiator, answers, agreed_at IS NOT NULL, handed_at,
	CASE WHEN topic_session <> target_session THEN topic_session ELSE '' END FROM inbox`

func scanInbox(r pgx.Row) (InboxItem, error) {
	var x InboxItem
	err := r.Scan(&x.ID, &x.TS, &x.From, &x.To, &x.Repo, &x.Question, &x.AutoAnswer, &x.Status, &x.Answer,
		&x.AnsweredAt, &x.ExpiresAt, &x.Hops, &x.TargetSession, &x.FromSession, &x.Kind, &x.Initiator, &x.Answers, &x.Agreed,
		&x.ToOperatorAt, &x.TopicSession)
	x.mark()
	return x, err
}

// InboxItemByID reads one inbox row as GET /v1/inbox lists it.
func (s *Service) InboxItemByID(ctx context.Context, id int64) (InboxItem, error) {
	return scanInbox(s.pool.QueryRow(ctx, inboxSelect+" WHERE id=$1", id))
}

// FeedItemByID reads one feed event as GET /v1/feed lists it.
func (s *Service) FeedItemByID(ctx context.Context, id int64) (FeedItem, error) {
	var x FeedItem
	err := s.pool.QueryRow(ctx, `SELECT id, ts, user_name, user_key, repo, task, kind, text, session_id
		FROM events WHERE id=$1`, id).Scan(&x.ID, &x.TS, &x.User, &x.UserKey, &x.Repo, &x.Task, &x.Kind, &x.Text,
		&x.SessionID)
	return x, err
}

// CanonUser returns the primary key of a person's key (as GET /v1/inbox resolves ?user=).
func (s *Service) CanonUser(ctx context.Context, user string) (string, error) {
	return s.canonKey(ctx, s.pool, strings.ToLower(strings.TrimSpace(user)))
}

// FollowTouch does for a session whose follower holds a WebSocket what its poll did: records
// that it follows (a session closed by Sweep stays open while it does) and addresses the user's
// undelivered questions without an open addressee. Call it about once a minute; user is a primary key.
func (s *Service) FollowTouch(ctx context.Context, user, session string) error {
	if session != "" {
		if err := s.followPoll(ctx, s.pool, user, clip(strings.TrimSpace(session), 128)); err != nil {
			return err
		}
	}
	return s.retarget(ctx, s.pool, user, session)
}
