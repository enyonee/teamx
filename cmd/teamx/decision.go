package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/redact"
)

const decisionUsage = "usage: teamx decision edit <id> <new text…> | hide <id> | restore <id>  [--reason R] [--json]\n" +
	"       teamx decision history [<id>] [--repo R] [--all] [--json]   (ids: teamx search, teamx decision history)"

// decision: teamx decision edit|hide|restore|history
func (x *cli) decision(args []string) error {
	fs := newFlags("decision", x.errw)
	reason := fs.String("reason", "", "why; kept in the history")
	repo := fs.String("repo", "", "history: the repository (default: the one in the current directory)")
	all := fs.Bool("all", false, "history: every repository")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return errors.New(decisionUsage)
	}
	action, rest := rest[0], rest[1:]
	var id int64
	if len(rest) > 0 {
		if id, err = strconv.ParseInt(strings.TrimPrefix(rest[0], "#"), 10, 64); err != nil || id <= 0 {
			return fmt.Errorf("%q is not a decision id\n%s", rest[0], decisionUsage)
		}
		rest = rest[1:]
	}
	if action == "history" && len(rest) == 0 {
		return x.history(id, *repo, *all, *asJSON)
	}
	text := strings.TrimSpace(strings.Join(rest, " "))
	if !contains(api.ReviseActions, action) || id == 0 || (action == api.ActionEdit) != (text != "") {
		return errors.New(decisionUsage)
	}
	if err := x.refusePrivate("decision " + action); err != nil {
		return err
	}
	var out api.ReviseResponse
	err = x.call("POST", "/v1/knowledge", api.ReviseRequest{Actor: x.actor(), ID: id, Action: action, Text: redact.String(text),
		Reason: redact.String(*reason), Task: ident.Task(x.cwd)}, &out)
	if client.NoRoute(err) {
		return errors.New(api.OldNoRevise)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	if out.Changed {
		fmt.Fprintf(x.out, "Decision #%d: %s done. The team sees it in the feed.\n", id, action)
	}
	fmt.Fprintf(x.out, "#%d [%s] %s: %s\n", out.Decision.ID, out.Decision.Status, out.Decision.User, out.Decision.Text)
	if out.Note != "" {
		fmt.Fprintln(x.out, out.Note)
	}
	return nil
}

func (x *cli) history(id int64, repo string, all, asJSON bool) error {
	q := url.Values{}
	if id != 0 {
		q.Set("id", strconv.FormatInt(id, 10))
	} else if !all {
		if repo == "" {
			repo = ident.Repo(x.cwd)
		}
		q.Set("repo", repo)
	}
	var out api.HistoryResponse
	err := x.call("GET", "/v1/knowledge?"+q.Encode(), nil, &out)
	if client.NoRoute(err) {
		return errors.New(api.OldNoRevise)
	}
	if err != nil {
		return err
	}
	if asJSON {
		return x.printJSON(out)
	}
	if d := out.Decision; d != nil {
		state := d.Status
		if d.ReplacedBy != 0 {
			state += fmt.Sprintf(" by #%d", d.ReplacedBy)
		}
		fmt.Fprintf(x.out, "#%d [%s] %s, %s, %s\n    %s\n", d.ID, state, d.User, d.When, d.Repo, d.Text)
		if len(d.Replaces) > 0 {
			fmt.Fprintf(x.out, "    replaces %s\n", idList(d.Replaces))
		}
	}
	if len(out.Changes) == 0 {
		fmt.Fprintln(x.out, "no changes")
	}
	for _, c := range out.Changes {
		what := c.Action
		if c.ReplacedBy != 0 {
			what = fmt.Sprintf("replaced by #%d", c.ReplacedBy)
		}
		fmt.Fprintf(x.out, "%s  #%d %s, %s", c.When, c.DecisionID, what, c.User)
		if c.Reason != "" {
			fmt.Fprintf(x.out, " (%s)", c.Reason)
		}
		fmt.Fprintf(x.out, "\n    was: %s\n", c.Before)
		if c.After != "" {
			fmt.Fprintf(x.out, "    now: %s\n", c.After)
		}
	}
	return nil
}

// parseIDs reads "12, #13".
func parseIDs(s string) ([]int64, error) {
	var out []int64
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		id, err := strconv.ParseInt(strings.TrimPrefix(p, "#"), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("%q is not a decision id", p)
		}
		out = append(out, id)
	}
	return out, nil
}

func idList(ids []int64) string {
	var out []string
	for _, id := range ids {
		out = append(out, fmt.Sprintf("#%d", id))
	}
	return strings.Join(out, ", ")
}
