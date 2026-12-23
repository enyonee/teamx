package core

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/jackc/pgx/v5"
)

// Work overlaps and task handoffs.
//
// Overlaps: the agents report the files they change (touch events). When another person's
// live session in the same repository changed the same file within OverlapWindow, or works
// on the same task, both sessions are told once: the block gets an "Overlaps" section and
// the person a notice. Nothing is locked.
//
// Handoffs: when a session closes (session_end or the idle sweep), the server keeps what it
// leaves for the next session on the same task: goal, latest result, plan, the decisions it
// recorded and the files it changed. The first new session on that task gets a short
// "Handoff" section in its digest; team_handoff shows the full record.

const (
	// touchPathsMax bounds the paths of one touch event; touchPathRunes one path
	touchPathsMax  = 200
	touchPathRunes = 500
	// overlapOthers and overlapFiles cap the overlaps listed: other sessions, files per session
	overlapOthers = 5
	overlapFiles  = 4
	// handoffDecisions and handoffFiles cap what a handoff keeps
	handoffDecisions = 10
	handoffFiles     = 50
	// handoffShown: GET /v1/handoff returns the latest few handoffs of a task
	handoffShown = 3
	// touchRetention: touches are purged after this long (at least OverlapWindow); a closed
	// session that only changed files stays listed through sessions.edits
	touchRetention = 24 * time.Hour
	// overlapSeenRetention: overlaps shown to a session are forgotten after this long
	overlapSeenRetention = 7 * 24 * time.Hour
	// precheckShown caps the conflicts one precheck returns
	precheckShown = 20
)

// trivialTasks are default branches: everyone is "on" them, so they make no same-task
// overlap and no handoff.
var trivialTasks = []string{"", "main", "master", "production", "develop", "dev", "trunk", "HEAD"}

func trivialTask(t string) bool { return slices.Contains(trivialTasks, strings.TrimSpace(t)) }

// shownTask is the task as the team view shows it: a default branch is no task.
func shownTask(t string) string {
	if trivialTask(t) {
		return ""
	}
	return t
}

// cleanPaths normalises touched paths: relative, slash-separated, no "..", deduplicated.
func cleanPaths(in []string) []string {
	var out []string
	for _, p := range in {
		p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
		if p == "" {
			continue
		}
		p = strings.TrimPrefix(path.Clean("/"+p), "/")
		if p == "" || p == "." {
			continue
		}
		p = redact.String(clip(p, touchPathRunes))
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
		if len(out) == touchPathsMax {
			break
		}
	}
	return out
}

// touch records the files a session changed and answers with the overlaps they create.
func (s *Service) touch(ctx context.Context, tx pgx.Tx, ev *api.Event) (api.EventResponse, error) {
	paths := cleanPaths(ev.Paths)
	if len(paths) == 0 {
		return api.EventResponse{}, errf(http.StatusBadRequest, "paths required")
	}
	x, _, err := s.ownSession(ctx, tx, ev, true)
	if err != nil {
		return api.EventResponse{}, err
	}
	// the files belong to the repository of the event (a session may edit a sibling repository)
	if _, err := tx.Exec(ctx, `INSERT INTO touches(session_id,user_key,repo,path)
		SELECT $1,$2,$3,p FROM unnest($4::text[]) p
		ON CONFLICT (session_id,repo,path) DO UPDATE SET touched_at=now()`,
		x.ID, x.UserKey, ev.Repo, paths); err != nil {
		return api.EventResponse{}, err
	}
	if _, err := tx.Exec(ctx, "UPDATE sessions SET edits=true WHERE id=$1 AND NOT edits", x.ID); err != nil {
		return api.EventResponse{}, err
	}
	if x.Status != "active" {
		// a late touch of a closed session (e.g. from the spool after session_end): the files
		// join its handoff, and the session stays closed (ownSession kept its heartbeat)
		return api.EventResponse{}, s.refreshHandoffFiles(ctx, tx, x.ID)
	}
	if ev.Source != "" {
		// delivered late from the spool, or by a hook that cannot show the answer: the
		// overlaps reach the session on its next prompt (updates)
		return api.EventResponse{}, nil
	}
	items, err := s.overlaps(ctx, tx, x, ev.Repo, paths, false, ev.EventID)
	if err != nil || len(items) == 0 {
		return api.EventResponse{}, err
	}
	return api.EventResponse{Context: strings.Join(overlapLines(items), "\n"), Notice: overlapNotice(items)}, nil
}

// overlapItem is one overlap claimed for a session: another person's live session that
// changed Path (or works on the same task when Path is "").
type overlapItem struct {
	Other, User, UserKey, Task, Path, Goal string
}

