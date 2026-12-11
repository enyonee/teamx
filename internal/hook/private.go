package hook

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
)

// runPrivate serves a private session: nothing about it reaches the server (no registration,
// goal, result, decision or transcript, and nothing is queued in the spool). At session start
// it only reads: the team's sessions in the repository and the person's open questions, which
// the agent gets as the usual block, plus a notice that the session is private.
func runPrivate(a adapter.Adapter, native string, ev *api.Event, why string, stdout io.Writer, c *client.Client) error {
	if ev.Type != api.SessionStart {
		return nil
	}
	resp := api.EventResponse{Notice: "teamx: private session (" + why + "): nothing about it is sent to the team; " +
		"team_now, team_search and team_inbox work, team_ask, team_reply and team_remember are off"}
	if left := downLeft(c.URL); left == 0 {
		if body := privateBlock(c, ev); body != "" {
			resp.Context = frame(body, Quiet(ev.SessionID), ev.SessionID)
		}
	}
	resp.Context = withHint(a, ev, resp.Context)
	out := a.Render(native, resp)
	if len(out) == 0 {
		return nil
	}
	_, err := stdout.Write(out)
	return err
}

// privateBlock reads the team's state with GETs only.
func privateBlock(c *client.Client, ev *api.Event) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout(api.SessionStart))
	defer cancel()
	var now api.NowResponse
	if err := c.Do(ctx, "GET", "/v1/now?"+url.Values{"repo": {ev.Repo}}.Encode(), nil, &now); err != nil {
		if !client.IsHTTP(err) {
			markDown(c.URL)
		}
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "teamx (this session is private: it reads the team's context and shares nothing).\nRepository %s:\n", ev.Repo)
	n := 0
	for _, s := range now.Sessions {
		if s.UserKey == ev.Actor.Key() || n >= 8 {
			continue
		}
		n++
		live := "idle"
		if s.Live {
			live = "live"
		}
		fmt.Fprintf(&b, "- %s (%s, %s, task %s, %s): %s", s.User, s.Agent, live, s.Task, s.Heartbeat, oneLineClip(s.Goal, 160))
		if s.LatestResult != "" {
			fmt.Fprintf(&b, " | latest: %s", oneLineClip(s.LatestResult, 160))
		}
		b.WriteString("\n")
	}
	if n == 0 {
		b.WriteString("- no teammates active here in the last 24 h\n")
	}
	var inbox struct {
		ToMe []core.InboxItem `json:"to_me"`
	}
	ictx, icancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer icancel()
	if err := c.Do(ictx, "GET", "/v1/inbox?"+url.Values{"user": {ev.Actor.Key()}}.Encode(), nil, &inbox); err == nil {
		open := 0
		for _, q := range inbox.ToMe {
			if q.Status == "pending" || q.Status == "delivered" {
				if open < 3 {
					fmt.Fprintf(&b, "Question #%d to you from %s: %s\n", q.ID, q.From, oneLineClip(q.Question, 300))
				}
				open++
			}
		}
		if open > 3 {
			fmt.Fprintf(&b, "(%d more open questions: team_inbox)\n", open-3)
		}
	}
	b.WriteString("Search the team's decisions and sessions with team_search. Answering needs a non-private session.")
	return b.String()
}

func oneLineClip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
