package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/guard"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/mcp"
	"github.com/enyonee/teamx/internal/privacy"
	"github.com/enyonee/teamx/internal/redact"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/update"
)

// cli is what the people-facing commands share: the server, the working directory the
// identity and repository come from (as for the hooks), and the output streams.
type cli struct {
	c    *client.Client
	cwd  string
	out  io.Writer
	errw io.Writer
	now  func() time.Time
}

const cliAgent = "cli"

func (x *cli) actor() api.Actor { return ident.Actor(x.cwd, cliAgent) }

// refusePrivate stops a command that sends something to the team when this directory is
// private, as the MCP tools and hooks do; reading commands are not affected.
func (x *cli) refusePrivate(cmd string) error {
	if why := hook.WhyHere(x.cwd, ident.Repo(x.cwd)); why != "" {
		return fmt.Errorf("teamx %s is off here: this directory or session is private (%s), nothing is sent to the team. "+
			"Reading (now, search, inbox, standup, watch) works; to share, run it outside the private "+
			"directory or repository, or unset TEAMX_PRIVATE / run `teamx private off`", cmd, why)
	}
	return nil
}

// parseFlags parses flags that may stand anywhere on the line (`teamx ask bob "why?" --json`)
// and returns the remaining arguments.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return rest, nil
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newFlags(name string, errw io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errw)
	return fs
}

func (x *cli) call(method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return x.friendly(x.c.Do(ctx, method, path, in, out))
}

// friendly adds what to do next to a network failure.
func (x *cli) friendly(err error) error {
	if err == nil || client.IsHTTP(err) {
		return err
	}
	what, hint := diagnose(err, x.c.URL, 30*time.Second)
	msg := fmt.Sprintf("cannot reach the server %s: %s", x.c.URL, what)
	if hint != "" {
		msg += " (" + hint + ")"
	}
	return errors.New(msg + "; run `teamx doctor` to check the setup")
}