// overlaps claims the overlaps of session x not shown to it before: files of x in repo
// (every repository when repo is ""; only paths, when given) changed by another person's live
// session within OverlapWindow, and with withTask other people's live sessions in the
// session's repository on the same task. A file of another repository than the session's is
// named "repo:path". Each (session, other session, file) is claimed once, in the same
// statement that finds it, under eventID (the touch whose answer shows it, "" for a prompt):
// a spooled redelivery of that touch releases its claims, its answer having been lost.
func (s *Service) overlaps(ctx context.Context, tx pgx.Tx, x *session, repo string, paths []string, withTask bool, eventID string) ([]overlapItem, error) {
	rows, err := tx.Query(ctx, `WITH mine AS (
		  SELECT repo, path FROM touches WHERE session_id=$1 AND ($2='' OR repo=$2)
		    AND touched_at > now() - make_interval(secs => $3) AND ($4::text[] IS NULL OR path = ANY($4))),
		files AS (
		  SELECT DISTINCT o.id, o.user_name, o.user_key, o.task,
		    CASE WHEN t.repo=$9 THEN t.path ELSE t.repo || ':' || t.path END AS path, o.goal
		  FROM mine m JOIN touches t ON t.repo=m.repo AND t.path=m.path AND t.user_key<>$5
		    AND t.touched_at > now() - make_interval(secs => $3)
		  JOIN sessions o ON o.id=t.session_id AND o.status='active'
		    AND o.heartbeat_at > now() - make_interval(secs => $6)),
		tasks AS (
		  SELECT o.id, o.user_name, o.user_key, o.task, ''::text AS path, o.goal FROM sessions o
		  WHERE $7 AND o.repo=$9 AND o.task=$8 AND o.status='active' AND o.user_key<>$5
		    AND o.heartbeat_at > now() - make_interval(secs => $6)),
		cand AS (SELECT * FROM files UNION ALL SELECT * FROM tasks),
		claimed AS (INSERT INTO overlap_seen(session_id, other_session_id, path, event_id)
		  SELECT $1, id, path, $10 FROM cand ON CONFLICT DO NOTHING RETURNING other_session_id, path)
		SELECT c.id, c.user_name, c.user_key, c.task, c.path, c.goal FROM cand c
		JOIN claimed k ON k.other_session_id=c.id AND k.path=c.path
		ORDER BY c.user_name, c.id, c.path`,
		x.ID, repo, s.cfg.OverlapWindow.Seconds(), paths, x.UserKey, liveWindow.Seconds(),
		withTask && !trivialTask(x.Task), x.Task, x.Repo, eventID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[overlapItem])
}

// overlapGroup is the overlaps with one other session.
type overlapGroup struct {
	Other, User, UserKey, Task string
	SameTask                   bool
	Files                      []string
}

func groupOverlaps(items []overlapItem) []overlapGroup {
	var out []overlapGroup
	idx := map[string]int{}
	for _, it := range items {
		i, ok := idx[it.Other]
		if !ok {
			i = len(out)
			idx[it.Other] = i
			out = append(out, overlapGroup{Other: it.Other, User: it.User, UserKey: it.UserKey, Task: it.Task})
		}
		if it.Path == "" {
			out[i].SameTask = true
		} else {
			out[i].Files = append(out[i].Files, it.Path)
		}
	}
	return out
}

// what describes an overlap group: "is changing a.go, b.go (+2) and works on the same task".
func (g overlapGroup) what() string {
	var parts []string
	if len(g.Files) > 0 {
		files := strings.Join(g.Files[:min(len(g.Files), overlapFiles)], ", ")
		if n := len(g.Files) - overlapFiles; n > 0 {
			files += fmt.Sprintf(" (+%d)", n)
		}
		parts = append(parts, "is changing "+files)
	}
	if g.SameTask {
		parts = append(parts, "works on the same task")
	}
	return strings.Join(parts, " and ")
}

func (g overlapGroup) who() string {
	return fmt.Sprintf("%s (session %s, task %s)", g.User, prefix(g.Other, 8), orDash(g.Task))
}

// overlapLines is the "Overlaps" section of the block.
func overlapLines(items []overlapItem) []string {
	groups := groupOverlaps(items)
	if len(groups) == 0 {
		return nil
	}
	lines := []string{"Overlaps with teammates' live sessions (nothing is locked: agree with them yourself who changes " +
		"what, team_ask with kind=agreement):"}
	for i, g := range groups {
		if i == overlapOthers {
			lines = append(lines, fmt.Sprintf("- (%d more sessions overlap: team_now shows them)", len(groups)-overlapOthers))
			break
		}
		lines = append(lines, fmt.Sprintf("- %s (%s; session %s, task %s) %s", g.User, g.UserKey, prefix(g.Other, 8),
			orDash(g.Task), g.what()))
	}
	return lines
}

