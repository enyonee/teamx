package main

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/update"
)

// versions shows which teamx every teammate runs against the server's (GET /v1/versions).
func (x *cli) versions(args []string) error {
	fs := newFlags("versions", x.errw)
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: teamx versions [--json]")
	}
	var out api.VersionsResponse
	if err := x.call("GET", "/v1/versions", nil, &out); err != nil {
		if client.NoRoute(err) {
			return errors.New("the teamx server is older than this client and cannot list versions")
		}
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	fmt.Fprintf(x.out, "Server: teamx %s\n", out.ServerVersion)
	if len(out.Clients) == 0 {
		fmt.Fprintln(x.out, "The server has not seen anyone yet.")
		return nil
	}
	fmt.Fprintln(x.out)
	w := tabwriter.NewWriter(x.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tAGENT\tMACHINE\tCLIENT\tMCP\tLAST SEEN\tRESULT")
	latest := map[string]string{} // person -> when any of their agents was last seen (RFC 3339, UTC)
	for _, r := range out.Clients {
		latest[r.UserKey] = max(latest[r.UserKey], r.LastSeen)
	}
	for _, r := range out.Clients {
		seen := x.age(r.LastSeen)
		if r.Live {
			seen = "live, " + seen
		}
		// the person came by without an agent: said of them, not of the agent
		if p := x.age(r.PersonLastSeen); r.PersonLastSeen > latest[r.UserKey] && p != x.age(latest[r.UserKey]) {
			seen += " (the person: " + p + ")"
		}
		cells := []string{cmp.Or(r.User, r.UserKey), r.Agent, machines(r.Hosts), r.ClientVersion, mcpCell(r), seen, versionResult(r, out.ServerVersion)}
		for i, c := range cells {
			cells[i] = cmp.Or(oneLine(c, 200), "-")
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if slices.ContainsFunc(out.Clients, func(r api.VersionRow) bool { return r.MCPUnknown > 0 }) {
		fmt.Fprintf(x.out, "\n%s: an open session whose MCP process has not named its version. One older than v0.5.1 does so only "+
			"when it asks, replies or records; there may also be no MCP process.\n", notHeard)
	}
	return nil
}

const notHeard = "not heard from"

// machines names up to two machines and counts the rest.
func machines(hosts []string) string {
	if len(hosts) > 2 {
		return fmt.Sprintf("%s, %s +%d", hosts[0], hosts[1], len(hosts)-2)
	}
	return strings.Join(hosts, ", ")
}

// mcpCell lists the versions of the MCP processes of the open sessions, and the last one known from
// a closed session.
func mcpCell(r api.VersionRow) string {
	var vs []string
	for _, v := range r.MCPVersions {
		vs = append(vs, cmp.Or(v, "sent no version"))
	}
	if r.MCPUnknown > 0 {
		vs = append(vs, notHeard)
	}
	if r.LastMCPVersion != nil {
		vs = append(vs, "last "+cmp.Or(*r.LastMCPVersion, "sent no version"))
	}
	return strings.Join(vs, ", ")
}

// versionResult is the state in words, with what to do.
func versionResult(r api.VersionRow, server string) string {
	switch r.State {
	case api.VersionCurrent:
		return "up to date"
	case api.VersionMCPUnknown:
		const head = "the client is up to date, its MCP process is unknown now"
		if r.LastMCPVersion == nil {
			return head
		}
		// every open session named a current MCP process: the old one is of a session closed for being idle
		if len(r.MCPVersions) > 0 && r.MCPUnknown == 0 {
			return "the client is up to date; an earlier session may still run MCP " +
				cmp.Or(*r.LastMCPVersion, "that sends no version") + "; restart it if it still runs"
		}
		last := cmp.Or(*r.LastMCPVersion, "one that sends no version")
		if last != r.ClientVersion {
			return head + " (last: " + last + "); restart the agent session if it still runs"
		}
		return head + " (last: " + last + ")"
	case api.VersionOutdatedWas:
		head := "outdated when last seen; " + r.NewerVersion + " seen since "
		if r.NewerWhere == api.NewerOnMachine {
			return head + "on this machine"
		}
		return head + "from this person; if it was another machine, run `teamx update` on this one"
	case api.VersionOutdated:
		return "outdated: run `teamx update`"
	case api.VersionRestart:
		return "restart needed: the client is new, a running MCP process is old; restart the agent session"
	case api.VersionDevelopment:
		if !update.Release(server) {
			return "cannot be compared: the server is a development build"
		}
		return "development build: cannot be compared"
	case api.VersionNoData:
		return "no data: " + api.NoVersion(r.Reason)
	}
	return r.State // a newer server
}