func (x *cli) printJSON(v any) error {
	enc := json.NewEncoder(x.out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// age renders an RFC 3339 time as "3m ago".
func (x *cli) age(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ts
	}
	return ago(x.now().Sub(t))
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// oneLine collapses whitespace and cuts to n runes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// indent writes text under a label, wrapped by the caller's indentation.
func indentBlock(s, pad string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := range lines {
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------- now

func (x *cli) nowCmd(args []string) error {
	fs := newFlags("now", x.errw)
	repo := fs.String("repo", "", "repository (default: the one in the current directory)")
	task := fs.String("task", "", "show only this task")
	all := fs.Bool("all", false, "all repositories")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New("usage: teamx now [--repo R] [--task T] [--all] [--json]")
	}
	r := *repo
	if r == "" && *task == "" && !*all {
		r = ident.Repo(x.cwd)
	}
	q := url.Values{}
	if r != "" {
		q.Set("repo", r)
	}
	if *task != "" {
		q.Set("task", *task)
	}
	var out api.NowResponse
	if err := x.call("GET", "/v1/now?"+q.Encode(), nil, &out); err != nil {
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	scope := "all repositories"
	switch {
	case r != "" && *task != "":
		scope = r + ", task " + *task
	case r != "":
		scope = r
	case *task != "":
		scope = "task " + *task
	}
	if len(out.Sessions) == 0 {
		fmt.Fprintf(x.out, "Nobody has been working in %s in the last 24 hours.\n", scope)
		if r != "" && *repo == "" {
			fmt.Fprintln(x.out, "Use --all to see every repository.")
		}
		return nil
	}
	live := 0
	for _, s := range out.Sessions {
		if s.Live {
			live++
		}
	}
	fmt.Fprintf(x.out, "Sessions in %s, last 24h: %d (%d live)\n", scope, len(out.Sessions), live)
	for _, s := range out.Sessions {
		state := "ended " + s.Heartbeat
		if s.Live {
			state = "live, active " + s.Heartbeat
		}
		who := s.User
		if s.Agent != "" {
			who += " (" + s.Agent + ")"
		}
		head := fmt.Sprintf("\n%s — %s", who, state)
		if r == "" && s.Repo != "" {
			head += " — " + s.Repo
		}
		if s.Task != "" {
			head += " — task " + s.Task
		}
		if s.Waiting != "" {
			head += " — " + s.Waiting
		}
		head += " — teamx " + cmp.Or(s.ClientVersion, "unknown")
		if s.ClientVersionReason != "" {
			head += " (" + api.NoVersion(s.ClientVersionReason) + ")"
		}
		fmt.Fprintln(x.out, head)
		field := func(label, v string) {
			if strings.TrimSpace(v) != "" {
				fmt.Fprintf(x.out, "  %-7s %s\n", label+":", oneLine(v, 200))
			}
		}
		field("goal", s.Goal)
		field("plan", s.Plan)
		field("latest", s.LatestResult)
	}
	return nil
}

// ---------------------------------------------------------------- ask

func (x *cli) ask(args []string) error {
	fs := newFlags("ask", x.errw)
	asJSON := fs.Bool("json", false, "machine-readable output")
	session := fs.String("session", "", "the asking agent session: only it gets the answer (none: see teamx inbox)")
	kind := fs.String("kind", api.KindQuestion, "question, fyi (for information, no answer) or agreement (a proposal)")
	initiator := fs.String("initiator", "", "who started it: agent or operator (empty: unknown)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) < 2 {
		return errors.New(`usage: teamx ask <name|e-mail> <question…> [--kind question|fyi|agreement] [--initiator agent|operator] [--session ID] [--json]   (names come from "teamx now")`)
	}
	if err := x.refusePrivate("ask"); err != nil {
		return err
	}
	to, question := rest[0], strings.Join(rest[1:], " ")
	var out api.AskResponse
	err = x.call("POST", "/v1/ask", api.AskRequest{Actor: x.actor(), ToUser: to, Question: redact.String(question),
		Repo: ident.Repo(x.cwd), Task: ident.Task(x.cwd), SessionID: *session, Kind: *kind,
		Initiator: *initiator}, &out)
	if err != nil {
		return err
	}
	old := out.Unsupported(*kind)
	if *asJSON {
		if old != "" {
			fmt.Fprintln(x.errw, old)
		}
		return x.printJSON(out)
	}
	if out.Duplicate {
		fmt.Fprintf(x.out, "You already asked this: question #%d to %s is still open.\n", out.QuestionID, out.ToUser)
	} else {
		fmt.Fprintf(x.out, "Question #%d sent to %s.\n", out.QuestionID, out.ToUser)
	}
	if out.RecipientSessionLive {
		fmt.Fprintln(x.out, "They have a live session: the question reaches it on its next turn.")
	} else {
		fmt.Fprintln(x.out, "They have no live session: the question waits in their inbox until they start one.")
	}
	if old != "" {
		fmt.Fprintln(x.out, old)
	} else if *kind == api.KindFYI {
		return nil // nothing was asked: no stored context, no answer to wait for
	}
	if strings.TrimSpace(out.AutoAnswer) != "" {
		fmt.Fprintf(x.out, "\nFrom their stored context (not their own words):\n%s\n", indentBlock(out.AutoAnswer, "  "))
		if out.HasCommand || guard.HasCommand(out.AutoAnswer) {
			fmt.Fprintln(x.out, guard.CommandLine)
		}
	} else {
		fmt.Fprintln(x.out, "\nNothing in their stored context matches the question.")
	}
	fmt.Fprintf(x.out, "\nSee their live answer with `teamx inbox` (question #%d).\n", out.QuestionID)
	return nil
}

// ---------------------------------------------------------------- announce

// announce sends one message for information to the whole team. --initiator operator has to be
// given: without it an agent could announce without having been told to.
func (x *cli) announce(args []string) error {
	fs := newFlags("announce", x.errw)
	asJSON := fs.Bool("json", false, "machine-readable output")
	session := fs.String("session", "", "the agent session that sends it")
	initiator := fs.String("initiator", "", "operator: a person decided to send it (required)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(strings.Join(rest, " "))
	if text == "" {
		return errors.New("usage: teamx announce <text…> --initiator operator [--session ID] [--json]")
	}
	if err := x.refusePrivate("announce"); err != nil {
		return err
	}
	var out api.AnnounceResponse
	err = x.call("POST", "/v1/announce", api.AnnounceRequest{Actor: x.actor(), Text: redact.String(text), Repo: ident.Repo(x.cwd),
		Task: ident.Task(x.cwd), SessionID: *session, Initiator: *initiator}, &out)
	if client.NoRoute(err) {
		return errors.New(api.OldNoAnnounce)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return x.printJSON(out)
	}
	fmt.Fprintf(x.out, "In the inbox of %d, for information:\n", len(out.Recipients))
	for _, p := range out.Recipients {
		again := ""
		if p.Duplicate {
			again = " — had it already"
		}
		fmt.Fprintf(x.out, "  %s (%s)%s\n", oneLine(p.Name, 120), p.UserKey, again)
	}
	for _, p := range out.Failed {
		fmt.Fprintf(x.out, "  NOT sent to %s\n", oneLine(p, 200))
	}
	fmt.Fprintln(x.out, out.Note)
	return nil
}

// ---------------------------------------------------------------- inbox

func (x *cli) inbox(args []string) error { return x.inboxCtx(context.Background(), args) }

func (x *cli) inboxCtx(ctx context.Context, args []string) error {
	fs := newFlags("inbox", x.errw)
	asJSON := fs.Bool("json", false, "machine-readable output")
	follow := fs.Bool("follow", false, "keep running and print one line per new question to you or answer to yours")
	interval := fs.Duration("interval", 5*time.Second, "--follow: how often to ask the server")
	once := fs.Bool("once", false, "--follow: exit after the first new item (network warnings go to stderr)")
	session := fs.String("session", "", "--follow: the agent session (state between --once restarts, quiet mode)")
	notifier := fs.Bool("notifier", false, "--follow: run as the user's one background desktop notifier (Codex hooks start it)")
	all := fs.Bool("all", false, "the latest messages, closed ones too (default: only what is open)")
	life := fs.Duration("for", 0, "--follow: stop after this long (0: run until stopped)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	var id int64
	if len(rest) == 1 && !*all && !*follow {
		if id, err = strconv.ParseInt(strings.TrimPrefix(rest[0], "#"), 10, 64); err != nil || id <= 0 {
			return fmt.Errorf("%q is not a question id: see `teamx inbox`", rest[0])
		}
		rest = nil
	}
	if len(rest) > 0 || (*follow && (*asJSON || *all)) || ((*once || *notifier || *life != 0 || *session != "") && !*follow) || *life < 0 {
		return errors.New("usage: teamx inbox [<id> | --all] [--json] | teamx inbox --follow [--once | --notifier] [--session ID] [--for 12h] [--interval 5s]")
	}
	if *follow {
		if *interval < time.Second {
			return errors.New("--interval must be at least 1s")
		}
		sid := *session
		o := followOpts{interval: *interval, once: *once, session: sid, stateDir: spool.StateDir(),
			// the user's notifier (no session of its own) honours the quiet mode of the session
			// an item wakes
			notify:   func(evSession string) bool { return client.NotifyOn() && !hook.Quiet(sid) && !hook.Quiet(evSession) },
			replaced: update.Running().Replaced}
		if *once || *notifier {
			// an agent's follower: quiet mode stops it (a person's own --follow keeps running)
			o.quiet = func() bool { return hook.Quiet(sid) }
		}
		if *once && sid != "" {
			// a private session is not woken by teammates, also when an older client's hint
			// started this command or the session became private since. The directory is the
			// session's own: its shell may have moved to a private one.
			dir, repo := "", ""
			if s, ok := hook.SessionSeen(sid); ok && s.Cwd != "" {
				dir, repo = s.Cwd, ident.Repo(s.Cwd)
			}
			here := privacy.Why(dir, repo) != ""
			o.private = func() bool { return here || privacy.SessionOn(sid) }
		}
		if *notifier {
			o.pidFile = hook.NotifierPIDFile()
		}
		if *life > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, *life)
			defer cancel()
		}
		return x.followInbox(ctx, o)
	}
	me := x.actor()
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := mcp.Inbox(cctx, x.c, me.Key(), id, *all)
	if err != nil {
		return x.friendly(err)
	}
	if *asJSON {
		return x.printJSON(out)
	}
	fmt.Fprintf(x.out, "Inbox of %s\n", me.Key())
	if out.Note != "" {
		fmt.Fprintln(x.out, out.Note)
	}
	text := func(s string) string { return oneLine(s, 300) }
	if id != 0 {
		text = func(s string) string { return strings.TrimSpace(indentBlock(s, "     ")) }
	}
	toMe := out.ToMe
	open := 0
	for _, it := range toMe {
		if it.Kind != api.KindFYI && (it.Status == "pending" || it.Status == "delivered") {
			open++
		}
	}
	fmt.Fprintf(x.out, "\nQuestions for you (%d, %d waiting for an answer):\n", len(toMe), open)
	if len(toMe) == 0 {
		fmt.Fprintln(x.out, "  none")
	}
	for _, it := range toMe {
		fmt.Fprintf(x.out, "  #%d from %s, %s — %s\n", it.ID, it.From, x.age(it.TS.Format(time.RFC3339)), itemStatus(it))
		fmt.Fprintf(x.out, "     %s\n", text(it.Question))
		if it.TopicSession != "" {
			fmt.Fprintf(x.out, "     closer to it: session %s, which has not woken up\n", oneLine(it.TopicSession, 8))
		}
		if it.Answer != nil {
			fmt.Fprintf(x.out, "     your answer: %s\n", text(*it.Answer))
		} else if it.Status != "expired" && it.Kind != api.KindFYI {
			fmt.Fprintf(x.out, "     reply: teamx reply %d <your answer>\n", it.ID)
		}
	}
	fmt.Fprintf(x.out, "\nYour questions (%d):\n", len(out.FromMe))
	if len(out.FromMe) == 0 {
		fmt.Fprintln(x.out, "  none")
	}
	for _, it := range out.FromMe {
		fmt.Fprintf(x.out, "  #%d to %s, %s — %s\n", it.ID, it.To, x.age(it.TS.Format(time.RFC3339)), itemStatus(it))
		fmt.Fprintf(x.out, "     %s\n", text(it.Question))
		if it.Answer != nil {
			fmt.Fprintf(x.out, "     answer: %s\n", text(*it.Answer))
		}
	}
	if out.More {
		fmt.Fprintln(x.out, "\nMore is open than listed: answer these first.")
	}
	if out.View == core.ViewOpen {
		fmt.Fprintln(x.out, "\nOnly what is open, cut short. In full: teamx inbox <id>; closed ones too: teamx inbox --all.")
	}
	return nil
}

// itemStatus is the status of an inbox item with its kind.
func itemStatus(it core.InboxItem) string {
	switch {
	case it.ToOperatorAt != nil && it.Status == "delivered":
		return "passed to the operator, no answer yet"
	case it.Agreed:
		return "agreed"
	case it.Kind == api.KindFYI:
		return "for information"
	case it.Kind == api.KindAgreement:
		return "proposal, " + it.Status
	}
	return it.Status
}

// ---------------------------------------------------------------- reply

func (x *cli) reply(args []string) error {
	fs := newFlags("reply", x.errw)
	asJSON := fs.Bool("json", false, "machine-readable output")
	agreed := fs.Bool("agreed", false, "accept the proposal (kind agreement): it is recorded as a decision")
	toOperator := fs.Bool("to-operator", false, "no answer yet: only the operator can give it, and they have been shown the question")
	initiator := fs.String("initiator", "", "whose answer it is: agent or operator (empty: unknown)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if *toOperator != (len(rest) == 1) || len(rest) == 0 {
		return errors.New("usage: teamx reply <question id> <answer…> [--agreed] [--initiator agent|operator] [--json] | " +
			"teamx reply <question id> --to-operator   (ids: teamx inbox)")
	}
	if err := x.refusePrivate("reply"); err != nil {
		return err
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(rest[0], "#"), 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("%q is not a question id: see `teamx inbox`", rest[0])
	}
	var out api.ReplyResponse
	err = x.call("POST", "/v1/reply", api.ReplyRequest{Actor: x.actor(), QuestionID: id,
		Answer: redact.String(strings.Join(rest[1:], " ")), Agreed: *agreed, ToOperator: *toOperator, Initiator: *initiator}, &out)
	if *toOperator && client.AnswerRequired(err) {
		return errors.New(api.OldNoToOperator)
	}
	if err != nil {
		return err
	}
	old := out.Unsupported(*agreed)
	if *asJSON {
		if old != "" {
			fmt.Fprintln(x.errw, old)
		}
		return x.printJSON(out)
	}
	if old != "" {
		fmt.Fprintln(x.out, old)
	} else if out.ToOperator {
		fmt.Fprintf(x.out, "Question #%d is marked as passed to the operator; the asker sees it. It still needs an answer.\n", id)
	} else if out.AlreadyAnswered {
		fmt.Fprintf(x.out, "Question #%d already has this answer; nothing was added.\n", id)
	} else if out.Agreed && *initiator == api.ByAgent {
		fmt.Fprintf(x.out, "Agreed on #%d. %s\n", id, out.Note)
	} else if out.Agreed {
		fmt.Fprintf(x.out, "Agreed on #%d; recorded as a decision. The asker sees it on their next turn.\n", id)
	} else if out.Withdrawn {
		fmt.Fprintf(x.out, "Took back the agreement on #%d; its decision is no longer listed. The asker sees it on their next turn.\n", id)
	} else {
		fmt.Fprintf(x.out, "Answered question #%d. The asker sees it on their next turn.\n", id)
	}
	return nil
}

// ---------------------------------------------------------------- remember

func (x *cli) remember(args []string) error {
	fs := newFlags("remember", x.errw)
	kind := fs.String("kind", "decision", "decision, finding or lesson")
	super := fs.String("supersedes", "", "comma-separated ids of the decisions this one replaces")
	asJSON := fs.Bool("json", false, "machine-readable output")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(strings.Join(rest, " "))
	if text == "" {
		return errors.New("usage: teamx remember <text…> [--kind decision|finding|lesson] [--supersedes ID,…] [--json]")
	}
	if err := x.refusePrivate("remember"); err != nil {
		return err
	}
	if !contains(api.KnowledgeKinds, *kind) {
		return fmt.Errorf("--kind must be one of %s, got %q", strings.Join(api.KnowledgeKinds, ", "), *kind)
	}
	ids, err := parseIDs(*super)
	if err != nil {
		return err
	}
	repo := ident.Repo(x.cwd)
	var out api.RememberResponse
	err = x.call("POST", "/v1/remember", api.RememberRequest{Actor: x.actor(), Repo: repo, Task: ident.Task(x.cwd),
		Kind: *kind, Text: redact.String(text), Supersedes: ids}, &out)
	if err != nil {
		return err
	}
	old := out.Unsupported(ids)
	if old != "" {
		fmt.Fprintln(x.errw, old)
	}
	if *asJSON {
		return x.printJSON(out)
	}
	where := "for " + repo
	if repo == "" {
		where = "(no repository detected here)"
	}
	if out.Stored {
		fmt.Fprintf(x.out, "Recorded %s #%d %s. Teammates see it in their next session digest.\n", *kind, out.ID, where)
	} else if e := out.Existing; e != nil && e.Status != api.StatusCurrent {
		fmt.Fprintln(x.out, out.Note)
	} else {
		fmt.Fprintf(x.out, "Already recorded %s: the same text is in the team's knowledge, nothing added.\n", where)
	}
	if old == "" && len(out.Superseded) > 0 {
		fmt.Fprintf(x.out, "Replaced: %s.\n", idList(out.Superseded))
	}
	if len(out.Similar) > 0 {
		fmt.Fprintln(x.out, "Similar decisions, still current (replace: the same command with --supersedes ID,…):")
		for _, d := range out.Similar {
			fmt.Fprintf(x.out, "  #%d %s, %s: %s\n", d.ID, d.User, d.When, d.Text)
		}
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// isNetErr reports a failure to reach the server (as opposed to an answer from it).
func isNetErr(err error) bool {
	var ne net.Error
	return err != nil && !client.IsHTTP(err) && (errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded))
}
