package core

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/enyonee/teamx/internal/api"
)

const (
	// StandupMaxWindow is the longest window a standup may cover.
	StandupMaxWindow = 30 * 24 * time.Hour
	standupLimit     = 200 // rows per kind: a standup is a digest, not an export
)

var sinceRx = regexp.MustCompile(`^(\d+)\s*([smhdw])$`)

// ParseSince reads a window such as 90m, 24h, 7d or 2w (Go durations also work).
func ParseSince(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 24 * time.Hour, nil
	}
	var d time.Duration
	if m := sinceRx.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour,
			"d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
		d = time.Duration(n) * unit
	} else if pd, err := time.ParseDuration(s); err == nil {
		d = pd
	} else {
		return 0, errf(http.StatusBadRequest, "since %q: use a number and a unit, e.g. 12h, 24h, 7d", s)
	}
	if d < time.Minute || d > StandupMaxWindow {
		return 0, errf(http.StatusBadRequest, "since %q: the window must be between 1 minute and 30 days", s)
	}
	return d, nil
}

// Standup lists, per person, what happened in the last `window`: sessions with their goal and
// latest result, decisions recorded, questions asked and answered. repo and user (name, e-mail
// or key) are optional filters. Stored data only; every query is bounded by an index on time.
func (s *Service) Standup(ctx context.Context, window time.Duration, repo, user string) (api.StandupResponse, error) {
	from := s.now().Add(-window)
	out := api.StandupResponse{Since: from.UTC().Format(time.RFC3339), People: []api.StandupPerson{}}
	userKey := ""
	if strings.TrimSpace(user) != "" {
		k, _, err := s.resolveUser(ctx, s.pool, user)
		if err != nil {
			return out, err
		}
		userKey = k
	}
	people := map[string]*api.StandupPerson{}
	last := map[string]time.Time{}
	get := func(key, name string, t time.Time) *api.StandupPerson {
		p := people[key]
		if p == nil {
			p = &api.StandupPerson{User: name, UserKey: key, Tasks: []string{}, Sessions: []api.StandupSession{},
				Decisions: []api.StandupDecision{}, Asked: []api.StandupQuestion{}, Answered: []api.StandupQuestion{}}
			people[key] = p
		}
		if p.User == "" {
			p.User = name
		}
		if t.After(last[key]) {
			last[key] = t
		}
		return p
	}
	filter := func(args []any, repoCol, userCol string) (string, []any) {
		sql := ""
		if repo != "" {
			args = append(args, repo)
			sql += " AND " + repoCol + "=$" + strconv.Itoa(len(args))
		}
		if userKey != "" {
			args = append(args, userKey)
			sql += " AND " + userCol + "=$" + strconv.Itoa(len(args))
		}
		return sql, args
	}

	// sessions
	where, args := filter([]any{from}, "repo", "user_key")
	rows, err := s.pool.Query(ctx, `SELECT id,user_key,user_name,agent,repo,task,goal,progress,status,turns,started_at,heartbeat_at,
		kind,waiting_since FROM sessions WHERE heartbeat_at >= $1 AND `+sessionShown+where+` ORDER BY heartbeat_at DESC LIMIT `+strconv.Itoa(standupLimit), args...)
	if err != nil {
		return out, err
	}
	type srow struct {
		id, key, name, agent, repo, task, goal, progress, status string
		turns                                                    int
		started, hb                                              time.Time
		kind                                                     string
		waiting                                                  *time.Time
	}
	srows, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (srow, error) {
		var x srow
		err := r.Scan(&x.id, &x.key, &x.name, &x.agent, &x.repo, &x.task, &x.goal, &x.progress, &x.status, &x.turns, &x.started, &x.hb,
			&x.kind, &x.waiting)
		return x, err
	})
	if err != nil {
		return out, err
	}
	// scheduled runs (Hermes cron jobs) of a person make one line: rows come newest first
	cron := map[string]int{}
	for _, x := range srows {
		p := get(x.key, x.name, x.hb)
		if x.kind == "cron" {
			if i, ok := cron[x.key]; ok {
				c := &p.Sessions[i]
				c.Runs++
				c.Goal = fmt.Sprintf("%d scheduled cron runs", c.Runs)
				c.Started = x.started.UTC().Format(time.RFC3339)
				c.Turns += x.turns
				continue
			}
			cron[x.key] = len(p.Sessions)
			p.Sessions = append(p.Sessions, api.StandupSession{Session: prefix(x.id, 8), Agent: x.agent, Repo: x.repo,
				Status: x.status, Kind: "cron", Runs: 1, Goal: "1 scheduled cron run", Result: x.progress, Turns: x.turns,
				Started: x.started.UTC().Format(time.RFC3339), Heartbeat: x.hb.UTC().Format(time.RFC3339)})
			continue
		}
		var w time.Duration
		if x.status == "active" && x.waiting != nil && !x.hb.After(*x.waiting) {
			if d := s.now().Sub(*x.waiting); d >= waitingAfter {
				w = d
			}
		}
		p.Sessions = append(p.Sessions, api.StandupSession{Session: prefix(x.id, 8), Agent: x.agent, Repo: x.repo, Task: shownTask(x.task),
			Status: x.status, Goal: x.goal, Result: x.progress, Turns: x.turns, Waiting: waitingText(w),
			Started: x.started.UTC().Format(time.RFC3339), Heartbeat: x.hb.UTC().Format(time.RFC3339)})
		if !trivialTask(x.task) && !contains(p.Tasks, x.task) {
			p.Tasks = append(p.Tasks, x.task)
		}
	}

	// decisions, findings, lessons
	where, args = filter([]any{from}, "repo", "user_key")
	rows, err = s.pool.Query(ctx, `SELECT user_key,user_name,repo,task,kind,text,ts FROM knowledge WHERE ts >= $1 AND duplicate_of IS NULL`+where+
		` ORDER BY ts DESC LIMIT `+strconv.Itoa(standupLimit), args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var key, name, rp, task, kind, text string
		var ts time.Time
		if err := rows.Scan(&key, &name, &rp, &task, &kind, &text, &ts); err != nil {
			rows.Close()
			return out, err
		}
		p := get(key, name, ts)
		p.Decisions = append(p.Decisions, api.StandupDecision{Kind: kind, Repo: rp, Task: task, Text: text, When: ts.UTC().Format(time.RFC3339)})
		if !trivialTask(task) && !contains(p.Tasks, task) {
			p.Tasks = append(p.Tasks, task)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	// questions asked (by from_user, created in the window) and answered (by to_user, in the window)
	where, args = filter([]any{from}, "repo", "from_user")
	rows, err = s.pool.Query(ctx, `SELECT id,from_user,from_name,to_name,repo,question,
		CASE WHEN status IN ('pending','delivered') AND expires_at < now() THEN 'expired' ELSE status END,
		COALESCE(answer,''),ts FROM inbox WHERE ts >= $1`+where+` ORDER BY ts DESC LIMIT `+strconv.Itoa(standupLimit), args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var q api.StandupQuestion
		var key, name string
		var ts time.Time
		if err := rows.Scan(&q.ID, &key, &name, &q.Other, &q.Repo, &q.Question, &q.Status, &q.Answer, &ts); err != nil {
			rows.Close()
			return out, err
		}
		q.When = ts.UTC().Format(time.RFC3339)
		p := get(key, name, ts)
		p.Asked = append(p.Asked, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	where, args = filter([]any{from}, "repo", "to_user")
	rows, err = s.pool.Query(ctx, `SELECT id,to_user,to_name,from_name,repo,question,status,COALESCE(answer,''),answered_at
		FROM inbox WHERE answered_at >= $1`+where+` ORDER BY answered_at DESC LIMIT `+strconv.Itoa(standupLimit), args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var q api.StandupQuestion
		var key, name string
		var ts time.Time
		if err := rows.Scan(&q.ID, &key, &name, &q.Other, &q.Repo, &q.Question, &q.Status, &q.Answer, &ts); err != nil {
			rows.Close()
			return out, err
		}
		q.When = ts.UTC().Format(time.RFC3339)
		p := get(key, name, ts)
		p.Answered = append(p.Answered, q)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	for _, p := range people {
		out.People = append(out.People, *p)
	}
	sort.Slice(out.People, func(i, j int) bool {
		a, b := out.People[i], out.People[j]
		if !last[a.UserKey].Equal(last[b.UserKey]) {
			return last[a.UserKey].After(last[b.UserKey])
		}
		return a.UserKey < b.UserKey
	})
	return out, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
