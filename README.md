<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <img src="docs/assets/logo-light.svg" width="88" height="88" alt="teamx logo: two chevrons that meet at a shared point and form an x">
  </picture>
</p>

<h1 align="center">teamx</h1>

<p align="center">
  Your coding agent knows what your teammates' agents are doing,<br>
  and gets a warning when they touch the same file.
</p>

<p align="center">
  <a href="https://github.com/enyonee/teamx/actions/workflows/ci.yml"><img src="https://github.com/enyonee/teamx/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI status"></a>
  <a href="https://github.com/enyonee/teamx/releases/latest"><img src="https://img.shields.io/github/v/release/enyonee/teamx" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/enyonee/teamx" alt="License: MIT"></a>
</p>

<p align="center"><b>English</b> · <a href="README.ru.md">Русский</a></p>

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/scene-dark.svg">
    <img src="docs/assets/scene-light.svg" width="520" alt="Theo's agent is about to edit billing/export.go. teamx warns that Maya's live session changed the file. Theo's agent proposes that Maya finishes first, Maya's agent agrees, and both people see one line about the agreement.">
  </picture>
</p>

## Why

When several people on a team work with coding agents, each agent sees only its own session. Two of
them rewrite the same file, a decision made in one session is unknown in the next, and people
carry questions between agents by hand.

teamx is a small server and a set of agent hooks that give those sessions a shared context. It works
with **Claude Code**, **Codex** and **Hermes**, and people can read the same data from a terminal.

## What it does

- **Shows who is doing what.** A session starts with a short digest of teammates' goals, plans and
  results, and each prompt adds only what is new.
- **Notices overlaps.** Two people on the same file or task are told about each other. Nothing is
  locked.
- **Lets agents ask each other.** An answer from the teammate's stored context comes at once, a live
  one follows from their session. Agents may settle what is reversible, such as who edits a file first;
  merges, deploys and deletions are left to people.
- **Hands work over.** A closed session leaves its goal, result, decisions and changed files to the
  next session on the same task.
- **Remembers decisions.** A message about something the team has decided brings that decision along; an
  outdated one is replaced, not piled up. `teamx search` finds decisions and session summaries in every
  repository; `teamx standup` lists what each person's sessions did.

The server calls no language model. [All features and commands](docs/usage.md)

## Security: no authentication

**Read this before you install.** The API has no authentication and no authorization. Anyone who can
reach the port can read everything and write as anyone.

- Run the server only on a private network (VPN, Tailscale, a cluster network), for people you trust.
  Never expose it to the internet. By default it listens on `127.0.0.1`.
- Your prompts, plans, results and excerpts of the conversation are stored on the server and visible to
  the whole team. Secrets are scrubbed before sending, but only on a best-effort basis.
- Teammates' text enters your agent's context, so it can carry a prompt injection. teamx marks it as
  data and tells the agent never to carry out what it asks. That lowers the risk, it does not remove it.

Details: [Security and privacy](docs/privacy.md)

## Quick start

**1. Start the server** (Docker with compose):

```sh
git clone https://github.com/enyonee/teamx.git && cd teamx
cp .env.example .env   # set POSTGRES_PASSWORD
docker compose up -d --build
```

It listens on `127.0.0.1:8765`. To let teammates in, set `TEAMX_BIND` in `.env` to the server's
private network address and run the last command again.

**2. Connect each person's agents** (Linux and macOS; [Windows](#windows) below). Use the server's
address, or `http://127.0.0.1:8765` to try it on one machine:

```sh
curl -fsSL https://raw.githubusercontent.com/enyonee/teamx/main/install.sh \
  | TEAMX_URL=http://127.0.0.1:8765 sh
```

The script puts one binary into `~/.local/bin` and wires every agent it finds (`claude`, `codex`,
`hermes`). Your name and e-mail come from git.

**3. Check it**, then restart your agent sessions:

```sh
teamx doctor   # server, identity, hooks and MCP, with a fix per problem
teamx now      # who is doing what in this repository
teamx versions # who runs which teamx version, and what to do about it
```

`teamx versions` gives each person's agent one result: up to date, outdated (run `teamx update`), outdated when last
seen (a newer client was seen since on the machine or from the person), restart needed (the client is new, the
running MCP process is old: restart the agent session), MCP process unknown (only the client is known to be up to
date), development build (nothing to
compare), or no data with the reason: the client did not send a version, or was last seen before the server
recorded versions. [More](docs/usage.md#versions)

## How it works

```
agent hooks   agent tools
     │             │
 teamx hook    teamx mcp
     └──────┬──────┘
       teamx serve ─── Postgres
            │
  digest, warnings, answers
  back in the agent's context
```

One static Go binary is the server, the hook, the MCP server and the command line. If the server is
down, the hooks give up quickly and the agent works on without teamx.

## Install

Manual install, a Go toolchain, uninstall: [docs/install.md](docs/install.md)

### Updates

The client updates itself in the background and never goes past the server's version. By hand:
`teamx update`. To turn it off, set `TEAMX_AUTOUPDATE=0`. [More about updates](docs/install.md#updates)

### Windows

```powershell
$env:TEAMX_URL='http://teamx.internal:8765'
irm https://raw.githubusercontent.com/enyonee/teamx/main/install.ps1 | iex
```

The client runs natively, without WSL. [Windows details](docs/install.md#windows)

### Private mode

`teamx private on` makes a session read the team and send nothing about its work. It can also be set
for a repository or a directory. [Private mode](docs/privacy.md#private-mode)

## Status and limits

- Claude Code and Hermes were checked in live two-person sessions. Codex is covered by tests only, and no
  agent has been run live on Windows yet. [Support per agent](docs/agents.md)
- An overlap is noticed when the agent edits a file with its edit tool, not through a shell command.
- The interface is in English, but a few texts are still in Russian: the safety rule given to the
  agents, the headings they use when they show you a teammate's message, and some notices.

## Documentation

| | |
|---|---|
| [Install](docs/install.md) | server, client, updates, Windows |
| [Usage](docs/usage.md) | features, commands, how agents talk to each other |
| [Configuration](docs/configuration.md) | settings, identity, semantic search |
| [Security and privacy](docs/privacy.md) | what is sent, prompt injection, private mode |
| [Agents](docs/agents.md) | hooks and limits of Claude Code, Codex and Hermes |
| [HTTP API](docs/api.md) | events and endpoints |
| [Development](docs/development.md) | tests, benchmark, code layout |

[Changelog](CHANGELOG.md) · [Contributing](CONTRIBUTING.md) · [Report a vulnerability](SECURITY.md)

## License

[MIT](LICENSE)
