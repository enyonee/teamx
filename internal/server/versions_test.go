package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/testpg"
)

// send posts in as a client of version ver ("": one that sends none).
func send(t *testing.T, base, path, ver string, in, out any) {
	t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(string(b)))
	if ver != "" {
		req.Header.Set("X-Teamx-Version", ver)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d", path, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVersions(t *testing.T) {
	old := Version
	Version = "v0.5.1"
	t.Cleanup(func() { Version = old })
	pool := testpg.Pool(t)
	srv, _ := newTestServer(t, pool)
	who := func(name, host, agent string) api.Actor {
		return api.Actor{Name: name, Email: strings.ToLower(name) + "@example.com", Host: host, Agent: agent}
	}
	hook := func(a api.Actor, sid, ver string) {
		t.Helper()
		send(t, srv.URL, "/v1/events", ver, api.Event{Type: api.Prompt, SessionID: sid, Actor: a, Repo: "r", Text: "go"}, nil)
	}
	hello := func(a api.Actor, sid, ver string) bool {
		t.Helper()
		var r api.MCPHelloResponse
		send(t, srv.URL, "/v1/mcp", ver, api.MCPHello{Actor: a, SessionID: sid}, &r)
		return r.Recorded
	}
	remember := func(a api.Actor, sid, ver string) {
		t.Helper()
		send(t, srv.URL, "/v1/remember", ver, api.RememberRequest{Actor: a, SessionID: sid, Repo: "r", Text: "by " + a.Name + a.Agent + sid}, nil)
	}
	rows := func(name string) []api.VersionRow {
		t.Helper()
		var out api.VersionsResponse
		getJSON(t, srv.URL, "/v1/versions", &out)
		if out.ServerVersion != "v0.5.1" {
			t.Fatalf("server %q", out.ServerVersion)
		}
		var rs []api.VersionRow
		for _, r := range out.Clients {
			if r.User == name {
				rs = append(rs, r)
			}
		}
		return rs
	}
	one := func(name, state, reason string, mcp ...string) {
		t.Helper()
		rs := rows(name)
		if len(rs) != 1 || rs[0].State != state || rs[0].Reason != reason || !slices.Equal(rs[0].MCPVersions, mcp) {
			t.Fatalf("%s: want %s %q %v, got %+v", name, state, reason, mcp, rs)
		}
	}

	fresh := who("Fresh", "a", "claude")
	if hello(fresh, "fresh", "v0.5.1") {
		t.Fatal("a session the server does not know was recorded")
	}
	hook(fresh, "fresh", "v0.5.1")
	one("Fresh", api.VersionCurrent, "")
	if rows("Fresh")[0].MCPUnknown != 1 || !hello(fresh, "fresh", "v0.5.1") {
		t.Fatal("MCP not heard from, then recorded")
	}
	one("Fresh", api.VersionCurrent, "", "v0.5.1")

	// an older MCP process is known from the tools that write, a terminal command is none
	stale := who("Stale", "a", "claude")
	hook(stale, "stale", "v0.5.1")
	remember(who("Stale", "a", "cli"), "stale", "v0.5.1")
	one("Stale", api.VersionCurrent, "")
	remember(stale, "stale", "v0.5.0")
	one("Stale", api.VersionRestart, "", "v0.5.0")
	// a newer session does not hide it; once the old one ends, nothing is to be restarted
	hook(stale, "stale-2", "v0.5.1")
	hello(stale, "stale-2", "v0.5.1")
	one("Stale", api.VersionRestart, "", "v0.5.0", "v0.5.1")
	send(t, srv.URL, "/v1/events", "v0.5.1", api.Event{Type: api.SessionEnd, SessionID: "stale", Actor: stale, Repo: "r"}, nil)
	one("Stale", api.VersionCurrent, "", "v0.5.1")

	// nobody writes into another person's session
	if hello(stale, "fresh", "v0.1.0") {
		t.Fatal("recorded in another person's session")
	}
	one("Fresh", api.VersionCurrent, "", "v0.5.1")

	late := who("Late", "a", "claude")
	hook(late, "late", "v0.3.8")
	remember(late, "late", "v0.3.8")
	one("Late", api.VersionOutdated, "", "v0.3.8")
	hook(who("Builder", "a", "claude"), "builder", "dev")
	one("Builder", api.VersionDevelopment, "")
	hook(who("Mute", "a", "claude"), "mute", "")
	one("Mute", api.VersionNoData, api.VersionNotSent)

	// recorded before the server kept versions, long ago
	hook(who("Past", "a", "claude"), "past", "")
	if _, err := pool.Exec(context.Background(), `UPDATE sessions SET version_tracked=false, status='ended',
		heartbeat_at=now()-interval '90 days' WHERE id='past'`); err != nil {
		t.Fatal(err)
	}
	one("Past", api.VersionNoData, api.VersionUntracked)
	// its next request without a version is a fact of its own
	hook(who("Past", "a", "claude"), "past", "")
	one("Past", api.VersionNoData, api.VersionNotSent)

	// no session at all
	remember(who("Term", "a", "cli"), "", "v0.5.1")
	one("Term", api.VersionCurrent, "")
	if _, err := pool.Exec(context.Background(), `UPDATE people SET client_version=NULL WHERE name='Term'`); err != nil {
		t.Fatal(err)
	}
	one("Term", api.VersionNoData, api.VersionUntracked)

	// several agents and machines: states apart, equal ones together
	hook(who("Many", "a", "claude"), "m1", "v0.5.1")
	hook(who("Many", "b", "claude"), "m2", "v0.5.1")
	hook(who("Many", "c", "claude"), "m3", "v0.5.0")
	hook(who("Many", "a", "codex"), "m4", "v0.5.1")
	var got []string
	for _, r := range rows("Many") {
		slices.Sort(r.Hosts)
		got = append(got, r.Agent+" "+strings.Join(r.Hosts, ",")+" "+r.State)
	}
	slices.Sort(got)
	if want := []string{"claude a,b current", "claude c outdated", "codex a current"}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

// The row of a session is not written when the MCP version is the same.
func TestMCPVersionWrittenOnChange(t *testing.T) {
	pool := testpg.Pool(t)
	srv, _ := newTestServer(t, pool)
	start(t, srv.URL, "s", wsBob, "r", "main")
	row := func() (x string) {
		if err := pool.QueryRow(context.Background(), "SELECT xmin::text FROM sessions WHERE id='s'").Scan(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	hello := func(ver string) {
		send(t, srv.URL, "/v1/mcp", ver, api.MCPHello{Actor: wsBob, SessionID: "s"}, nil)
	}
	hello("v0.5.0")
	was := row()
	hello("v0.5.0")
	send(t, srv.URL, "/v1/remember", "v0.5.0", api.RememberRequest{Actor: wsBob, SessionID: "s", Text: "x"}, nil)
	if row() != was {
		t.Fatal("written without a change")
	}
	hello("v0.5.1")
	if row() == was {
		t.Fatal("the change was not written")
	}
}

func TestNowSaysWhyUnknown(t *testing.T) {
	pool := testpg.Pool(t)
	srv, _ := newTestServer(t, pool)
	for _, sid := range []string{"mute", "past"} {
		send(t, srv.URL, "/v1/events", "", api.Event{Type: api.Prompt, SessionID: sid, Actor: wsBob, Repo: "r", Text: "go"}, nil)
	}
	send(t, srv.URL, "/v1/events", "v0.5.0", api.Event{Type: api.Prompt, SessionID: "new", Actor: wsBob, Repo: "r", Text: "go"}, nil)
	if _, err := pool.Exec(context.Background(), "UPDATE sessions SET version_tracked=false WHERE id='past'"); err != nil {
		t.Fatal(err)
	}
	var now api.NowResponse
	getJSON(t, srv.URL, "/v1/now?repo=r", &now)
	got := map[string]string{}
	for _, x := range now.Sessions {
		got[x.Session] = x.ClientVersion + " " + x.ClientVersionReason
	}
	if got["mute"] != "unknown not_sent" || got["past"] != "unknown before_tracking" || got["new"] != "v0.5.0 " {
		t.Fatalf("%q", got)
	}
}
