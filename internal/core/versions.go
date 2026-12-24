package core

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/update"
)

// cliAgent is the agent the terminal commands name; every other caller of the tools' endpoints
// is an MCP process.
const cliAgent = "cli"

// SawMCP records the version an MCP process runs (see WithClientVersion) with the agent session it
// named. The row is written only when the version changes. false: no such session of this person.
func (s *Service) SawMCP(ctx context.Context, a api.Actor, session string) (bool, error) {
	session = clip(session, 128)
	if session == "" || a.Agent == cliAgent || a.Key() == "" {
		return false, nil
	}
	user, err := s.canonKey(ctx, s.pool, a.RawKey())
	if err != nil {
		return false, err
	}
	if session, err = ownedSession(ctx, s.pool, user, session); err != nil || session == "" {
		return false, err
	}
	_, err = s.pool.Exec(ctx, "UPDATE sessions SET mcp_version=$2 WHERE id=$1 AND mcp_version IS DISTINCT FROM $2",
		session, clientVersion(ctx))
	return err == nil, err
}

// noVersion is why version is not known ("" when it is).
func noVersion(version string, tracked bool) string {
	switch {
	case version != "":
		return ""
	case tracked:
		return api.VersionNotSent
	}
	return api.VersionUntracked
}

// mcpLinger is how long the MCP process of a session closed for being idle is taken to run possibly
// still: its agent did not say that it ended.
const mcpLinger = 7 * 24 * time.Hour

// clientRow is a row of Versions with what its state is judged by.
type clientRow struct {
	api.VersionRow
	host             string
	seen, personSeen time.Time
	tracked          bool
	personVersion    string
	lastMCP          *string  // of the latest closed session that has one
	idleMCP          []string // of the sessions closed for being idle within mcpLinger
}

// open: the agent has an open session here.
func (r *clientRow) open() bool { return len(r.MCPVersions) > 0 || r.MCPUnknown > 0 }

// Versions compares what every known person runs with the server's version: one row per agent, and
// one more for each machine in another state. The client's version is the one of the latest session
// there (the hooks run the binary on disk); the MCP versions are those of every open session.
func (s *Service) Versions(ctx context.Context, server string) (api.VersionsResponse, error) {
	out := api.VersionsResponse{ServerVersion: server, Clients: []api.VersionRow{}}
	rows, err := s.pool.Query(ctx, `
		WITH ss AS (
		  SELECT user_key, agent, host, max(heartbeat_at) AS seen,
		    (array_agg(client_version ORDER BY heartbeat_at DESC, started_at DESC, id))[1] AS version,
		    (array_agg(version_tracked ORDER BY heartbeat_at DESC, started_at DESC, id))[1] AS tracked,
		    COALESCE(array_agg(DISTINCT mcp_version) FILTER (WHERE status='active' AND mcp_version IS NOT NULL), '{}') AS mcp,
		    count(*) FILTER (WHERE status='active' AND mcp_version IS NULL) AS mcp_unknown,
		    (array_agg(mcp_version ORDER BY heartbeat_at DESC, id) FILTER (WHERE status<>'active' AND mcp_version IS NOT NULL))[1] AS last_mcp,
		    -- closed by Sweep, not by its agent
		    COALESCE(array_agg(DISTINCT mcp_version) FILTER (WHERE status<>'active' AND ended_at=heartbeat_at
		      AND heartbeat_at > $2 AND mcp_version IS NOT NULL), '{}') AS idle_mcp,
		    COALESCE(max(heartbeat_at) FILTER (WHERE status='active') > $1, false) AS live
		  FROM sessions GROUP BY user_key, agent, host)
		SELECT p.user_key, p.name, COALESCE(ss.agent, p.agent), COALESCE(ss.host, p.host), COALESCE(ss.seen, p.last_seen),
		  COALESCE(ss.version, p.client_version, ''), COALESCE(ss.tracked, p.client_version IS NOT NULL),
		  COALESCE(ss.mcp, '{}'), COALESCE(ss.mcp_unknown, 0), ss.last_mcp, COALESCE(ss.idle_mcp, '{}'), COALESCE(ss.live, false),
		  p.last_seen, COALESCE(p.client_version, '')
		FROM people p LEFT JOIN ss ON ss.user_key=p.user_key
		WHERE p.alias_of IS NULL
		ORDER BY max(GREATEST(ss.seen, p.last_seen)) OVER (PARTITION BY p.user_key) DESC, p.user_key, 5 DESC, 3, 4`,
		s.now().Add(-liveWindow), s.now().Add(-mcpLinger))
	if err != nil {
		return out, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*clientRow, error) {
		r := &clientRow{}
		err := row.Scan(&r.UserKey, &r.User, &r.Agent, &r.host, &r.seen, &r.ClientVersion, &r.tracked, &r.MCPVersions,
			&r.MCPUnknown, &r.lastMCP, &r.idleMCP, &r.Live, &r.personSeen, &r.personVersion)
		return r, err
	})
	if err != nil {
		return out, err
	}
	for _, r := range all {
		sortVersions(r.MCPVersions)
		r.LastSeen, r.PersonLastSeen = r.seen.UTC().Format(time.RFC3339), r.personSeen.UTC().Format(time.RFC3339)
		r.Reason = noVersion(r.ClientVersion, r.tracked)
		r.judge(server, all)
		// rows come the latest first, so the first one in a state has its last_seen
		i := slices.IndexFunc(out.Clients, func(o api.VersionRow) bool { return sameState(o, r.VersionRow) })
		if i < 0 {
			r.Hosts = []string{r.host}
			out.Clients = append(out.Clients, r.VersionRow)
			continue
		}
		o := &out.Clients[i]
		o.Hosts = append(o.Hosts, r.host)
		o.MCPUnknown += r.MCPUnknown
		o.Live = o.Live || r.Live
	}
	return out, nil
}

