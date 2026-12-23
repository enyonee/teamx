# Configuration

[Documentation](README.md)

- [Settings](#settings)
- [Identity](#identity)
- [One person, several keys](#one-person-several-keys)
- [Semantic search](#semantic-search)
- [Thresholds of the decisions shown](#thresholds-of-the-decisions-shown)

## Settings

| Setting | Meaning |
|---|---|
| `TEAMX_DATABASE_URL` / `--database-url` | Postgres URL for `serve` (`DATABASE_URL` is the fallback); pool defaults (size, timeouts, jit off) can be overridden in the URL, e.g. `?pool_max_conns=20` |
| `TEAMX_ADDR` / `--addr` | listen address (default `127.0.0.1:8765`; the container uses `0.0.0.0:8765`) |
| `--digest-chars` | size bound of the session-start digest and of a block's inbox (4200; teamx's main rule counts) |
| `--question-ttl`, `--max-hops`, `--thread-limit`, `--session-idle`, `--handoff-retention` | question expiry (24h), question chain cap (4), messages in one thread (10), idle session close (2h), handoffs kept (720h = 30 days) |
| `--operator-ttl`, `--remind-after`, `--sleep-after`, `--fyi-ttl` | a question passed to the operator expires (168h = 7 days), the one reminder of an unanswered question (2h), a question leaves a sleeping session on its topic (15m), a message for information waits to be shown (720h = 30 days) |
| `--announce-idle`, `--announce-skip` / `TEAMX_ANNOUNCE_SKIP` | whom announcements leave out: people not seen for this long (720h = 30 days), and comma-separated patterns of keys and e-mails, such as test identities (default: the reserved domains `example.com`, `example.org`, `example.net`, `*.example`, `*.test`, `*.invalid` and `localhost`) |
| `--hints`, `--hint-wait` | [decisions shown with a prompt](usage.md#decisions): at most this many (3; 0 turns them off), and how long a prompt waits for the embeddings API (1s; 1.5s at most) |
| `--hint-distance`, `--hint-margin`, `--hint-share` / `TEAMX_HINT_DISTANCE`, `TEAMX_HINT_MARGIN`, `TEAMX_HINT_SHARE` | what counts as close ([thresholds](#thresholds-of-the-decisions-shown)): with embeddings the cosine distance (0.6) and the allowance from the closest decision (0.05), without them the share of common words (0.2) |
| `TEAMX_EMBED_API_KEY` | key of an OpenAI-compatible embeddings API; turns on semantic search for `serve` (environment only, no flag, so it stays out of the process list). Without it search is full-text only |
| `TEAMX_EMBED_URL` / `--embed-url` | embeddings API base, `POST {url}/embeddings` (default `https://api.openai.com/v1` when a key is set; e.g. `https://openrouter.ai/api/v1`) |
| `TEAMX_EMBED_MODEL` / `--embed-model` | embedding model (`text-embedding-3-small`); it must return 1536 numbers |
| `--embed-interval` | how often `serve` embeds new decisions and session summaries (15s); existing rows are backfilled the same way |
| `TEAMX_URL` | server URL for hooks and MCP (default: config file written by `install`, else `http://127.0.0.1:8765`) |
| `TEAMX=off` | disable the hooks |
| `TEAMX_USER_NAME`, `TEAMX_USER_EMAIL`, `TEAMX_HOST`, `TEAMX_REPO`, `TEAMX_TASK` | identity overrides |
| `TEAMX_CONFIG` | path of the client config file (`url`, `private_repos`, `private_paths`, `private`, `quiet`, `notify`, `user_name`, `user_email`, `autoupdate`; default `~/.config/teamx/config.json`, on Windows `%APPDATA%\teamx\config.json`) |
| `TEAMX_PRIVATE=1` | private session: reads the team's context, publishes nothing (see [Private mode](privacy.md#private-mode)) |
| `TEAMX_QUIET=1` | quiet mode for every session (as `"quiet": true` in the config; see [Quiet mode](usage.md#quiet-mode)) |
| `TEAMX_NOTIFY=0` | no desktop notifications of new questions and answers (as `"notify": false` in the config) |
| `TEAMX_PUSH=0` | `inbox --follow` and `watch` poll instead of holding the server's WebSocket (`GET /v1/ws`) |
| `TEAMX_MIN_CLIENT` | server: lowest client version taken without an update (e.g. `v0.3.4`); older clients update at once and `teamx doctor` reports «требуется обновление» |
| `TEAMX_WS_MAX_CONNS` | server: WebSocket connections per process (default 2000) |
| `TEAMX_STATE_DIR` | small client state: follow state, quiet and private sessions, warned files, notification marks (default `~/.local/state/teamx/state`, on Windows `%LOCALAPPDATA%\teamx\state`) |
| `TEAMX_SPOOL` | local outbox of deferred hook events (default `~/.local/state/teamx/spool`, on Windows `%LOCALAPPDATA%\teamx\spool`) |
| `TEAMX_AUTOUPDATE=0` | no automatic updates (as `"autoupdate": false` in the config; see [Updates](install.md#updates)) |
| `TEAMX_RELEASES_URL` | release source of `teamx update` (default `https://github.com/enyonee/teamx/releases`; mirrors) |
| `TEAMX_LOG` | append one JSON line per hook run (agent, event, duration, ok) to this file |

Docker compose reads `POSTGRES_PASSWORD`, `TEAMX_BIND` and `TEAMX_PORT` from `.env`.

`TEAMX=off` disables the hooks; hooks never block a session (fail-open, short timeouts;
after failing to reach the server they skip it for a minute, so only one hook waits).

## Identity

Identity needs no setup: a person is `git config user.email` (else `user.name@hostname`),
a repository is the normalised `origin` URL (`github.com/org/repo`; else the directory
name), a task is the current branch. Overrides: `TEAMX_USER_NAME`, `TEAMX_USER_EMAIL`,
`TEAMX_HOST`, `TEAMX_REPO`, `TEAMX_TASK`. A session registers itself with its first event.
`teamx whoami` shows your name and e-mail and where each comes from; `teamx whoami
--set-name "Your Name" --set-email you@example.com` stores them as `user_name` / `user_email`
in the client config (an empty value removes one). The order is `TEAMX_USER_*`, then the
config, then git; `teamx doctor` names the source.

## One person, several keys

Keys with the same git name on the same host (for example a work
and a home e-mail on one laptop) are merged into one person when a session starts: the most
recently seen key stays, the others become its aliases and their sessions, decisions,
questions and touches move to it. Keys are not merged on hosts many people share (`localhost`,
an empty or one- or two-letter name, names starting with `runner`, `ci`, `github` or `gitlab`,
and 12+ hex digits, a container id) or while a question (not a message for information) between two of the keys is open. A
merge is reversible: each moved row keeps the key it was written under (`orig_user_key`, and
`orig_from_user` / `orig_to_user` for questions), and on the server's database

```sql
SELECT teamx_unmerge_person('alice@example.com');  -- returns the number of sessions moved back
```

makes the key its own person again, moves its sessions (with their events, transcripts,
handoffs and touches), decisions, search documents and questions back, and keeps it from
being merged automatically again (`people.no_merge`). Rows merged before v0.3 (migration 10)
have no recorded original key and stay with the primary.

## Semantic search

Semantic search needs the `vector` extension (pgvector) in Postgres. `serve` creates it when its
user may; otherwise create it once as a superuser (`CREATE EXTENSION vector;`). Without the
extension or the key the server works as before: full-text search, no vectors. With both,
`team_search` / `teamx search` ranks full-text and nearest-meaning hits together (the query is
embedded while full-text search runs; an embedding slower than 800 ms is skipped and full-text
results stand alone), and an auto-recorded decision that repeats a recent one by meaning
(cosine distance below 0.04) is marked `duplicate_of` the earlier one: it stays in the
database but is left out of the digest, search, standup and `team_ask` answers. When the earlier one is
edited, the mark is taken off and the two are compared again. The immediate
answer of `team_ask` also looks up that person's decisions and sessions by meaning, under the
same 800 ms limit and with the same fallback.

The decisions shown with a prompt and the similar ones of `team_remember` are found by meaning too. A
prompt waits at most `--hint-wait` for its embedding, otherwise it is searched for by words; after three failures or
longer waits in a row the server searches by words for a minute before it asks the API again. The whole search takes
at most 2 s, since the hook gives up after 3 s. A decision that has no embedding yet is found by its words.

## Thresholds of the decisions shown

A decision is shown with a prompt when it is closer than a floor and not much farther than the
closest one; otherwise nothing is shown. The scale depends on the embedding model, so measure before you change it, on a
**scratch** database (the schema `hints_eval` is dropped and filled anew):

```sh
export TEAMX_EMBED_API_KEY=… TEAMX_EMBED_URL=… TEAMX_EMBED_MODEL=…   # as for the server; without a key only words are measured
go run ./cmd/teamx-hints -db postgres://teamx:test@127.0.0.1:5432/teamx
```

It sends 31 questions about 36 made-up decisions in other words, in Russian and English, and 16 unrelated prompts through
the code of the prompt hook, and prints for every threshold how many questions got the right decision,
the share of right lines, how many unrelated prompts brought nothing, and the latency of the API. `-v` lists each
prompt, `-data` takes your own set.

By words (share 0.2) 8 of the 31 questions get their decision, 8 of the 9 lines shown are right and all 16 unrelated
prompts bring nothing: words miss most paraphrases but add little noise.

The defaults by meaning (0.6 and 0.05) were chosen on this made-up set for `text-embedding-3-small`: 20 of the 31
questions get their decision, 80% of the lines shown are right, and 15 of the 16 unrelated prompts bring nothing. On a
second made-up set that was not used for the choice (`-data cmd/teamx-hints/holdout.json`, 40 questions and 25 unrelated
prompts) it is 18 of 40, 60% and 22 of 25. Another model needs its own measurement.