// overlapNotice is the one-time notice for the person at the agent.
func overlapNotice(items []overlapItem) string {
	var lines []string
	for _, g := range groupOverlaps(items) {
		lines = append(lines, "teamx: overlap: "+g.who()+" "+g.what())
	}
	if len(lines) > noticeShown {
		more := len(lines) - noticeShown
		lines = append(lines[:noticeShown], fmt.Sprintf("teamx: %d more overlaps in team_now", more))
	}
	return strings.Join(lines, "\n")
}

// joinNotices joins non-empty notices.
func joinNotices(ns ...string) string {
	var out []string
	for _, n := range ns {
		if strings.TrimSpace(n) != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "\n")
}

// ---------------------------------------------------------------- handoffs

// saveHandoffs keeps what the closed sessions ids leave for the next session on their task.
// Sessions on a default branch and sessions that left nothing are skipped.
func (s *Service) saveHandoffs(ctx context.Context, q db, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO handoffs(session_id,user_key,user_name,agent,repo,task,goal,result,plan,
		  decisions,files,ended_at)
		SELECT s.id, s.user_key, s.user_name, s.agent, s.repo, s.task, s.goal, s.progress, s.plan, d.a, f.a,
		  COALESCE(s.ended_at, now())
		FROM sessions s
		CROSS JOIN LATERAL (SELECT ARRAY(SELECT k.text FROM knowledge k WHERE k.session_id=s.id AND k.duplicate_of IS NULL
		  ORDER BY k.id DESC LIMIT $3) AS a) d
		CROSS JOIN LATERAL (SELECT `+handoffFilesSQL("$4")+` AS a) f
		WHERE s.id = ANY($1) AND NOT (s.task = ANY($2))
		  AND (s.goal<>'' OR s.progress<>'' OR s.plan<>'' OR cardinality(d.a)>0 OR cardinality(f.a)>0)
		ON CONFLICT (session_id) DO UPDATE SET goal=excluded.goal, result=excluded.result, plan=excluded.plan,
		  decisions=excluded.decisions, files=excluded.files, ended_at=excluded.ended_at,
		  claimed_by=NULL, claimed_at=NULL`,
		ids, trivialTasks, handoffDecisions, handoffFiles)
	return err
}

// handoffFilesSQL is the files a session s changed, newest first, at most the parameter
// limit; a file of another repository than the session's is named "repo:path".
func handoffFilesSQL(limit string) string {
	return `ARRAY(SELECT CASE WHEN t.repo=s.repo THEN t.path ELSE t.repo || ':' || t.path END
		  FROM touches t WHERE t.session_id=s.id ORDER BY t.touched_at DESC, t.repo, t.path LIMIT ` + limit + `)`
}

// refreshHandoffFiles updates the files of the handoff of the closed session id after a late
// touch, or saves its handoff when it left none before.
func (s *Service) refreshHandoffFiles(ctx context.Context, tx pgx.Tx, id string) error {
	tag, err := tx.Exec(ctx, `UPDATE handoffs h SET files = (SELECT `+handoffFilesSQL("$2")+` FROM sessions s WHERE s.id=h.session_id)
		WHERE h.session_id=$1`, id, handoffFiles)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	return s.saveHandoffs(ctx, tx, []string{id})
}

const handoffCols = `session_id,user_key,user_name,agent,repo,task,goal,result,plan,decisions,files,ended_at`

func (s *Service) scanHandoff(row pgx.CollectableRow) (api.Handoff, error) {
	var h api.Handoff
	var t time.Time
	err := row.Scan(&h.Session, &h.UserKey, &h.User, &h.Agent, &h.Repo, &h.Task, &h.Goal, &h.Result, &h.Plan,
		&h.Decisions, &h.Files, &t)
	h.Session = prefix(h.Session, 8)
	h.EndedAt = t.UTC().Format(time.RFC3339)
	h.Ended = ago(s.now(), t)
	return h, err
}

// claimHandoff gives the new session x the latest handoff of its task when no session has
// received it yet (nil otherwise). A concurrent claim waits on the row lock and then finds it
// claimed, so one handoff reaches one new session.
func (s *Service) claimHandoff(ctx context.Context, tx pgx.Tx, x *session) (*api.Handoff, error) {
	if trivialTask(x.Task) {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `WITH latest AS (SELECT session_id FROM handoffs WHERE repo=$2 AND task=$3
		  ORDER BY ended_at DESC LIMIT 1 FOR UPDATE)
		UPDATE handoffs h SET claimed_by=$1, claimed_at=now() FROM latest
		WHERE h.session_id=latest.session_id AND h.claimed_by IS NULL AND h.session_id<>$1
		RETURNING `+prefixCols("h.", handoffCols), x.ID, x.Repo, x.Task)
	if err != nil {
		return nil, err
	}
	hs, err := pgx.CollectRows(rows, s.scanHandoff)
	if err != nil || len(hs) == 0 {
		return nil, err
	}
	return &hs[0], nil
}

func prefixCols(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i := range parts {
		parts[i] = p + strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ",")
}

// handoffLines is the short "Handoff" section of a digest.
func handoffLines(h *api.Handoff) []string {
	if h == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("Handoff: the last session on task %s (%s, %s, closed %s) left this; "+
		"team_handoff shows it in full:", h.Task, h.User, orDash(h.Agent), h.Ended)}
	add := func(label, text string, n int) {
		if t := oneLine(text, n); t != "" {
			lines = append(lines, "  "+label+": "+t)
		}
	}
	add("goal", h.Goal, 200)
	add("result", h.Result, 300)
	add("plan", h.Plan, 200)
	add("decisions", strings.Join(h.Decisions, "; "), 300)
	if len(h.Files) > 0 {
		files := strings.Join(h.Files[:min(len(h.Files), 8)], ", ")
		if n := len(h.Files) - 8; n > 0 {
			files += fmt.Sprintf(" (+%d)", n)
		}
		add("files changed", files, 300)
	}
	return lines
}

// Handoffs returns the latest handoffs of a task in a repository (every repository when repo
// is empty), newest first.
func (s *Service) Handoffs(ctx context.Context, repo, task string) (api.HandoffResponse, error) {
	out := api.HandoffResponse{Handoffs: []api.Handoff{}}
	if strings.TrimSpace(task) == "" {
		return out, errf(http.StatusBadRequest, "task required")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+handoffCols+` FROM handoffs WHERE task=$1 AND ($2='' OR repo=$2)
		ORDER BY ended_at DESC LIMIT $3`, task, repo, handoffShown)
	if err != nil {
		return out, err
	}
	hs, err := pgx.CollectRows(rows, s.scanHandoff)
	if err != nil {
		return out, err
	}
	if hs != nil {
		out.Handoffs = hs
	}
	return out, nil
}

// Precheck answers, before an agent edits files, which of them another person's live session
// changed within OverlapWindow. Read-only and one statement: the actor's key is mapped to its
// person (merged keys are one person) inside the query; touches_repo_path_ts finds the files.
func (s *Service) Precheck(ctx context.Context, r api.PrecheckRequest) (api.PrecheckResponse, error) {
	out := api.PrecheckResponse{Conflicts: []api.PrecheckConflict{}}
	key := strings.ToLower(strings.TrimSpace(r.UserKey))
	if key == "" {
		return out, errf(http.StatusBadRequest, "user_key required")
	}
	paths := cleanPaths(r.Paths)
	if len(paths) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (t.path, o.id) t.path, o.user_name, o.id, o.task, t.touched_at
		FROM touches t JOIN sessions o ON o.id=t.session_id
		WHERE t.repo=$1 AND t.path = ANY($2) AND t.touched_at > now() - make_interval(secs => $3)
		  AND t.session_id <> $4 AND o.status='active' AND o.heartbeat_at > now() - make_interval(secs => $5)
		  AND o.user_key <> COALESCE((SELECT p.alias_of FROM people p WHERE p.user_key=$6), $6)
		ORDER BY t.path, o.id, t.touched_at DESC LIMIT $7`,
		clip(r.Repo, 200), paths, s.cfg.OverlapWindow.Seconds(), clip(r.Session, 128), liveWindow.Seconds(), key, precheckShown)
	if err != nil {
		return out, err
	}
	cs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.PrecheckConflict, error) {
		var c api.PrecheckConflict
		var ts time.Time
		err := row.Scan(&c.Path, &c.User, &c.Session, &c.Task, &ts)
		c.Session = prefix(c.Session, 8)
		c.LastTouch = ts.UTC().Format(time.RFC3339)
		return c, err
	})
	if err != nil {
		return out, err
	}
	if cs != nil {
		out.Conflicts = cs
	}
	return out, nil
}
