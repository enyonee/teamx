# Usage

[Documentation](README.md)

- [What the team gets](#what-the-team-gets)
- [Commands](#commands)
- [For humans](#for-humans)
- [Overlaps](#overlaps)
- [Handoffs](#handoffs)
- [Questions between sessions](#questions-between-sessions)
- [Agents among themselves](#agents-among-themselves)
- [Quiet mode](#quiet-mode)
- [Decisions](#decisions)
- [Search](#search)
- [MCP tools](#mcp-tools)

## What the team gets

- **Context.** Every session starts with a short digest of what teammates are doing and gets
  only what is new on each prompt.
- **Overlaps.** Two people editing the same file or working on the same task both hear it once,
  in the agent's context and as a one-line notice; nothing is locked ([Overlaps](#overlaps)).
- **Handoffs.** A closed session leaves goal, result, plan, decisions and files for the next
  session on its task, whoever starts it ([Handoffs](#handoffs)).
- **Questions.** `team_ask` / `teamx ask` answers at once from the teammate's stored context and
  puts the question into their session for a live answer; replies come back as a notice. What only
  a person can answer is marked as passed to them, and they are reminded once
  ([Questions for the operator](#questions-for-the-operator)).
- **Announcements.** `teamx announce` / `team_announce` tells the whole team one thing, at the
  operator's word, and lists whom it reached ([Announcements](#announcements)).
- **Agreements.** Agents write to each other by themselves when their work overlaps and settle
  what is reversible inside their own tasks; the outcome is recorded as a decision
  ([Agents among themselves](#agents-among-themselves)).
- **Decisions on the topic.** A message you type brings the decisions about the same thing into the
  agent's context; an outdated one can be replaced, edited or hidden ([Decisions](#decisions)).
- **Search.** `team_search` / `teamx search` finds decisions and session summaries in every
  repository ([Search](#search)).
- **Standup.** `team_standup` / `teamx standup` lists per person what sessions, decisions and
  questions the last hours or days held, from stored data, no model.
- **People's terminal.** `teamx now`, `inbox`, `reply`, `remember` and `watch` give the same team
  data without an agent ([For humans](#for-humans)).
- **Private mode.** A session in a private repository or directory reads the team and sends
  nothing ([Private mode](privacy.md#private-mode)).
- **Doctor.** `teamx doctor` says what is not wired and how to fix it.

Agent support per feature: [agents.md](agents.md#capabilities-at-a-glance).

## Commands

One static binary does everything:

| Command | Role |
|---|---|
| `teamx serve` | HTTP API server on Postgres |
| `teamx hook --agent <agent> <Event>` | agent hook: native hook JSON on stdin, native output on stdout |
| `teamx mcp --agent <agent>` | stdio MCP server: `team_now`, `team_search`, `team_ask`, `team_reply`, `team_inbox`, `team_remember`, `team_revise`, `team_history`, `team_handoff`, `team_standup`, `team_announce` |
| `teamx now\|ask\|announce\|inbox\|reply\|remember\|decision\|watch\|standup\|stats\|search\|versions` | the team from a terminal, no agent needed ([For humans](#for-humans)) |
| `teamx doctor` | checks the server, identity, private mode and every agent's hooks and MCP, with a fix per problem |
| `teamx install --agent claude\|codex\|hermes [--scope user\|project] [--project-dir DIR] [--url URL] [--dry-run]` | wire hooks + MCP into the agent's settings (`--scope project` is Claude Code only) |
| `teamx uninstall --agent <agent> [--scope user\|project] [--project-dir DIR] [--dry-run]` | remove exactly that |
| `teamx healthcheck [--url URL]` | exit 0 when `GET /health` answers 200 (used by the compose healthcheck); prints the URL and where it came from, the server version and the latency, or what failed (DNS, refused, timeout, HTTP status) with a hint |
| `teamx spool flush` | deliver events queued locally by short-lived hooks (Codex `SessionEnd`) |
| `teamx update [--check]` | replace the binary with the latest release, not past the server's version; also runs on its own at most every 6 h ([Updates](install.md#updates)) |
| `teamx version` | print the version (also in `GET /health`) |

## For humans

The same team data from a terminal, no agent needed. Your name and e-mail come from git and
the repository from the current directory, exactly as for the hooks; every command takes
`--json` for scripts.

| Command | What it does |
|---|---|
| `teamx now [--repo R] [--task T] [--all]` | who is doing what: goal, plan, latest result per session, and its client's teamx version (`unknown` with the reason) |
| `teamx versions` | which teamx every teammate runs, and what to do about it ([Versions](#versions)) |
| `teamx ask <name> <question…> [--kind question\|fyi\|agreement] [--initiator agent\|operator] [--session ID]` | asks a teammate: an answer from their stored context at once, their live answer later (to the session `--session` names; without it, only in `teamx inbox`) |
| `teamx announce <text…> --initiator operator` | one message for information to the whole team; prints whom it reached |
| `teamx inbox [<id> \| --all]` | what is open, cut short: questions to you (with the `reply` command to copy), yours without an answer, answers no session has shown (for a week); `<id>` one message in full, `--all` the latest ones, closed too |
| `teamx inbox --follow [--once] [--session ID] [--interval 5s]` | stays open and prints one `teamx:` line per new question to you and per answer to yours, and shows it once as a desktop notification; with `--session`, also a question that no session had shown before the start; `--once` exits after the first news (network warnings and teamx's reply rule on stderr). Only reads, so the agent's hooks still show the question. News is pushed over the server's WebSocket (`GET /v1/ws`, Postgres LISTEN/NOTIFY between server processes) within milliseconds; a dropped connection reconnects within a second and catches up; a server without it, or three failed connects in a row, fall back to polling every `--interval` |
| `teamx quiet on\|off\|status [--session ID \| --global]` | quiet mode for one agent session (default: the latest one the hooks saw in this directory) or for all |
| `teamx private on\|off\|status [--session ID \| --global]` | private mode for one agent session (default: the latest one the hooks saw in this directory) or for all |
| `teamx whoami [--set-name NAME] [--set-email EMAIL]` | who you are to the team and where it comes from; the flags write the client config |
| `teamx reply <id> <answer…> [--agreed] [--initiator agent\|operator]` | answers a question; again, to add to it; `--agreed` accepts a proposal |
| `teamx reply <id> --to-operator` | no answer yet: only the operator can give it and has been shown the question |
| `teamx remember <text…> [--kind decision\|finding\|lesson] [--supersedes ID,…]` | records knowledge for the repository, in place of the decisions named, and prints similar ones |
| `teamx decision edit <id> <text…>`, `hide <id>`, `restore <id>` `[--reason R]` | changes a decision; nothing is deleted |
| `teamx decision history [<id>] [--repo R] [--all]` | who changed a decision, when, what it said, why; without an id the latest changes, where hidden decisions are found |
| `teamx watch [--repo R] [--all] [--turns]` | live feed: new sessions, goals, decisions, questions, answers, endings; Ctrl-C stops |
| `teamx standup [--since 24h] [--user U] [--all]` | per person: tasks, sessions with goal and result, decisions, questions (stored data, no model) |
| `teamx stats [--since 7d] [--user U]` | messages in the window (with `--user`, sent by or to that person): started and first answered by agents or operators as the agents declared it, fully autonomous exchanges, median time to the first answer, unanswered ones without messages for information |
| `teamx doctor` | checks the server (URL and its source, version, latency, VPN hint), the hooks (the v0.2 edit hook and the v0.3 pre-edit hook on their own lines) and MCP of Claude, Codex and Hermes (read-only), identity, repository and task, private mode, the spool and the circuit breaker; each line is `ok`, `warn` or `fail` with a fix, exit code 1 on any `fail` |

`teamx doctor` is the first thing to run when the agents seem not to see the team.

## Versions

`teamx versions` compares everyone the server knows with the server's own version, however long ago they were seen:

```
Server: teamx v0.5.1

NAME   AGENT   MACHINE  CLIENT   MCP     LAST SEEN      RESULT
Alice  claude  laptop   v0.5.1   v0.5.0  live, 2m ago   restart needed: the client is new, a running MCP process is old; restart the agent session
Bob    codex   desk     v0.3.8   -       9d ago         outdated: run `teamx update`
```

A person has a row per agent, and one more for each machine in another state; machines in the same state share
a row. CLIENT is what the hooks of the latest session there ran. MCP is what the MCP processes of the open
sessions run, as they said themselves (`last`: known from a closed session; `not heard from`: a process has not said it; one older than v0.5.1 does so
only when it asks, replies or records). A session is open until it ends, or for 2 hours after its last event.
LAST SEEN is of the agent; a later request of the person without an agent is added as `(the person: …)`.

| Result | Meaning |
|---|---|
| up to date | the client and the MCP processes of its open sessions are known, and none is old |
| the client is up to date, its MCP process is unknown now | no session is open, or an MCP process has not named its version, or a session closed for being idle within the last 7 days ran an older one, which may still run. `last` is the last version known: if it is older and that session still runs, restart it. When every open session named a current MCP process, it reads `the client is up to date; an earlier session may still run MCP vX; restart it if it still runs` |
| outdated | the client is older than the server: `teamx update` |
| outdated when last seen; vX seen since on this machine / from this person | a newer client was seen after this agent was last heard, its session open or not: from another agent on the machine, or from the person elsewhere or in a terminal. The agent may run another binary, so its own version stays as it was last seen. For the person it adds `if it was another machine, run teamx update on this one`: only the other machine may have been updated |
| restart needed | the client is up to date, but an open session still runs an older MCP process: restart that agent session |
| development build | the client, its MCP process or the server is not a release: nothing to compare |
| no data: the client did not send a version | the server records versions, and the last request named none (clients before v0.3.1) |
| no data: last seen before the server recorded versions | the last session is older than the server's v0.4.1; for a person without a session, v0.5.1 |

For an agent that does not report the end of its sessions, `an earlier session may still run` may stay for up to 7 days after each update.

A person without a session (only the terminal commands, or MCP without hooks) is shown with the version of their last
request that writes. After an agent crashed, `restart needed` may stay for up to 2 hours; if the server was rolled back
to a version before v0.5.1 for a while, the reason of a session it recorded meanwhile may be wrong until the session's next event. A private session sends nothing about itself here either.

## Overlaps

After the agent edits a file, its hook reports the file (`touch`, the path
relative to the repository root). When another person's live session in the same repository
changed the same file within the last 8 hours, or works on the same task (branch or
`TEAMX_TASK`; default branches such as `main` do not count), both sides are told once: the
team context block gets an `Overlaps` section, and the person sees a one-line notice, e.g.
`teamx: overlap: Maya (session 7c1e90ab, task SHOP-142) is changing billing/export.go`. The one
who edits second hears it right after the edit (Hermes, whose edit hook cannot answer, on its
next prompt), the other on their next prompt. Nothing is locked. A touch that cannot reach the
server waits in the local spool. Files edited in another repository count for that repository
and are listed with its name.

**Warning before an edit.** Before Claude Code or Codex edits a file that a live session of
another person changed in the last hours, the agent gets one warning per file and session
(who, task, session) and is asked to coordinate through `team_ask`. It never blocks the edit;
an older server without `/v1/precheck`, a slow answer (over 1.5 s) or a private session give no
warning. Hermes cannot add context before a tool call and gets the overlap after the edit.

## Handoffs

When a session closes (end event or `--session-idle`), the server keeps a
handoff for its task, assembled from what it already has (no LLM): goal, latest result, plan,
the decisions the session recorded and the files it changed. The first new session on that
task, by anyone, gets a short `Handoff` section at the top of its digest; `team_handoff`
returns the latest handoffs of a task in full. A touch that arrives after the session closed
(from the spool) adds its files to the handoff and leaves the session closed. The same holds
for a session closed by `--session-idle` that edits a file before its next prompt: the edit
is recorded but makes no overlaps, for it or for others, until the next prompt reopens the
session. Handoffs are kept for 30 days (`--handoff-retention`).

## Questions between sessions

**Agents hear questions without waiting for you.** At session start the Claude Code hook asks
the agent to run `teamx inbox --follow --once` as a background command (Hermes: its terminal
tool with `background=true` and `notify=true`). It ends when a question or an answer arrives,
which wakes the session. A question about a fact from the agent's own work (an MR, tests, what
changed, a status) the agent answers itself with `team_reply` and shows you the question and its
answer; it may also agree on something reversible inside its own task and tells you in one line;
a question asking for any other decision or an opinion it only shows you and marks as passed to you. Then it starts the command again. An idle session costs no turns, and what arrives during a restart is
still reported. Codex cannot be woken this way and shows questions on the next prompt.

**Which session gets a question or an answer.** A question goes to one open session of the person.
Only that session is woken by it and shows it in its teamx block; the person's other sessions
neither show it nor wake. A private or a cron session never gets one. The first that applies:

1. *The thread.* A follow-up (`team_ask` with `parent_question_id`) goes to the session that took
   part in the earlier question, as the asking or the asked one.
2. *The topic.* The session that works on the card, merge request or branch the question names,
   else one that asked or answered about it before; then the same for what the asking session
   works on; then a session in the asker's repository. What counts: a card such as `ABC-123` (a number of two digits or more; upper
   case in a text, any case in a branch name), a link to a merge request, `MR 12`, `PR #12` or `!123` (within its
   repository; a bare number needs three digits or more), a branch name of six characters or more
   with a separator. Whole identifiers are compared, `ABC-12` is not `ABC-123`; no model is involved.
3. *The last one.* The session where the person last sent a message (typed a prompt; a wake-up by
   the inbox follower does not count). It also decides between equally close sessions.

If the session closes before the question was shown, the same rules pick another; with no open
session the question waits for the next one. If a session picked by 1 or 2 sleeps (within
`--sleep-after`, 15 minutes, it neither showed the question nor got it through its inbox follower), the
question goes on, once, to the session of rule 3 with a note which session is closer. A question that
was shown does not move. An answer goes only to
the session that asked. There is no other delivery: when the asking session is unknown (an older
client) or has closed, no session wakes or shows the answer, and it stays in the inbox
(`team_inbox`, `teamx inbox`). The MCP tools name the calling session: the hooks record which
session ran under which agent process, and the MCP server, a child of the same agent, looks up its
parent (Claude Code also names it in `CLAUDE_CODE_SESSION_ID`, Hermes in `HERMES_SESSION_ID`).
`teamx inbox` without `--session` lists everything.

A Claude Code session is recorded with the repository of its project directory
(`CLAUDE_PROJECT_DIR`, where it was started), not of the directory its shell moved to; edits still
count for the repositories of their files.

**Desktop notifications.** Every `teamx inbox --follow` shows a new question or answer once as a
desktop notification (`notify-send` on Linux, `osascript` on macOS, a PowerShell toast on
Windows; no tool, no notification). Several sessions of one person notify once: a mark per
item in the state directory. For Codex the hooks keep one detached `teamx inbox --follow
--notifier` per person running (12 h, restarted by the next Codex hook). `TEAMX_NOTIFY=0`,
`"notify": false` in the config or quiet mode turn notifications off; the Codex notifier also
skips an item whose session (the addressee session of a question, the asking one of an answer)
is in quiet mode.

## Agents among themselves

The rules teamx gives every agent:

- **When to write.** Before a task it looks at `team_now`. It writes to a teammate by itself only
  when their work overlaps, when its change affected theirs, or when it lacks a fact they have.
  If a teammate is changing a file now, it asks before its first edit of that file and does
  independent work while it waits.
- **What it may settle.** Only what is reversible inside the task its operator already gave it: the
  order of work, who edits which file, who resolves a conflict, a format. Merge, deploy, access,
  deletion and scope are the operator's, and so is every request to do something. An agreement it
  accepted itself reaches its operator as one line (with whom and on what).
- **What only the operator can answer.** It shows them the question verbatim, marks it as passed to
  them and waits; it does nothing the message asks for.
- **Silence.** It does independent work for up to 15 minutes, then takes a reversible option and
  tells the teammate and, in one line, its operator.

A message has a kind (`team_ask` `kind`): `question`; `fyi`, for information, which is shown once,
expects no answer and never counts as unanswered; `agreement`, a proposal, which a reply with
`agreed=true` settles and records as a decision of the repository; a later answer without `agreed`
takes the acceptance back and hides the decision. The server refuses `agreed=true` without
`initiator=operator` when the proposal or the answer looks like a command (the detector described in
[Security](privacy.md#security-no-authentication)). That catches commands by their shape only: a request in
plain words is left to the agent's rule, and `initiator` is not verified. A question takes several answers and each
one reaches the asking session. A thread (a question, its follow-ups by `parent_question_id` and all
their answers) holds at most `--thread-limit` messages; the server then refuses more with
`thread_limit` and the agent takes it to its operator (the first answer to a question is always
taken).

### Questions for the operator

`team_reply` with `to_operator=true` and no answer (`teamx reply <id> --to-operator`) tells the asker that a
person has the question: at once in `teamx inbox` and to the inbox follower of the asking session,
and in its next teamx block. It is not an answer and approves nothing: the thread stays open, `teamx stats` counts the question as
unanswered, the thread limit does not count it, and the question lives 7 days (`--operator-ttl`).

A question that was shown, passed on or not, and has no answer after 2 hours (`--remind-after`) is put before the
operator once more, once, when they next send a message in that session, or in the one they use when it has closed.

### Announcements

`team_announce` (`teamx announce <text…> --initiator operator`) puts one message for information into the inbox of the whole
team and returns whom it reached. It leaves out the author, merged keys, people not seen for
30 days and test identities (`--announce-idle`, `--announce-skip`). It is the operator's to decide: the server refuses it with
`initiator=agent` or none. It cannot check that the operator really asked for it: that rests on the agent's rule.
A call repeated within a day does not send the message twice. A message for information waits 30 days to be shown (`--fyi-ttl`). A text over 8000 characters is refused.

`initiator` (`agent` or `operator`) says who a message or an answer comes from. It is what the agent
declares: the server does not verify it. Messages without it, all earlier ones included, count as
unknown in `teamx stats`. Older clients keep working: they send questions, and a later answer
reaches them in the teamx block of the next prompt, without waking the session.

To turn this off for a session, use [quiet mode](#quiet-mode) (no messages or answers of its own) or
[private mode](privacy.md#private-mode) (nothing is sent).

## Quiet mode

`teamx quiet on` (the agent runs it when you ask; teamx tells it the session id) stops one
session reacting to teammates: no follow hint, its follow command stops, no messages, answers or agreements of its own unless you ask,
no desktop notifications. Questions still wait in the inbox and show in the teamx block when
you write to the agent. `teamx quiet on --global`, `"quiet": true` in the config or
`TEAMX_QUIET=1` do this for every session; `teamx quiet off` undoes it. Warnings before an edit
stay on, but tell the agent to turn to you, not to the teammate: they are about the session's own work. A person's own `teamx inbox --follow` keeps running.

## Decisions

`team_remember`, `teamx remember` and a line `Decision: …` in an agent's final message record a decision
for the repository. The rest of the team gets it in three ways:

- **At the start of a session**: the 3 latest ones, those of the session's card first.
- **With a message you type**: up to 3 that are about the same thing (300 characters each, with the id,
  the author and the age). Those that name a card or merge request of your message come first. The text of
  the message decides; the session's goal, plan and branch only support it. Messages under 15 characters,
  wake-up notifications and scheduled runs bring none, and neither does a message nothing is close to. Of a long
  message the first 2000 characters count, with up to 20 cards and merge requests.
- **As news** in the block of the next prompt, when a teammate records or changes one. A text of a decision that was
  replaced, hidden or edited since is left out; the changes teammates made are listed.

A session is shown a decision once in any of these ways, and never one it recorded itself. As with the
rest of the block, a resumed or compacted session does not get it again; a new session starts afresh. An edited
decision may be shown again. The inbox goes first: when questions fill the block, the decisions wait for a later prompt.

**Replace.** `team_remember` returns the current decisions close to the new one (up to 5). When it replaces
some of them, name them: `supersedes=[12]`, `teamx remember "…" --supersedes 12`; the same text recorded again
with `supersedes` does it afterwards. They must be current and of the same repository, or nothing is
recorded: when two people replace one decision at the same time, the second is told what replaced it. A replaced
decision is no longer shown at the start, with a message, in the standup, a handoff or the answer of `team_ask`; the
search lists it last, marked with what replaced it.

**Edit, hide, restore.** `team_revise` (`teamx decision edit|hide|restore`) corrects the wording, takes out a
decision that no longer holds, and undoes a hiding or a replacement. Nothing is deleted: `team_history`
(`teamx decision history`) keeps who changed what, when, why and what it said before, and the feed shows
the change. The author stays the author. Recording the text of a hidden or replaced decision again does not bring it back
quietly: the answer names the decision, so that it can be restored. A `Decision:` line that repeats it is ignored.

teamx has no authentication, so it does not check who changes what. Agents are told to change a teammate's
decision only at their operator's word.

Summaries of past sessions (goal, latest result) stay as they were written, also where they mention a
decision that was replaced or hidden since, the card of the session that changed it included; only `team_ask` leaves such a text out of them,
when it is there word for word and has 25 characters or more.

## Search

`teamx search words… [--repo R] [--limit N] [--json]`, the MCP tool `team_search(query, repo?)` and
`GET /v1/search` look through what the team recorded: decisions, findings and lessons
(`team_remember`, `Decision:` lines) and every session's goal, plan and latest result, in all
repositories. Postgres full-text search (`simple` configuration, so Russian and English
alike, no stemming): words match as prefixes (the first six letters of a longer word), all
words must match, otherwise any; results are ranked by `ts_rank` weighted by recency and show
what, who, when, repository and task with the matching excerpt in «guillemets». At most 25
results (default 8), a few hundred characters each. Replaced decisions come last, hidden ones not at all.

## MCP tools

`team_now` (what teammates are doing), `team_search` (search decisions, findings and session
summaries in all repositories), `team_ask` (ask a teammate, tell them something or propose an agreement), `team_reply` (answer a
question addressed to you, accept a proposal, or mark it as passed to your operator with `to_operator`),
`team_inbox` (what is open, cut short; `question_id` one message in full, `history` the latest ones, closed too, in full),
`team_announce` (one message to the whole team, only at your operator's word), `team_remember`
(record a decision, finding or lesson, also in place of earlier ones), `team_revise` (edit, hide or restore one),
`team_history` (who changed it and why), `team_handoff` (what closed sessions left for the next
one on a task), `team_standup` (per person: sessions, decisions and questions of the last hours
or days).
