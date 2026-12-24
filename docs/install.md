# Install

[Documentation](README.md)

You need one server per team and the `teamx` binary on each person's machine. The API has
**no authentication**: read [Security](privacy.md#security-no-authentication) before you choose an address for the server.

- [Server](#server)
- [Client](#client)
- [Updates](#updates)
- [Windows](#windows)

## Server

```sh
git clone https://github.com/enyonee/teamx.git && cd teamx
cp .env.example .env   # set POSTGRES_PASSWORD
docker compose up -d --build
```

This starts Postgres and the server on `127.0.0.1:8765`. To let teammates in, set `TEAMX_BIND`
in `.env` to an address of your private network (VPN, Tailscale), never to a public one, and
run the last command again.

Or run a binary against an existing Postgres:

```sh
go build -o teamx ./cmd/teamx
TEAMX_DATABASE_URL=postgres://user:pass@host/db ./teamx serve --addr 127.0.0.1:8765
```

Server settings: [Configuration](configuration.md).

## Client

One command (needs `curl`, `tar`; no sudo; installs to `~/.local/bin`). The server URL is
yours to supply, nothing is hardcoded:

```sh
curl -fsSL https://raw.githubusercontent.com/enyonee/teamx/main/install.sh | TEAMX_URL=https://your-teamx-server sh
```

It downloads the latest release for your OS/arch (linux or darwin, amd64 or arm64; Windows:
see below), verifies
its sha256 against `checksums.txt`, then runs `teamx install --agent <a> --url "$TEAMX_URL"`
for every agent found on `PATH` (`claude`, `codex`, `hermes`). Variables: `TEAMX_VERSION`
(e.g. `v0.1.0`, default latest), `TEAMX_BIN_DIR` (default `~/.local/bin`).

Manual: download `teamx_<version>_<os>_<arch>.tar.gz` (`.zip` for Windows) and `checksums.txt` from
[Releases](https://github.com/enyonee/teamx/releases), check with `sha256sum -c --ignore-missing checksums.txt`,
put `teamx` on your `PATH`, run `teamx install --agent claude --url https://your-teamx-server`.
Fallback with a Go toolchain: `go install github.com/enyonee/teamx/cmd/teamx@latest`
(`teamx version` then prints the module version; a plain `go build` may print `dev`).

Uninstall: `teamx uninstall --agent claude` (and `codex`, `hermes`), then delete the binary
(`rm ~/.local/bin/teamx`) and, if you want, the client config (see `TEAMX_CONFIG`).

To wire one agent by hand, with the binary already installed:

```sh
teamx install --agent claude --url http://teamx.internal:8765   # or codex / hermes (user scope)
# alternatively point hooks and MCP at the server with TEAMX_URL=http://teamx.internal:8765
```

Restart running agent sessions afterwards, then run `teamx doctor`: it checks the server, your
identity and every agent's hooks and MCP. What `install` writes for each agent:
[agents.md](agents.md#what-install-changes).

For Claude Code at user scope the MCP server is registered with `claude mcp add -s user`
(and removed with `claude mcp remove -s user`) when `claude` is on `PATH`. Without it,
`install` and `uninstall` edit `~/.claude.json` directly: **close Claude Code first**, since
a running Claude Code rewrites that file and can drop the change.

Upgrading from v0.1: run `teamx install --agent <name>` again for each agent. The edit hook
behind overlaps is new and older installs lack it; `teamx doctor` shows an `edit hook` warning
until then.

## Updates

From v0.3.1 the client updates itself; the install command is needed once.

- `teamx update` replaces the binary with the latest release, never past the server's
  version (a client ahead of its server may send what the server does not understand). It
  uses the source and the check of `install.sh`: the archive for this OS/arch from GitHub
  releases, its sha256 against `checksums.txt` (a mismatch stops the update and leaves the
  binary as it was). The new binary is written beside the old one, run once (`version`) and
  renamed over it, so the path always holds a whole binary; on Windows the running
  `teamx.exe` is renamed to `teamx.exe.old-<time>` first and removed on a later run. When the
  new release writes hooks differently (`adapter.HooksFormat`), it re-runs `install` for the
  agents already wired, with a backup of each changed file; otherwise agent configs are not
  touched. A download gives up when no data arrives for 30 seconds, not after a fixed time,
  so a slow connection still finishes; a whole run stops after 10 minutes (`--timeout`), and
  the next session start retries a failed automatic update after 10 minutes, not 6 hours.
  `teamx update --check` only reports the versions. `teamx update --force`
  reinstalls the latest release (never past the server's version) even when it is the version
  already installed: it repairs a broken installation and never goes back to an older release.
- Automatically: a session start (the SessionStart hook) starts a detached `teamx update
  --auto` at most every 6 hours and does not wait for it, so hooks are not slower. It reads
  the server's version from `GET /health` and the latest release, updates only up to the
  server's version (and not at all when the server's version is unknown) and logs to
  `update.log` in the state directory. Turn it off with `TEAMX_AUTOUPDATE=0` or
  `"autoupdate": false` in the client config. `teamx doctor` shows the version, the last check
  and the last error.
- At once when the server is newer: the server answers every session start and prompt of a
  client older than itself (by `X-Teamx-Version`) with a field for the client, not a text for
  the model or the person (`"client_update": {"version": "vX"}`). The hook then starts the same
  detached `teamx update --auto` at once, past the 6-hour interval (the hook does not wait
  for it). A failed update is retried at most every 10 minutes; after a successful one the next
  hook already runs the new binary, which the server asks nothing. `TEAMX_AUTOUPDATE=0` turns
  this off too. A server older than v0.3.4 sends no such field: its clients keep the 6-hour
  check.
- `TEAMX_MIN_CLIENT=vX.Y.Z` on the server (optional) is the lowest client version it accepts
  without an update: a client below it is updated the same way, at once, its field says
  `"required": true` and `teamx doctor` fails the server check with «требуется обновление».
  `GET /health` names it as `min_client`. Without the variable the rule above alone applies.
- What restarts after an update. Hooks need nothing: every hook is a new process of the binary
  on disk. Long-running processes keep the code they started with, so each handles the update
  itself: `teamx inbox --follow` (an agent's follower and the desktop notifier) notices that
  another file now stands at its binary's path, prints `teamx: teamx обновлён — перезапусти
  слежение` and exits with code 0, and the agent starts it again by its rule (the notifier is
  started again by the next hook). The MCP server keeps running the old version until the
  agent's session restarts it, so the agent's tools are never cut off mid-work; `teamx doctor`
  lists such MCP servers (`processes`) with their version, and [`teamx versions`](usage.md#versions)
  shows them for the whole team.
- A binary outside your home directory (a package manager, `/usr/bin`) or in a directory you
  cannot write is never replaced; `teamx doctor` says so and how to update it.
- The client sends its version (`X-Teamx-Version`) with every request. When a session starts
  on a client older than the server, the server adds one line for the person (shown by Claude
  Code and Codex as a message to the person, not to the model; Hermes shows no such messages,
  so there it goes into the context marked for the operator): `teamx: доступна vX — обнови:
  teamx update`. Clients before v0.3.1 send no version and have no `update`: they get the
  install command with the server's URL instead.

## Windows

PowerShell 5.1 or 7, no administrator rights:

```powershell
$env:TEAMX_URL='https://your-teamx-server'; irm https://raw.githubusercontent.com/enyonee/teamx/main/install.ps1 | iex
```

`install.ps1` picks `teamx_<version>_windows_<amd64|arm64>.zip`, verifies its sha256 against
`checksums.txt` (`Get-FileHash`), puts `teamx.exe` into `%LOCALAPPDATA%\Programs\teamx`
(`$env:TEAMX_BIN_DIR` to change it) and adds that directory to the user `PATH` (new terminals
see it), then runs `teamx install --agent <a> --url $env:TEAMX_URL` for every agent found on
`PATH`. `$env:TEAMX_VERSION` pins a release. An older `teamx.exe` that an open agent still runs
as its MCP server is renamed aside, not overwritten; restart the agents after an upgrade.

On Windows the client keeps its config in `%APPDATA%\teamx\config.json` and its spool in
`%LOCALAPPDATA%\teamx\spool` (the `XDG_*` variables still win when set). Agent homes are
the ones the agents use: `%USERPROFILE%\.claude`, `%USERPROFILE%\.codex`,
`%LOCALAPPDATA%\hermes`. The hook command lines name `teamx.exe` with forward slashes and no
quotes, which Git Bash, PowerShell and `cmd.exe` (whichever the agent uses) and Hermes all
read the same way; a path with spaces is written in its 8.3 short form, and where the volume
keeps no short names `install` refuses with a hint to choose `TEAMX_BIN_DIR` without spaces.

What is checked and what is not: CI on `windows-latest` runs `go vet`, the test suite (the
Postgres tests skip themselves), `install.ps1` against a local build and the written hook
command lines through Git Bash, Windows PowerShell, PowerShell 7, `cmd.exe` and a copy of
Hermes's command splitter. **No agent has been run live on a Windows machine yet**: Claude
Code, Codex and Hermes on Windows are supported by their documentation and sources, not by a
live session. The server runs on Linux (docker compose) and needs no change for Windows
clients.

WSL is the alternative: inside WSL use `install.sh` as on Linux; an agent then has to run
inside WSL too, since hooks written by a WSL `teamx` name a Linux binary.
