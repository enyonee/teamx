package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
)

func TestVersionsCommand(t *testing.T) {
	row := func(user, state, reason, ver string, mcp []string, unknown int, hosts ...string) api.VersionRow {
		return api.VersionRow{User: user, Agent: "claude", Hosts: hosts, ClientVersion: ver, MCPVersions: mcp, MCPUnknown: unknown,
			LastSeen: "2020-01-02T03:04:05Z", State: state, Reason: reason}
	}
	out := api.VersionsResponse{ServerVersion: "v0.5.1", Clients: []api.VersionRow{
		row("Ann", api.VersionCurrent, "", "v0.5.1", []string{"v0.5.1"}, 0, "a", "b", "c", "d"),
		row("Bob", api.VersionOutdated, "", "v0.3.8", nil, 0, "a"),
		row("Cid", api.VersionRestart, "", "v0.5.1", []string{"", "v0.5.0"}, 0, "a"),
		row("Dan", api.VersionDevelopment, "", "dev", nil, 0, "a"),
		row("Eve", api.VersionNoData, api.VersionNotSent, "", nil, 0, "a"),
		row("Fay", api.VersionNoData, api.VersionUntracked, "", nil, 0, "a"),
	}}
	now := api.NowResponse{Sessions: []api.SessionCard{{User: "Eve", ClientVersion: "unknown", ClientVersionReason: api.VersionNotSent},
		{User: "Fay", ClientVersion: "unknown", ClientVersionReason: api.VersionUntracked}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/versions", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(out) })
	mux.HandleFunc("GET /v1/now", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(now) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e := &tenv{srv: srv, cwd: t.TempDir()}
	run := func(args ...string) string {
		t.Helper()
		s, err := e.run(t, args[0], args[1:]...)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	got := run("versions")
	want := map[string][]string{
		"Ann": {"a, b +2", "up to date"}, "Bob": {"outdated", "teamx update"},
		"Cid": {"sent no version, v0.5.0", "restart needed", "restart the agent session"}, "Dan": {"development build"},
		"Eve": {"no data: the client did not send a version"}, "Fay": {"no data: last seen before the server recorded versions"},
	}
	for _, line := range strings.Split(got, "\n") {
		if name, _, _ := strings.Cut(line, " "); want[name] != nil {
			mustHave(t, line, want[name]...)
			delete(want, name)
		}
	}
	if len(want) > 0 || !strings.HasPrefix(got, "Server: teamx v0.5.1\n") || strings.Contains(got, notHeard) {
		t.Fatalf("missing %v in\n%s", want, got)
	}
	out.Clients[0].MCPUnknown = 1
	mustHave(t, run("versions"), "v0.5.1, "+notHeard, "up to date (the client; MCP "+notHeard+")", notHeard+": an open session")
	out.ServerVersion = "dev"
	mustHave(t, run("versions"), "the server is a development build")
	out.ServerVersion = "v0.5.1"
	var back api.VersionsResponse
	if err := json.Unmarshal([]byte(run("versions", "--json")), &back); err != nil || len(back.Clients) != 6 || back.Clients[1].State != api.VersionOutdated {
		t.Fatalf("%+v %v", back, err)
	}
	mustHave(t, run("now", "--all"), "teamx unknown (the client did not send a version)", "teamx unknown (last seen before the server recorded versions)")
}
