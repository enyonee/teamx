// Command teamx shares the working context of coding agents across a team.
//
//	teamx serve                                  HTTP API server (Postgres)
//	teamx hook --agent claude <Event>            agent hook: native JSON on stdin
//	teamx mcp [--agent claude]                   stdio MCP server with the team tools
//	teamx install --agent claude [--scope user|project] [--url URL]
//	teamx uninstall --agent claude [--scope user|project]
//	teamx healthcheck [--url URL]                exit 0 when the server and its database answer
//	teamx spool flush                            deliver events queued by short-lived hooks
//	teamx now|ask|inbox|reply|remember           the team from a terminal (for people)
//	teamx watch | standup | stats | doctor       live feed, digest per person, setup check
//	teamx versions                               the teamx version of every teammate's clients
//	teamx quiet on|off|status                    stop a session (or all) reacting to teammates
//	teamx update [--check]                       replace this binary with the latest release
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/enyonee/teamx/internal/adapter"
	_ "github.com/enyonee/teamx/internal/adapter/claude"
	_ "github.com/enyonee/teamx/internal/adapter/codex"
	_ "github.com/enyonee/teamx/internal/adapter/hermes"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/mcp"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/update"
)

// version is set at release build time (-X main.version=...); a `go install …@vX.Y.Z` build
// takes the module version instead, so /health and `teamx version` name it either way.
var version = "dev"

func init() {
	if version != "dev" {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version
	}
}

