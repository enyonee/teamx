package core

import (
	"context"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/enyonee/teamx/internal/api"
	"github.com/jackc/pgx/v5"
)

// Announce puts one message for information into the inbox of every teammate and lists whom it
// reached. It is the operator's to decide, so it is refused unless the client declares
// initiator=operator; the server cannot check that the operator really said so. Left out: the
// author, merged keys, people not seen for AnnounceIdle and those matching AnnounceSkip. Each
// person gets the message as from Ask (kind fyi), so repeating a call that was cut short sends it
// only to those who lack it.
func (s *Service) Announce(ctx context.Context, r api.AnnounceRequest) (api.AnnounceResponse, error) {
	out := api.AnnounceResponse{Recipients: []api.Recipient{}}
	if err := checkActor(&r.Actor); err != nil {
		return out, err
	}
	if strings.TrimSpace(r.Text) == "" {
		return out, errf(http.StatusBadRequest, "text required")
	}
	if len([]rune(strings.TrimSpace(r.Text))) > maxQuestionRunes {
		return out, errf(http.StatusBadRequest, "text is longer than %d characters: shorten it, nothing was sent", maxQuestionRunes)
	}
	if r.Initiator != api.ByOperator {
		return out, errf(http.StatusForbidden, "an announcement to the whole team goes out only at the operator's word: "+
			"ask your operator, then send it with initiator=operator")
	}
	if err := s.tx(ctx, func(tx pgx.Tx) error { // the author under their primary key, to leave them out
		if err := s.canon(ctx, tx, &r.Actor, false); err != nil {
			return err
		}
		return s.touchPerson(ctx, tx, r.Actor)
	}); err != nil {
		return out, err
	}
	rows, err := s.pool.Query(ctx, `SELECT user_key, name, email FROM people WHERE alias_of IS NULL AND user_key <> $1
		AND last_seen > now() - make_interval(secs => $2) ORDER BY name, user_key`, r.Actor.Key(), s.cfg.AnnounceIdle.Seconds())
	if err != nil {
		return out, err
	}
	type person struct{ Key, Name, Email string }
	people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[person])
	if err != nil {
		return out, err
	}
	for _, p := range people {
		if slices.ContainsFunc(s.cfg.AnnounceSkip, func(pat string) bool {
			key, _ := path.Match(strings.ToLower(pat), strings.ToLower(p.Key))
			mail, _ := path.Match(strings.ToLower(pat), strings.ToLower(p.Email))
			return key || mail
		}) {
			continue
		}
		a, err := s.Ask(ctx, api.AskRequest{Actor: r.Actor, ToUser: p.Key, Question: r.Text, Repo: r.Repo, Task: r.Task,
			SessionID: r.SessionID, Kind: api.KindFYI, Initiator: r.Initiator})
		if err != nil {
			out.Failed = append(out.Failed, p.Name+" ("+p.Key+")")
			continue
		}
		out.Recipients = append(out.Recipients, api.Recipient{UserKey: p.Key, Name: p.Name, MessageID: a.QuestionID, Duplicate: a.Duplicate})
	}
	out.Note = "The message is in the inbox of the people listed, for information; each sees it once, when they next work with their agent."
	if len(out.Failed) > 0 {
		out.Note += " It did not reach those under failed: the same call again sends it only to them."
	}
	return out, nil
}
