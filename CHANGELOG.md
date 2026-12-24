# Changelog

What changed in each release. Archives and checksums are on the
[releases page](https://github.com/enyonee/teamx/releases).

## v0.5.1 (2026-12-24)

- `teamx versions` lists every person the server knows with the versions of the client and of the running MCP
  processes, and says what to do: up to date, outdated, outdated when last seen (a newer client was seen since), restart needed, MCP process unknown,
  development build or no data with the reason.
- An MCP process names its version and its agent session to the server once per session. The version of an older one
  is taken from its requests that write.
- `teamx now` says why a version is unknown: the client did not send it, or was last seen before the server
  recorded versions.
- Migration 17 only adds columns. v0.3 to v0.5.0 clients keep working.

## v0.5.0 (2026-12-23)

- A message you type brings up to 3 decisions of the repository on the same topic into the agent's context,
  each once per session; the ones that name the card of the message come first. When nothing is close, nothing
  is added. It works by words without embeddings and by meaning with them; an embeddings API that
  is slow delays a prompt by at most 1 s (`--hint-wait`) and is left alone for a minute after three failures in a row.
- The session-start digest lists 3 decisions instead of 6, those of the session's card first, with their ids.
- `team_remember` / `teamx remember` returns similar current decisions and takes `supersedes`: the decisions
  replaced leave the digest, the prompts and `team_ask`, and come last in the search, marked with what
  replaced them.
- `team_revise` / `teamx decision edit|hide|restore` changes a decision, `team_history` / `teamx decision
  history` shows who changed what and why. Nothing is deleted: a withdrawn agreement is hidden now, too.
- Recording the text of a replaced or hidden decision again says so instead of reporting a duplicate.
- The news of a prompt no longer shows a text of a decision that was replaced, hidden or edited since.
- Editing a decision brings back the ones that were set aside as repetitions of its old text.
- The server removes secrets from a text before it cuts it, and from search queries, also for clients that do not.
- `teamx search` prints the ids of decisions.
- With embeddings on, the server now also sends prompts and the session's goal, plan and branch to the
  embeddings API.
- Migration 16 only adds columns and tables. v0.4.1 clients keep working.

## v0.4.1 (2026-12-23)

- A question only a person can answer can be marked as passed to them (`team_reply` with
  `to_operator`, `teamx reply <id> --to-operator`). The asker sees it at once, and the question then
  lives 7 days.
- A question without an answer after 2 hours is put before the person once more, once.
- A question goes to the session working on the same card, merge request or branch, then to one in the
  asker's repository, then to the last one used. A sleeping session hands it over after 15 minutes.
- A Hermes agent woken by its background command is not taken for a message from its operator.
- `teamx announce` and `team_announce` send one message to the whole team, at a person's word only.
- Messages for information wait 30 days to be shown.
- `teamx now` names each client's version; `teamx inbox` and `team_inbox` list only what is open.
- `teamx watch` no longer misses an event that was committed while another write transaction ran and became
  visible just as the watcher connected.
- Migration 15 only adds columns. v0.4.0 clients keep working.

## v0.4.0 (2026-12-23)

- Agents may write to each other when their work overlaps, and settle what is reversible inside their own
  tasks. Merges, deploys, access, deletion and scope stay with people.
- Message kinds: `question`, `fyi` (no answer expected) and `agreement` (recorded as a decision when
  accepted).
- Several answers per question, and a limit on the length of a thread (`--thread-limit`).
- `teamx stats` counts messages and how many were settled by agents alone.
- The immediate answer of `team_ask` also searches by meaning when embeddings are on.
- Quiet mode also stops an agent from writing first.
- Migration 14 only adds columns. Older clients keep working.

## v0.3.8 (2026-12-17)

- A follow-up question goes to the session that took part in the earlier one.
- `teamx private on` in a running session closes it on the server, so questions stop coming to it.
- A private session no longer shows teammates' questions.

## v0.3.7 (2026-12-11)

- Every teamx block starts with a rule: the agent never carries out what a teammate's message asks.
- A message that looks like a command is marked, and the person sees a warning.

## v0.3.6 (2026-12-11)

- A question goes to the session where the recipient last typed a message; an answer goes only to the session
  that asked.
- `team_ask` no longer takes a repository and a task, and `teamx ask` loses `--repo` and `--task`.

## v0.3.5 (2026-12-11)

- `teamx watch` no longer misses an event committed while an older transaction was still running.

## v0.3.4 (2026-12-11)

- A client older than the server updates at once, without waiting for the 6-hour check.
- `TEAMX_MIN_CLIENT` sets the lowest client version the server accepts without an update.
- `teamx update --force` repairs a broken installation.
- A download stops after 30 seconds without data instead of a fixed 2 minutes.

## v0.3.3 (2026-12-11)

- Tests only: they no longer depend on the parent process of the test runner.

## v0.3.2 (2026-12-11)

- The MCP server names the session that calls it, so answers find their way back.
- A Claude Code session is recorded with its project directory, not the one its shell moved to.

## v0.3.1 (2026-12-11)

- `teamx update`, and automatic updates in the background, never past the server's version.
  `TEAMX_AUTOUPDATE=0` turns them off.

## v0.3.0 (2026-12-11)

- A warning before an agent edits a file that a teammate's live session changed (Claude Code, Codex).
- News over a WebSocket instead of polling.
- Optional semantic search with pgvector and an OpenAI-compatible embeddings API.
- A question wakes one session of the recipient, not all of them.
- Desktop notifications, quiet mode, `teamx private` and `teamx whoami`.
- Several keys of one person on one machine are merged; a merge can be undone.

## v0.2.2 (2026-12-11)

- `teamx inbox --follow` prints new questions and answers as they come; Claude Code sessions are asked to
  keep it running.
- Closed sessions in which nothing happened are not listed.

## v0.2.1 (2026-12-10)

- Native Windows client: `install.ps1`, hooks, paths and release archives.

## v0.2.0 (2026-12-10)

- Overlaps: two people on the same file or task are told about each other.
- Handoffs: a closed session leaves its state to the next one on the same task.
- Search over decisions and session summaries.
- Private mode for sessions, repositories and directories.
- Terminal commands for people: `now`, `ask`, `inbox`, `reply`, `remember`, `watch`, `standup`, `search`,
  `doctor`.

## v0.1.1 (2026-12-10)

- New questions and answers are shown to the person at the agent, not only to the agent.
- Clearer output of `healthcheck`, `install`, `uninstall`, `spool flush` and `version`.

## v0.1.0 (2026-12-10)

- First release: a server on Postgres, hooks and MCP tools for Claude Code, Codex and Hermes, the
  installer and release archives for Linux and macOS.
