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
		    COALESCE(max(heartbeat_at) FILTER (WHERE status='active') > $1, false) AS live
		  FROM sessions GROUP BY user_key, agent, host)
		SELECT p.user_key, p.name, COALESCE(ss.agent, p.agent), COALESCE(ss.host, p.host), COALESCE(ss.seen, p.last_seen),
		  COALESCE(ss.version, p.client_version, ''), COALESCE(ss.tracked, p.client_version IS NOT NULL),
		  COALESCE(ss.mcp, '{}'), COALESCE(ss.mcp_unknown, 0), COALESCE(ss.live, false)
		FROM people p LEFT JOIN ss ON ss.user_key=p.user_key
		WHERE p.alias_of IS NULL
		ORDER BY max(COALESCE(ss.seen, p.last_seen)) OVER (PARTITION BY p.user_key) DESC, p.user_key, 5 DESC, 3, 4`,
		s.now().Add(-liveWindow))
	if err != nil {
		return out, err
	}
	var x api.VersionRow
	var host string
	var seen time.Time
	var tracked bool
	_, err = pgx.ForEachRow(rows, []any{&x.UserKey, &x.User, &x.Agent, &host, &seen, &x.ClientVersion, &tracked,
		&x.MCPVersions, &x.MCPUnknown, &x.Live}, func() error {
		r := x
		r.MCPVersions = slices.Clone(x.MCPVersions)
		slices.SortFunc(r.MCPVersions, func(a, b string) int {
			if c := update.Compare(a, b); c != 0 {
				return c
			}
			return strings.Compare(a, b)
		})
		r.LastSeen = seen.UTC().Format(time.RFC3339)
		r.Reason = noVersion(r.ClientVersion, tracked)
		r.State = versionState(server, r.ClientVersion, r.MCPVersions)
		// rows come the latest first, so the first one in a state has its last_seen
		for i := range out.Clients {
			if o := &out.Clients[i]; o.UserKey == r.UserKey && o.Agent == r.Agent && o.State == r.State && o.Reason == r.Reason &&
				o.ClientVersion == r.ClientVersion && slices.Equal(o.MCPVersions, r.MCPVersions) && (o.MCPUnknown > 0) == (r.MCPUnknown > 0) {
				o.Hosts = append(o.Hosts, host)
				o.MCPUnknown += r.MCPUnknown
				o.Live = o.Live || r.Live
				return nil
			}
		}
		r.Hosts = []string{host}
		out.Clients = append(out.Clients, r)
		return nil
	})
	return out, err
}

// versionState is the one state of a client: its version against the server's, then its running
// MCP processes against the client. mcp: "" is a process that sends no version (before v0.3.1).
func versionState(server, client string, mcp []string) string {
	switch {
	case client == "":
		return api.VersionNoData
	case !update.Release(server) || !update.Release(client):
		return api.VersionDevelopment
	case update.Compare(client, server) < 0:
		return api.VersionOutdated
	}
	dev := false
	for _, v := range mcp {
		if v == "" || (update.Release(v) && update.Compare(v, client) < 0) {
			return api.VersionRestart
		}
		dev = dev || !update.Release(v)
	}
	if dev {
		return api.VersionDevelopment
	}
	return api.VersionCurrent
}
