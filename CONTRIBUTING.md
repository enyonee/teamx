# Contributing

Bug reports, ideas and pull requests are welcome. For a larger change, open an issue first, so that we
agree on the direction before you write the code. Report vulnerabilities
[privately](SECURITY.md).

## Set up

You need Go (the version in [go.mod](go.mod)) and Docker for a test database. The commands to start the
database and run the tests are in [docs/development.md](docs/development.md).

If you use teamx yourself, set `TEAMX_URL`, `TEAMX_CONFIG`, `TEAMX_STATE_DIR` and `TEAMX_SPOOL` to scratch
values when you try a local build, so that it does not write into your team's server and your own state.

## Before you open a pull request

- `gofmt -l .` prints nothing, and `go vet ./...` and `go test -race ./...` pass with
  `TEAMX_TEST_DATABASE_URL` set. Without it the database tests are skipped.
- A change in behavior comes with a test.
- Documentation follows the code: [docs/](docs/README.md), the README when the first steps change, and
  a line in [CHANGELOG.md](CHANGELOG.md) under "Unreleased".
- Examples use made-up names, repositories and addresses.

## Things to keep

- **Hooks never block an agent.** An unreachable or slow server means no context, not an error.
- **Old and new versions work together.** Clients update at different times, so a new field is optional and
  a migration only adds.
- **Teammates' text is data.** Anything that reaches an agent's context goes through the teamx frame and
  the scrubbing of secrets.
- **The server calls no language model.** Embeddings are optional.

By contributing you agree that your work is released under the [MIT license](LICENSE).