const usage = `teamx — shared working context for a team's coding agents

Usage:
  teamx serve [--addr 127.0.0.1:8765] [--database-url URL]
  teamx hook --agent <agent> <native-event>     (reads the hook JSON on stdin)
  teamx mcp [--agent <agent>]
  teamx install --agent <agent> [--scope user|project] [--project-dir DIR] [--url URL] [--dry-run]
  teamx uninstall --agent <agent> [--scope user|project] [--project-dir DIR] [--dry-run]
  teamx healthcheck [--url URL]                 (exit 0 when GET /health answers 200; for containers)
  teamx spool flush                             (deliver events queued by short-lived hooks)
  teamx now [--repo R] [--task T] [--all] [--json]       who is doing what (default: this repository)
  teamx ask <name> <question…> [--kind question|fyi|agreement] [--initiator agent|operator] [--json]  ask a teammate; stored context answers at once
  teamx announce <text…> --initiator operator [--json]   one message for information to the whole team
  teamx inbox [<id> | --all] [--json]                    what is open: questions to you and your own; <id>: one in full; --all: closed too
  teamx inbox --follow [--once] [--session ID] [--interval 5s]  one line (and a desktop notification) per new question to you / answer to yours
  teamx quiet on|off|status [--session ID | --global]   quiet mode: the agent is not woken by teammates and does not answer them
  teamx private on|off|status [--session ID | --global] private mode: the session reads the team, shares nothing
  teamx whoami [--set-name NAME] [--set-email EMAIL]    who you are to the team (writes the client config)
  teamx reply <id> <answer…> [--agreed] [--initiator agent|operator] [--json]  answer a question (again, to add to it)
  teamx reply <id> --to-operator                         no answer yet: the operator has been shown the question
  teamx remember <text…> [--kind decision|finding|lesson] [--supersedes ID,…] [--json]   (prints similar decisions)
  teamx decision edit <id> <text…> | hide <id> | restore <id>  [--reason R] [--json]
  teamx decision history [<id>] [--repo R] [--all] [--json]   who changed a decision and why; without id: the latest changes
  teamx watch [--repo R] [--all] [--turns] [--json]      live feed of the team (Ctrl-C to stop)
  teamx standup [--since 24h] [--repo R] [--all] [--user U] [--json]
  teamx stats [--since 7d] [--user U] [--json]           how much the agents settle by themselves
  teamx versions [--json]                                who runs which teamx version, and what to do about it
  teamx search <words…> [--repo R] [--limit N] [--json]  search the team's decisions and session summaries
  teamx doctor [--json]                                  check server, hooks, MCP, identity, spool (exit 1 on fail)
  teamx update [--check]                                 update this binary to the latest release (not past the server's version)
  teamx version

Environment:
  TEAMX_URL           server URL for hooks and MCP (default: config file, else ` + client.DefaultURL + `)
  TEAMX_DATABASE_URL  Postgres URL for serve
  TEAMX_ADDR          listen address for serve (default 127.0.0.1:8765)
  TEAMX_SPOOL         local outbox of deferred hook events (default ~/.local/state/teamx/spool,
                      on Windows %LOCALAPPDATA%\teamx\spool)
  TEAMX=off           disable hooks
  TEAMX_PRIVATE=1     private session: reads the team's context, shares nothing (see README; or teamx private on)
  TEAMX_USER_NAME, TEAMX_USER_EMAIL  who you are (over user_name/user_email in the config, over git)
  TEAMX_QUIET=1       quiet mode for every session (as "quiet": true in the config)
  TEAMX_NOTIFY=0      no desktop notifications (as "notify": false in the config)
  TEAMX_PUSH=0        inbox --follow and watch poll instead of using the server's WebSocket
  TEAMX_STATE_DIR     small client state (default ~/.local/state/teamx/state)
  TEAMX_AUTOUPDATE=0  no automatic updates (as "autoupdate": false in the config); otherwise a
                      session start checks at most every 6 h and updates in the background
  TEAMX_RELEASES_URL  release source (default https://github.com/enyonee/teamx/releases)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	client.Version = version
	if runtime.GOOS == "windows" && cmd != "serve" {
		// a running teamx.exe cannot be overwritten: the update renamed it; remove it now
		if exe, err := update.Executable(); err == nil {
			update.CleanOld(exe)
		}
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "hook":
		os.Exit(hookCmd(args))
	case "mcp":
		err = mcpCmd(args)
	case "spool":
		err = spoolCmd(args, os.Stdout)
	case "healthcheck":
		os.Exit(healthcheckCmd(args, os.Stdout, os.Stderr))
	case "now", "ask", "announce", "inbox", "reply", "remember", "decision", "watch", "standup", "stats", "search", "versions":
		err = peopleCmd(cmd, args)
	case "quiet":
		cwd, _ := os.Getwd()
		err = quietCmd(args, os.Stdout, os.Stderr, cwd)
	case "private":
		cwd, _ := os.Getwd()
		err = privateCmd(args, os.Stdout, os.Stderr, cwd)
	case "whoami":
		cwd, _ := os.Getwd()
		err = whoamiCmd(args, os.Stdout, os.Stderr, cwd)
	case "doctor":
		cwd, _ := os.Getwd()
		os.Exit(doctorCmd(args, os.Stdout, os.Stderr, cwd))
	case "install", "uninstall":
		err = installCmd(cmd, args, os.Stdout)
	case "update":
		os.Exit(updateCmd(args, os.Stdout, os.Stderr))
	case "version", "--version":
		fmt.Println(versionLine())
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "teamx:", err)
		os.Exit(1)
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// envFloat reads a number from the environment (0 when it is not set or is no number).
func envFloat(name string) float64 {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		slog.Warn("not a number: the default is used", "variable", name)
	}
	return f
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", env("TEAMX_ADDR", "127.0.0.1:8765"), "listen address")
	dbURL := fs.String("database-url", env("TEAMX_DATABASE_URL", os.Getenv("DATABASE_URL")), "Postgres URL")
	digest := fs.Int("digest-chars", 4200, "size bound of the session-start digest")
	ttl := fs.Duration("question-ttl", 24*time.Hour, "an unanswered question expires after this long")
	opTTL := fs.Duration("operator-ttl", 7*24*time.Hour, "a question passed to the operator expires after this long")
	fyiTTL := fs.Duration("fyi-ttl", 30*24*time.Hour, "a message for information waits this long to be shown")
	remind := fs.Duration("remind-after", 2*time.Hour, "remind the operator once of a question unanswered for this long")
	sleep := fs.Duration("sleep-after", 15*time.Minute, "a question not shown for this long leaves a sleeping session on its topic for the latest one")
	annIdle := fs.Duration("announce-idle", 30*24*time.Hour, "announcements leave out people not seen for this long")
	annSkip := fs.String("announce-skip", env("TEAMX_ANNOUNCE_SKIP", strings.Join(core.DefaultConfig().AnnounceSkip, ",")),
		"comma-separated patterns of keys and e-mails (test identities) announcements leave out")
	hops := fs.Int("max-hops", 4, "longest chain of questions asked while answering questions")
	threads := fs.Int("thread-limit", 10, "most messages (questions and answers) in one thread; then the agents take it to their operators")
	idle := fs.Duration("session-idle", 2*time.Hour, "close an active session after this long without events")
	handoffs := fs.Duration("handoff-retention", 30*24*time.Hour, "delete task handoffs of sessions closed longer ago than this")
	embedURL := fs.String("embed-url", os.Getenv("TEAMX_EMBED_URL"), "OpenAI-compatible embeddings API base (default https://api.openai.com/v1 when a key is set)")
	embedModel := fs.String("embed-model", env("TEAMX_EMBED_MODEL", "text-embedding-3-small"), "embedding model (must return 1536 numbers)")
	embedEvery := fs.Duration("embed-interval", 15*time.Second, "how often new decisions and session summaries are embedded")
	hints := core.HintConfig{}
	fs.IntVar(&hints.Max, "hints", 3, "most decisions shown with a prompt they are about (0: none)")
	fs.Float64Var(&hints.Distance, "hint-distance", envFloat("TEAMX_HINT_DISTANCE"), "decisions at this cosine distance or farther are not close (0: default 0.6)")
	fs.Float64Var(&hints.Margin, "hint-margin", envFloat("TEAMX_HINT_MARGIN"), "allowed distance from the closest decision (0: default 0.05)")
	fs.Float64Var(&hints.Share, "hint-share", envFloat("TEAMX_HINT_SHARE"), "without embeddings: least share of common words, 0 to 1 (0: default 0.2)")
	fs.DurationVar(&hints.Wait, "hint-wait", time.Second, "a prompt waits this long for the embeddings API (1.5s at most)")
	_ = fs.Parse(args)
	if hints.Max == 0 {
		hints.Max = -1
	}
	if *dbURL == "" {
		return errors.New("database URL is not set: pass --database-url or set TEAMX_DATABASE_URL")
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pool, err := core.NewPool(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	applied, err := core.Migrate(ctx, pool)
	if err != nil {
		return err
	}
	if len(applied) > 0 {
		log.Info("migrations applied", "versions", applied)
	}
	svc := core.New(pool, core.Config{DigestChars: *digest, QuestionTTL: *ttl, MaxHops: *hops, ThreadLimit: *threads, SessionIdle: *idle,
		HandoffRetention: *handoffs, OperatorTTL: *opTTL, FYITTL: *fyiTTL, RemindAfter: *remind, SleepAfter: *sleep,
		AnnounceIdle: *annIdle, AnnounceSkip: strings.FieldsFunc(*annSkip, func(r rune) bool { return r == ',' || r == ' ' }),
		Hints: hints,
		// the key comes only from the environment, so it never shows in the process list
		Embed: core.EmbedConfig{URL: *embedURL, Model: *embedModel, APIKey: os.Getenv("TEAMX_EMBED_API_KEY")}})
	if os.Getenv("TEAMX_EMBED_API_KEY") != "" && *embedEvery > 0 {
		log.Info("semantic search on", "model", *embedModel, "every", embedEvery.String())
		go func() {
			t := time.NewTicker(*embedEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := svc.EmbedPending(ctx); err != nil && ctx.Err() == nil {
						log.Warn("embedding failed", "err", err)
					}
				}
			}
		}()
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := svc.Sweep(ctx); err != nil && ctx.Err() == nil {
					log.Warn("sweep failed", "err", err)
				}
			}
		}
	}()
	server.Version = version
	if m := strings.TrimSpace(os.Getenv("TEAMX_MIN_CLIENT")); m != "" {
		if !update.Release(m) {
			return fmt.Errorf("TEAMX_MIN_CLIENT=%q is not a release version (vMAJOR.MINOR.PATCH)", m)
		}
		server.MinClient = m
	}
	srv := &http.Server{Addr: *addr, Handler: server.Handler(svc, pool.Ping, log),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("teamx listening", "addr", *addr, "version", version)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shut)
}

func hookCmd(args []string) int {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	agent := fs.String("agent", "claude", "agent adapter")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: teamx hook --agent <agent> <native-event>")
		return 0 // fail open even on a bad command line
	}
	return hook.Run(*agent, fs.Arg(0), os.Stdin, os.Stdout, os.Stderr, client.New())
}

func spoolCmd(args []string, stdout io.Writer) error {
	if len(args) != 1 || args[0] != "flush" {
		return errors.New("usage: teamx spool flush")
	}
	dir := spool.Dir()
	c := client.New()
	r, err := spool.Flush(context.Background(), dir, c)
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, spoolSummary(r, dir, c.URL))
	return nil
}

// spoolSummary describes one flush for a person.
func spoolSummary(r spool.Result, dir, url string) string {
	if r.Sent == 0 && r.Dropped == 0 && r.Kept == 0 {
		return fmt.Sprintf("spool: nothing queued in %s\n", dir)
	}
	out := fmt.Sprintf("spool: sent %d to %s, dropped %d (too old), left %d in %s\n", r.Sent, url, r.Dropped, r.Kept, dir)
	if r.Kept > 0 {
		out += "the server did not take the rest: check it with `teamx healthcheck`; the next hook or flush retries\n"
	}
	return out
}

func versionLine() string {
	return fmt.Sprintf("teamx %s (%s, %s/%s)", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func mcpCmd(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	agent := fs.String("agent", "", "agent name recorded with the actor")
	_ = fs.Parse(args)
	cwd, _ := os.Getwd()
	mcp.Version = version
	// recorded for `teamx doctor`: after an update this process keeps running the old version
	// until the agent's session restarts it (its tools are not cut off mid-work)
	defer update.Register(spool.StateDir(), "mcp", version)()
	s := &mcp.Server{Client: client.New(), Cwd: cwd, Agent: *agent}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go s.Announce(ctx)
	return s.Serve(os.Stdin, os.Stdout)
}

func installCmd(cmd string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	agent := fs.String("agent", "", "agent: "+fmt.Sprint(adapter.Names()))
	scope := fs.String("scope", "user", "user or project")
	dir := fs.String("project-dir", "", "project root for --scope project (default: current directory)")
	url := fs.String("url", "", "server URL to save in the client config (install only)")
	dry := fs.Bool("dry-run", false, "show what would change")
	_ = fs.Parse(args)
	a, err := adapter.Get(*agent)
	if err != nil {
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if r, err := filepath.EvalSymlinks(bin); err == nil {
		bin = r
	}
	opts := adapter.InstallOptions{Scope: *scope, ProjectDir: *dir, Binary: bin, DryRun: *dry}
	var changes []string
	if cmd == "install" {
		changes, err = a.Install(opts)
		if err == nil && *url != "" {
			if *dry {
				changes = append(changes, "would save server URL to "+client.ConfigPath())
			} else {
				p, serr := client.SaveConfig(client.Config{URL: *url})
				if serr != nil {
					err = serr
				} else {
					changes = append(changes, "saved server URL "+*url+" to "+p)
				}
			}
		}
	} else {
		changes, err = a.Uninstall(opts)
	}
	fmt.Fprint(stdout, installSummary(cmd, a.Name(), *scope, *dry, changes, err))
	return err
}

// installSummary reports an install or uninstall: each change, or that nothing had to change,
// and the next step.
func installSummary(cmd, agent, scope string, dry bool, changes []string, err error) string {
	var b strings.Builder
	dryNote := ""
	if dry {
		dryNote = " (dry run, nothing written)"
	}
	fmt.Fprintf(&b, "teamx %s --agent %s --scope %s%s:\n", cmd, agent, scope, dryNote)
	// adapters end with advice lines ("check ...") that are not changes
	var done, advice []string
	for _, c := range changes {
		if strings.HasPrefix(c, "check ") {
			advice = append(advice, c)
		} else {
			done = append(done, c)
		}
	}
	for _, c := range done {
		fmt.Fprintf(&b, "  - %s\n", c)
	}
	switch {
	case err != nil:
		b.WriteString("stopped on an error (printed below); only the changes listed above were made\n")
	case len(done) == 0 && cmd == "install":
		b.WriteString("already installed: nothing to change\n")
	case len(done) == 0:
		b.WriteString("not installed: nothing to remove\n")
	case dry:
		b.WriteString("run again without --dry-run to apply\n")
	case cmd == "install":
		fmt.Fprintf(&b, "done. Next: restart running %s sessions to load the hooks and the MCP tools; "+
			"check the server with `teamx healthcheck`\n", agent)
	default:
		fmt.Fprintf(&b, "done. Next: restart running %s sessions to drop the hooks and the MCP tools\n", agent)
	}
	if err == nil {
		for _, c := range advice {
			fmt.Fprintf(&b, "%s\n", c)
		}
	}
	return b.String()
}

// peopleCmd runs the commands for people: they use the identity and repository of the
// current directory, as the hooks do.
func peopleCmd(cmd string, args []string) error {
	cwd, _ := os.Getwd()
	x := &cli{c: client.New(), cwd: cwd, out: os.Stdout, errw: os.Stderr, now: time.Now}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := x.runCmd(ctx, cmd, args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

// runCmd runs one people command.
func (x *cli) runCmd(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "now":
		return x.nowCmd(args)
	case "ask":
		return x.ask(args)
	case "announce":
		return x.announce(args)
	case "inbox":
		return x.inboxCtx(ctx, args)
	case "reply":
		return x.reply(args)
	case "decision":
		return x.decision(args)
	case "remember":
		return x.remember(args)
	case "stats":
		return x.stats(args)
	case "versions":
		return x.versions(args)
	case "standup":
		return x.standup(args)
	case "search":
		return x.search(args)
	case "watch":
		return x.watch(ctx, args)
	}
	return fmt.Errorf("unknown command %q", cmd)
}
