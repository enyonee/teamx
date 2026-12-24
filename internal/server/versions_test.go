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
	one("Fresh", api.VersionMCPUnknown, "")
	if rows("Fresh")[0].MCPUnknown != 1 || !hello(fresh, "fresh", "v0.5.1") {
		t.Fatal("MCP not heard from, then recorded")
	}
	one("Fresh", api.VersionCurrent, "", "v0.5.1")

	// an older MCP process is known from the tools that write, a terminal command is none
	stale := who("Stale", "a", "claude")
	hook(stale, "stale", "v0.5.1")
	remember(who("Stale", "a", "cli"), "stale", "v0.5.1")
	one("Stale", api.VersionMCPUnknown, "")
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
	one("Term", api.VersionMCPUnknown, "")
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
	if want := []string{"claude a,b mcp_unknown", "claude c outdated_last_seen", "codex a mcp_unknown"}; !slices.Equal(got, want) {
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

// What is known of an agent that is not running now: nothing is advised on old evidence, and nothing
// is called current that is not known.
func TestVersionsOfClosedSessions(t *testing.T) {
	old := Version
	Version = "v0.5.1"
	t.Cleanup(func() { Version = old })
	pool := testpg.Pool(t)
	srv, svc := newTestServer(t, pool)
	ctx := context.Background()
	who := func(name, host, agent string) api.Actor {
		return api.Actor{Name: name, Email: strings.ToLower(name) + "@example.com", Host: host, Agent: agent}
	}
	hook := func(a api.Actor, sid, ver string) {
		t.Helper()
		send(t, srv.URL, "/v1/events", ver, api.Event{Type: api.Prompt, SessionID: sid, Actor: a, Repo: "r", Text: "go"}, nil)
	}
	hello := func(a api.Actor, sid, ver string) {
		t.Helper()
		send(t, srv.URL, "/v1/mcp", ver, api.MCPHello{Actor: a, SessionID: sid}, nil)
	}
	// idle lets a session (and its person) be last seen ago and the server close it
	idle := func(sid, ago string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "UPDATE sessions SET heartbeat_at=now()-$2::text::interval WHERE id=$1", sid, ago); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, "UPDATE people SET last_seen=now()-$2::text::interval WHERE user_key=(SELECT user_key FROM sessions WHERE id=$1)", sid, ago); err != nil {
			t.Fatal(err)
		}
		if err := svc.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	row := func(name, agent string) api.VersionRow {
		t.Helper()
		var out api.VersionsResponse
		getJSON(t, srv.URL, "/v1/versions", &out)
		for _, r := range out.Clients {
			if r.User == name && r.Agent == agent {
				return r
			}
		}
		t.Fatalf("no row of %s %s in %+v", name, agent, out)
		return api.VersionRow{}
	}
	want := func(name, agent, state, client, newer, where, last string) {
		t.Helper()
		r := row(name, agent)
		got := "none"
		if r.LastMCPVersion != nil {
			got = *r.LastMCPVersion
		}
		if r.State != state || r.ClientVersion != client || r.NewerVersion != newer || r.NewerWhere != where || got != last {
			t.Fatalf("%s %s: want %s %s, newer %q %q, last MCP %s; got %+v (last MCP %s)", name, agent, state, client, newer, where, last, r, got)
		}
	}

	// 1. another agent on the machine has been seen with a newer client since
	hook(who("Two", "lap", "codex"), "two-codex", "v0.5.0")
	idle("two-codex", "5 days")
	want("Two", "codex", api.VersionOutdated, "v0.5.0", "", "", "none")
	hook(who("Two", "lap", "claude"), "two-claude", "v0.5.1")
	want("Two", "codex", api.VersionOutdatedWas, "v0.5.0", "v0.5.1", api.NewerOnMachine, "none")
	want("Two", "claude", api.VersionMCPUnknown, "v0.5.1", "", "", "none")
	// an open session: the agent that was heard last is simply outdated
	hook(who("Two", "lap", "codex"), "two-codex-2", "v0.5.0")
	want("Two", "codex", api.VersionOutdated, "v0.5.0", "", "", "none")
	// quiet since, and a newer client was seen after it: no advice on that
	idle("two-codex-2", "40 minutes")
	hook(who("Two", "lap", "claude"), "two-claude", "v0.5.1")
	if row("Two", "codex").MCPUnknown == 0 { // open
		t.Fatalf("the session is not open: %+v", row("Two", "codex"))
	}
	want("Two", "codex", api.VersionOutdatedWas, "v0.5.0", "v0.5.1", api.NewerOnMachine, "none")
	// what was seen before the agent proves nothing
	hook(who("Back", "lap", "claude"), "back-claude", "v0.5.1")
	idle("back-claude", "5 days")
	hook(who("Back", "lap", "codex"), "back-codex", "v0.5.0")
	idle("back-codex", "3 days")
	want("Back", "codex", api.VersionOutdated, "v0.5.0", "", "", "none")

	// a terminal command: of the person, not of the agent
	hook(who("Term", "lap", "claude"), "term", "v0.5.0")
	idle("term", "3 days")
	send(t, srv.URL, "/v1/remember", "v0.5.1", api.RememberRequest{Actor: who("Term", "lap", "cli"), Repo: "r", Text: "x"}, nil)
	want("Term", "claude", api.VersionOutdatedWas, "v0.5.0", "v0.5.1", api.NewerOfPerson, "none")
	if r := row("Term", "claude"); r.Live || r.PersonLastSeen <= r.LastSeen {
		t.Fatalf("last seen: %+v", r)
	}

	// 2. a session closed for being idle does not prove that its MCP process is gone
	ida := who("Ida", "lap", "claude")
	hook(ida, "ida", "v0.5.1")
	hello(ida, "ida", "v0.5.0")
	want("Ida", "claude", api.VersionRestart, "v0.5.1", "", "", "none")
	idle("ida", "3 hours")
	want("Ida", "claude", api.VersionMCPUnknown, "v0.5.1", "", "", "v0.5.0")
	// a new session on the new version does not hide it
	hook(ida, "ida-2", "v0.5.1")
	hello(ida, "ida-2", "v0.5.1")
	want("Ida", "claude", api.VersionMCPUnknown, "v0.5.1", "", "", "v0.5.0")
	// the old session itself comes back on the new version
	hook(ida, "ida", "v0.5.1")
	hello(ida, "ida", "v0.5.1")
	want("Ida", "claude", api.VersionCurrent, "v0.5.1", "", "", "none")
	// nothing open: the last version is the same, and still only the last
	idle("ida", "3 hours")
	idle("ida-2", "3 hours")
	want("Ida", "claude", api.VersionMCPUnknown, "v0.5.1", "", "", "v0.5.1")
}
