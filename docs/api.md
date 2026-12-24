# HTTP API

[Documentation](README.md)

The API has **no authentication**: anyone who can reach the port can read and write everything
([Security](privacy.md#security-no-authentication)). The request and response types are in
[internal/api/api.go](../internal/api/api.go).

```
agent hooks -> adapter -> neutral events -> teamx serve (Postgres) -> digest / new items
                                                         ^                 back into context
agent MCP tools (team_now, team_ask, ...) ---------------+
```

Each adapter maps the agent's native hooks to neutral events. At session start the server
returns a short digest of what teammates are doing; on every prompt only what changed since, and
the [decisions](usage.md#decisions) the prompt is about.
`team_ask` needs no LLM on the server: it returns the stored summaries, decisions and
transcript fragments that match the question, and the asking agent composes the answer. The
question also lands in the teammate's session, so a live answer can follow.

## Events and endpoints

Neutral events (`POST /v1/events`): `session_start`, `prompt`, `subagent_done`, `turn_end`,
`session_end`, `decision`, `touch` (`paths` the agent changed). An optional client `event_id` makes a retry idempotent (the
original response is replayed; the same id with other content is `409`).

| Endpoint | |
|---|---|
| `GET /health` | liveness + database; `{"ok":true,"version":"…"}` |
| `POST /v1/events` | event → `{"context": "..."}` to inject |
| `GET /v1/now?repo=&task=` | session cards, with `client_version` (`unknown`: see `client_version_reason`, as in `GET /v1/versions`); a closed session in which nothing happened (opened and closed without a prompt) is not listed, here or in the digest and the standup |
| `GET /v1/people` | known teammates |
| `GET /v1/versions` | `server_version` and `clients`: the state of teamx at every person's agents, whenever last seen ([`teamx versions`](usage.md#versions)); `state` is `current` (client and MCP known), `mcp_unknown` (with `last_mcp_version` when one is known), `outdated`, `outdated_last_seen` (with `newer_version` and `newer_where`: `machine` or `person`), `restart`, `development` or `no_data` (with `reason`: `not_sent` or `before_tracking`); `last_seen` is of the agent, `person_last_seen` of any request of the person |
| `POST /v1/mcp` | an MCP process names the agent session it serves: `{"actor":…,"session_id":…}`, its version in `X-Teamx-Version` → `recorded` |
| `GET /v1/search?q=&repo=&limit=` | full-text search over decisions/findings/lessons and session summaries, all repositories unless `repo` is given; a replaced decision has `replaced_by` and comes last |
| `POST /v1/precheck` | files about to be edited → teammates' live sessions that changed them recently |
| `POST /v1/ask` | ask a teammate: stored-context answer now, live answer later; optional `kind`, `initiator` |
| `POST /v1/reply` | answer a question, or add an answer; optional `agreed`, `initiator`; `to_operator` without an answer |
| `POST /v1/announce` | one message for information to the whole team (`initiator` must be `operator`) → whom it reached |
| `POST /v1/remember` | record a decision / finding / lesson; optional `supersedes` (ids it replaces: `404` unknown, `400` another repository or itself, `409` already replaced or hidden; then nothing is recorded). Answer: `stored`, `id`, `existing` (the same text recorded before, with its `status`), `superseded`, `similar` (up to 5), `note` |
| `POST /v1/knowledge` | change a decision: `{"actor":…,"id":12,"action":"edit"\|"hide"\|"restore","text":…,"reason":…}` → `decision`, `changed`, `note` |
| `GET /v1/knowledge?id=` | a decision with its changes, oldest first; `?repo=` instead: the latest 20 changes, newest first |
| `GET /v1/inbox?user=` | questions to and from a person, the latest 20 each way; `&view=open` only what is open, cut short; `&id=N` one message in full |
| `GET /v1/ws` | WebSocket: news of the inbox or the feed as it commits (`teamx inbox --follow`, `teamx watch`) |
| `GET /v1/feed?repo=&since_id=&limit=` | events after a cursor; `?tail=N` the newest N |
| `GET /v1/handoff?repo=&task=` | latest handoffs of a task (every repository when `repo` is empty) |
| `GET /v1/standup?since=24h&repo=&user=` | per person: sessions, decisions, questions in the window (up to 30 d) |
| `GET /v1/stats?since=7d&user=` | counts behind `teamx stats` (up to 30 d) |

Questions expire after `--question-ttl` (default 24 h; 7 days once passed to the operator) and the asker sees `queued_expired`;
a late answer is still delivered. Chains of questions asked while answering questions are
capped by `--max-hops` (default 4), the messages of one thread by `--thread-limit` (default 10). An identical open question is not asked twice.
