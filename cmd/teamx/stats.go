package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
)

// stats shows how much the agents settle among themselves (GET /v1/stats).
func (x *cli) stats(args []string) error {
	fs := newFlags("stats", x.errw)
	since := fs.String("since", "7d", "window: 24h, 7d, 30d …")
	user := fs.String("user", "", "only messages sent by or to this person (name, e-mail or key)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: teamx stats [--since 7d] [--user U] [--json]")
	}
	q := url.Values{"since": {*since}}
	if *user != "" {
		q.Set("user", *user)
	}
	var out api.StatsResponse
	if err := x.call("GET", "/v1/stats?"+q.Encode(), nil, &out); err != nil {
		var h *client.HTTPError
		if errors.As(err, &h) && h.Status == 404 && !strings.Contains(h.Msg, "unknown teammate") {
			return errors.New("the teamx server is older than this client and has no stats")
		}
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	who := "the team"
	if out.User != "" {
		who = out.User
	}
	declared := func(d api.Declared) string {
		return fmt.Sprintf("agent %d, operator %d, unknown %d", d.Agent, d.Operator, d.Unknown)
	}
	median := "-"
	if out.MedianAnswerSeconds != nil {
		median = time.Duration(*out.MedianAnswerSeconds * float64(time.Second)).Round(time.Second).String()
	}
	fmt.Fprintf(x.out, "Messages of %s, last %s (since %s): %d, of them for information %d\n", who, *since, x.local(out.Since),
		out.Messages, out.FYI)
	fmt.Fprintf(x.out, "  started by (as the agents declared):  %s\n", declared(out.StartedDeclared))
	fmt.Fprintf(x.out, "  answered: %d, by (as the agents declared): %s\n", out.Answered, declared(out.AnsweredDeclared))
	fmt.Fprintf(x.out, "  fully autonomous (agent asked, agent answered): %d\n", out.Autonomous)
	fmt.Fprintf(x.out, "  proposals agreed: %d\n", out.Agreed)
	fmt.Fprintf(x.out, "  median time to the first answer: %s\n", median)
	fmt.Fprintf(x.out, "  unanswered (without messages for information): %d, still open %d, of those passed to an operator %d\n", out.Unanswered,
		out.StillOpen, out.WithOperator)
	return nil
}
