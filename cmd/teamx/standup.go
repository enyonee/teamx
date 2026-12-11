package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/ident"
)

func (x *cli) standup(args []string) error {
	fs := newFlags("standup", x.errw)
	since := fs.String("since", "24h", "window: 12h, 24h, 7d …")
	repo := fs.String("repo", "", "repository (default: the one in the current directory)")
	user := fs.String("user", "", "only this person (name, e-mail or key)")
	all := fs.Bool("all", false, "all repositories")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: teamx standup [--since 24h] [--repo R] [--all] [--user U] [--json]")
	}
	r := *repo
	if r == "" && !*all {
		r = ident.Repo(x.cwd)
	}
	q := url.Values{"since": {*since}}
	if r != "" {
		q.Set("repo", r)
	}
	if *user != "" {
		q.Set("user", *user)
	}
	var out api.StandupResponse
	if err := x.call("GET", "/v1/standup?"+q.Encode(), nil, &out); err != nil {
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	scope := "all repositories"
	if r != "" {
		scope = r
	}
	if len(out.People) == 0 {
		fmt.Fprintf(x.out, "Standup for %s, last %s: nothing recorded.\n", scope, *since)
		return nil
	}
	fmt.Fprintf(x.out, "Standup for %s, last %s (since %s): %d %s\n", scope, *since, x.local(out.Since),
		len(out.People), plural(len(out.People), "person", "people"))
	for _, p := range out.People {
		fmt.Fprintf(x.out, "\n%s <%s>\n", p.User, p.UserKey)
		if len(p.Tasks) > 0 {
			fmt.Fprintf(x.out, "  tasks: %s\n", strings.Join(p.Tasks, ", "))
		}
		if len(p.Sessions) > 0 {
			fmt.Fprintf(x.out, "  sessions (%d):\n", len(p.Sessions))
		}
		for _, s := range p.Sessions {
			if s.Kind == "cron" {
				line := fmt.Sprintf("%s, %d scheduled %s, last %s", s.Agent, s.Runs, plural(s.Runs, "run", "runs"), x.age(s.Heartbeat))
				if r == "" && s.Repo != "" {
					line += ", " + s.Repo
				}
				fmt.Fprintf(x.out, "    - %s\n", line)
				if strings.TrimSpace(s.Result) != "" {
					fmt.Fprintf(x.out, "        latest: %s\n", oneLine(s.Result, 200))
				}
				continue
			}
			head := fmt.Sprintf("%s, %s, %d %s, last active %s", s.Agent, s.Status, s.Turns, plural(s.Turns, "turn", "turns"), x.age(s.Heartbeat))
			if r == "" && s.Repo != "" {
				head += ", " + s.Repo
			}
			if s.Task != "" {
				head += ", task " + s.Task
			}
			if s.Waiting != "" {
				head += ", " + s.Waiting
			}
			fmt.Fprintf(x.out, "    - %s\n", head)
			if strings.TrimSpace(s.Goal) != "" {
				fmt.Fprintf(x.out, "        goal:   %s\n", oneLine(s.Goal, 200))
			}
			if strings.TrimSpace(s.Result) != "" {
				fmt.Fprintf(x.out, "        result: %s\n", oneLine(s.Result, 300))
			}
		}
		if len(p.Decisions) > 0 {
			fmt.Fprintf(x.out, "  decisions (%d):\n", len(p.Decisions))
		}
		for _, d := range p.Decisions {
			fmt.Fprintf(x.out, "    - [%s] %s\n", d.Kind, oneLine(d.Text, 300))
		}
		if len(p.Asked) > 0 {
			fmt.Fprintf(x.out, "  asked (%d):\n", len(p.Asked))
		}
		for _, q := range p.Asked {
			fmt.Fprintf(x.out, "    - #%d to %s: %s [%s]\n", q.ID, q.Other, oneLine(q.Question, 200), q.Status)
			if q.Answer != "" {
				fmt.Fprintf(x.out, "        answer: %s\n", oneLine(q.Answer, 200))
			}
		}
		if len(p.Answered) > 0 {
			fmt.Fprintf(x.out, "  answered (%d):\n", len(p.Answered))
		}
		for _, q := range p.Answered {
			fmt.Fprintf(x.out, "    - #%d for %s: %s\n        answer: %s\n", q.ID, q.Other, oneLine(q.Question, 200), oneLine(q.Answer, 200))
		}
	}
	return nil
}

func (x *cli) local(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	return t.Local().Format("2006-01-02 15:04")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
