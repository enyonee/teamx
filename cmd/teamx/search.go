package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/redact"
)

const searchUsage = "usage: teamx search <words…> [--repo R] [--limit N] [--json]"

// search: teamx search <words…> [--repo R] [--limit N] [--json]
func (x *cli) search(args []string) error {
	fs := newFlags("search", x.errw)
	repo := fs.String("repo", "", "only this repository (default: all)")
	limit := fs.Int("limit", 0, "most results (default 8, at most 25)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	// the query leaves the machine: scrub secrets as everything else that is sent
	query := redact.String(strings.Join(rest, " "))
	if strings.TrimSpace(query) == "" {
		return errors.New(searchUsage)
	}
	q := url.Values{"q": {query}}
	if *repo != "" {
		q.Set("repo", *repo)
	}
	if *limit > 0 {
		q.Set("limit", strconv.Itoa(*limit))
	}
	var out api.SearchResponse
	if err := x.call("GET", "/v1/search?"+q.Encode(), nil, &out); err != nil {
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	fmt.Fprint(x.out, formatSearch(out))
	return nil
}

func formatSearch(r api.SearchResponse) string {
	if len(r.Hits) == 0 {
		return fmt.Sprintf("nothing found for %q\n", r.Query)
	}
	var b strings.Builder
	for _, h := range r.Hits {
		task := ""
		if h.Task != "" {
			task = " @ " + h.Task
		}
		kind := h.Kind
		if kind != "session" {
			kind += " #" + h.ID
		}
		fmt.Fprintf(&b, "[%s] %s, %s, %s%s\n    %s\n", kind, h.User, h.When, h.Repo, task, h.Snippet)
	}
	return b.String()
}
