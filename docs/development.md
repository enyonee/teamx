# Development

[Documentation](README.md)

You need Go (the version in [go.mod](../go.mod)) and, for the tests that use a database, Docker or
any Postgres with the `vector` extension.

```sh
docker run -d --name teamx-pg -e POSTGRES_USER=teamx -e POSTGRES_PASSWORD=test -p 127.0.0.1:5432:5432 pgvector/pgvector:pg17
export TEAMX_TEST_DATABASE_URL=postgres://teamx:test@127.0.0.1:5432/teamx
test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...
```

Tests that need Postgres are skipped when `TEAMX_TEST_DATABASE_URL` is not set.

`go run ./cmd/teamx-bench -db postgres://... -schema bench` measures the API under
concurrent sessions against a real Postgres (`-h` lists the options). `-db` is required and
never taken from the environment. **`-seed` runs `DROP SCHEMA ... CASCADE` on the `-schema`
schema before filling it with synthetic data: point it only at a scratch database.**

`go run ./cmd/teamx-hints -db postgres://...` measures which decisions a prompt brings
([thresholds](configuration.md#thresholds-of-the-decisions-shown)); it drops its `-schema` too.
`cmd/teamx-hints/dataset.json` is the set the defaults were chosen on; check a change of them on
`cmd/teamx-hints/holdout.json` (`-data`), which must not be used for choosing.

## Layout

| Path | What is there |
|---|---|
| `cmd/teamx` | the command line: server, hooks, MCP and the terminal commands |
| `cmd/teamx-bench` | load generator for the API |
| `cmd/teamx-hints` | measures the thresholds of the decisions shown with a prompt |
| `internal/core` | the service on Postgres: sessions, overlaps, handoffs, questions, search, migrations |
| `internal/server`, `internal/api` | HTTP API and its types |
| `internal/adapter` | one adapter per agent: native hooks to neutral events and back |
| `internal/hook`, `internal/mcp` | the hook runner and the stdio MCP server |
| `internal/redact`, `internal/privacy`, `internal/guard` | secret scrubbing, private mode, the command detector |
