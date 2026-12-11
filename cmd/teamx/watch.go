package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/ident"
)

// feed kinds shown by default; --all adds the per-turn chatter
var watchLabels = map[string]string{
	"session_start": "session",
	"prompt":        "goal",
	"question":      "question",
	"answer":        "answer",
	"knowledge":     "decision",
	"session_end":   "ended",
	"turn":          "turn",
	"subagent":      "subagent",
}

var watchQuiet = map[string]bool{"turn": true, "subagent": true}

func (x *cli) watch(ctx context.Context, args []string) error {
	fs := newFlags("watch", x.errw)
	repo := fs.String("repo", "", "repository (default: the one in the current directory)")
	all := fs.Bool("all", false, "all repositories")
	chatter := fs.Bool("turns", false, "also show every turn summary and subagent result")
	interval := fs.Duration("interval", 2*time.Second, "how often to ask the server")
	tail := fs.Int("last", 10, "how many recent events to show first")
	asJSON := fs.Bool("json", false, "one JSON object per line")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: teamx watch [--repo R] [--all] [--turns] [--last N] [--interval 2s] [--json]")
	}
	r := *repo
	if r == "" && !*all {
		r = ident.Repo(x.cwd)
	}
	q := ""
	if r != "" {
		q = "&" + url.Values{"repo": {r}}.Encode()
	}
	scope := "all repositories"
	if r != "" {
		scope = r
	}
	if !*asJSON {
		fmt.Fprintf(x.out, "Watching %s on %s. Ctrl-C to stop.\n", scope, x.c.URL)
	}
	// seen: ids shown lately; a pushed catch-up after a reconnect may repeat a few
	seen := map[int64]bool{}
	show := func(items []core.FeedItem) {
		for _, it := range items {
			if seen[it.ID] {
				continue
			}
			if len(seen) > 5000 {
				clear(seen)
			}
			seen[it.ID] = true
			if watchQuiet[it.Kind] && !*chatter {
				continue
			}
			if *asJSON {
				b, _ := json.Marshal(it)
				fmt.Fprintln(x.out, string(b))
				continue
			}
			label := watchLabels[it.Kind]
			if label == "" {
				label = it.Kind
			}
			where := ""
			if r == "" && it.Repo != "" {
				where = " [" + it.Repo + "]"
			}
			fmt.Fprintf(x.out, "%s  %-9s %s%s\n", it.TS.Local().Format("15:04:05"), label, oneLine(it.Text, 220), where)
		}
	}
	// start: the newest events, then everything after the last one seen
	var cursor int64
	var first struct {
		Events []core.FeedItem `json:"events"`
	}
	if err := x.call("GET", fmt.Sprintf("/v1/feed?tail=%d%s", max(*tail, 1), q), nil, &first); err != nil {
		return err
	}
	if *tail > 0 {
		show(first.Events)
	}
	if n := len(first.Events); n > 0 {
		cursor = first.Events[n-1].ID
	}
	down := false
	stopped := func() error {
		if !*asJSON {
			fmt.Fprintln(x.out, "Stopped.")
		}
		return nil
	}
	// pushed events first (see push.go); polling when the server cannot push
	var pushAt time.Time
	if pushOff() {
		pushAt = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	for {
		if !x.now().Before(pushAt) {
			x.pushLoop(ctx, func() url.Values {
				v := url.Values{"topics": {"feed"}, "last_id": {strconv.FormatInt(cursor, 10)}}
				if r != "" {
					v.Set("repo", r)
				}
				return v
			}, func(f core.PushFrame) bool {
				if f.Type == "feed" && len(f.Events) > 0 {
					show(f.Events)
					cursor = f.Events[len(f.Events)-1].ID
				}
				return false
			}, time.Hour, nil)
			if ctx.Err() != nil {
				return stopped()
			}
			pushAt = x.now().Add(pushRetry)
		}
		select {
		case <-ctx.Done():
			return stopped()
		case <-time.After(*interval):
		}
		for {
			var page struct {
				Events []core.FeedItem `json:"events"`
			}
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := x.c.Do(cctx, "GET", fmt.Sprintf("/v1/feed?since_id=%d&limit=200%s", cursor, q), nil, &page)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				if !down {
					down = true
					msg := strings.TrimPrefix(x.friendly(err).Error(), "")
					fmt.Fprintf(x.errw, "watch: %s; retrying every %s\n", msg, *interval)
				}
				break
			}
			if down {
				down = false
				fmt.Fprintln(x.errw, "watch: the server is back")
				if pushAt.Year() < 9999 {
					pushAt = time.Time{} // try pushing again at once
				}
			}
			show(page.Events)
			if n := len(page.Events); n > 0 {
				cursor = page.Events[n-1].ID
			}
			if len(page.Events) < 200 {
				break
			}
		}
	}
}