func sortVersions(vs []string) {
	slices.SortFunc(vs, func(a, b string) int {
		if c := update.Compare(a, b); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
}

// sameState: a and b are one agent of one person in the same state on two machines.
func sameState(a, b api.VersionRow) bool {
	return a.UserKey == b.UserKey && a.Agent == b.Agent && a.State == b.State && a.Reason == b.Reason &&
		a.ClientVersion == b.ClientVersion && slices.Equal(a.MCPVersions, b.MCPVersions) && (a.MCPUnknown > 0) == (b.MCPUnknown > 0) &&
		(a.LastMCPVersion == nil) == (b.LastMCPVersion == nil) && (a.LastMCPVersion == nil || *a.LastMCPVersion == *b.LastMCPVersion) &&
		a.NewerVersion == b.NewerVersion && a.NewerWhere == b.NewerWhere
}

// olderMCP reports whether an MCP process of version v is older than its client; "" is one that
// sends no version (before v0.3.1).
func olderMCP(v, client string) bool {
	return v == "" || (update.Release(v) && update.Compare(v, client) < 0)
}

// judge sets the one state of a client and what explains it: its version against the server's,
// then its MCP processes against the client. all holds the other rows of the person.
func (r *clientRow) judge(server string, all []*clientRow) {
	client := r.ClientVersion
	if !r.open() || r.MCPUnknown > 0 {
		r.LastMCPVersion = r.lastMCP
	}
	switch {
	case client == "":
		r.State = api.VersionNoData
		return
	case !update.Release(server) || !update.Release(client):
		r.State = api.VersionDevelopment
		return
	case update.Compare(client, server) < 0:
		r.State = api.VersionOutdated
		if r.open() {
			return
		}
		if r.NewerVersion, r.NewerWhere = r.newerSince(all); r.NewerVersion != "" {
			r.State = api.VersionOutdatedWas
		}
		return
	}
	dev := false
	for _, v := range r.MCPVersions {
		if olderMCP(v, client) {
			r.State = api.VersionRestart
			return
		}
		dev = dev || !update.Release(v)
	}
	// the process of a session closed for being idle may still run
	sortVersions(r.idleMCP)
	if i := slices.IndexFunc(r.idleMCP, func(v string) bool { return olderMCP(v, client) }); i >= 0 {
		r.LastMCPVersion = &r.idleMCP[i]
	}
	switch {
	case dev:
		r.State = api.VersionDevelopment
	case !r.open() || r.MCPUnknown > 0 || r.LastMCPVersion != nil:
		r.State = api.VersionMCPUnknown
	default:
		r.State = api.VersionCurrent
	}
}

// newerSince is the newest version, newer than r's, that the person was seen with after r, and
// where: on the same machine if there was one, else anywhere, a terminal command included.
func (r *clientRow) newerSince(all []*clientRow) (version, where string) {
	person := ""
	newer := func(best *string, v string, seen time.Time) {
		if seen.After(r.seen) && update.Release(v) && update.Compare(v, r.ClientVersion) > 0 && update.Compare(v, *best) > 0 {
			*best = v
		}
	}
	for _, o := range all {
		if o.UserKey != r.UserKey {
			continue
		}
		if r.host != "" && o.host == r.host {
			newer(&version, o.ClientVersion, o.seen)
		}
		newer(&person, o.ClientVersion, o.seen)
	}
	newer(&person, r.personVersion, r.personSeen)
	switch {
	case version != "":
		return version, api.NewerOnMachine
	case person != "":
		return person, api.NewerOfPerson
	}
	return "", ""
}
