package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/update"
)

// check is one line of the doctor report.
type check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

func ok(name, detail string) check { return check{Name: name, Status: "ok", Detail: detail} }
func warn(name, detail, fix string) check {
	return check{Name: name, Status: "warn", Detail: detail, Fix: fix}
}
func fail(name, detail, fix string) check {
	return check{Name: name, Status: "fail", Detail: detail, Fix: fix}
}

// doctorCmd runs every check, prints the report and returns the exit code: 1 when anything
// failed, 0 otherwise (warnings do not fail).
func doctorCmd(args []string, stdout, stderr io.Writer, cwd string) int {
	fs := newFlags("doctor", stderr)
	asJSON := fs.Bool("json", false, "machine-readable output")
	timeout := fs.Duration("timeout", 5*time.Second, "server timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	checks := runDoctor(cwd, *timeout)
	failed := 0
	for _, c := range checks {
		if c.Status == "fail" {
			failed++
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"ok": failed == 0, "checks": checks})
	} else {
		fmt.Fprint(stdout, renderDoctor(checks))
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func renderDoctor(checks []check) string {
	var b strings.Builder
	b.WriteString("teamx doctor\n")
	counts := map[string]int{}
	width := 0
	for _, c := range checks {
		width = max(width, len(c.Name))
	}
	for _, c := range checks {
		counts[c.Status]++
		fmt.Fprintf(&b, "  %-4s  %-*s  %s\n", c.Status, width, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(&b, "        %-*s  fix: %s\n", width, "", c.Fix)
		}
	}
	fmt.Fprintf(&b, "\n%d ok, %d warn, %d fail", counts["ok"], counts["warn"], counts["fail"])
	switch {
	case counts["fail"] > 0:
		b.WriteString(": fix the failed items first\n")
	case counts["warn"] > 0:
		b.WriteString(": works, but see the warnings\n")
	default:
		b.WriteString(": all good\n")
	}
	return b.String()
}

func runDoctor(cwd string, timeout time.Duration) []check {
	checks := []check{checkServer(timeout)}
	checks = append(checks, checkIdentity(cwd), checkRepo(cwd), checkPrivate(cwd), checkQuiet(), checkNotify())
	if hook.Disabled() {
		checks = append(checks, warn("switch", "TEAMX=off is set: every hook does nothing", "unset TEAMX to turn teamx back on"))
	}
	for _, a := range []string{"claude", "codex", "hermes"} {
		checks = append(checks, checkAgent(a, cwd)...)
	}
	checks = append(checks, checkSpool(), checkBreaker(), checkUpdate(time.Now()), checkProcs())
	return checks
}

// ---------------------------------------------------------------- update

// checkUpdate reports this binary's version, whether it updates itself, the last automatic or
// manual check and the last update error.
func checkUpdate(now time.Time) check {
	dir := spool.StateDir()
	st := update.Load(dir)
	detail := "teamx " + version
	if !update.Release(version) {
		return ok("update", detail+": development build, does not update itself")
	}
	exe, err := update.Executable()
	if err == nil {
		detail += " at " + exe
		if werr := update.Writable(exe); werr != nil {
			return warn("update", detail+": "+strings.TrimPrefix(werr.Error(), update.ErrManaged.Error()+": ")+"; teamx does not update itself",
				"update it the way it was installed, or reinstall to your home directory: "+installHint())
		}
	}
	if update.Enabled(client.LoadConfig().AutoUpdate) {
		detail += "; automatic update on (at most every " + update.Interval.String() + ", at once when the server is newer)"
	} else {
		detail += "; automatic update off (TEAMX_AUTOUPDATE=0 or \"autoupdate\": false)"
	}
	if st.Wanted != "" && update.Compare(version, st.Wanted) < 0 {
		what := "the server runs " + st.Wanted + ": updating at once"
		if st.Required {
			what = "требуется обновление: the server needs at least a newer client, " + st.Wanted + " available; updating at once"
		}
		detail += "; " + what + " (retried at most every " + update.Retry.String() + ")"
	}
	if st.CheckedAt.IsZero() {
		return ok("update", detail+"; not checked yet")
	}
	detail += fmt.Sprintf("; last check %s (%s ago)", st.CheckedAt.Local().Format("2006-01-02 15:04"), now.Sub(st.CheckedAt).Round(time.Minute))
	if st.Latest != "" {
		detail += ", latest release " + st.Latest
	}
	if st.Server != "" {
		detail += ", server " + st.Server
	}
	if st.Result != "" {
		detail += ": " + st.Result
	}
	if st.Error != "" {
		return warn("update", detail+"; error: "+st.Error, "see "+update.LogPath(dir)+"; run `teamx update` to retry now")
	}
	return ok("update", detail)
}

// checkProcs reports the MCP servers still running an older teamx than the binary on disk:
// an update does not stop them (the agent's tools keep working), the agent's next session
// starts the new one.
func checkProcs() check {
	var stale []string
	n := 0
	for _, p := range update.Procs(spool.StateDir(), spool.Alive) {
		n++
		if p.Version != version {
			stale = append(stale, fmt.Sprintf("%s pid %d runs %s (since %s)", p.Kind, p.PID, p.Version, p.Started.Local().Format("2006-01-02 15:04")))
		}
	}
	if len(stale) > 0 {
		return warn("processes", strings.Join(stale, "; ")+"; the binary on disk is "+version,
			"restart the agent sessions they belong to to load the new MCP server (it keeps working until then)")
	}
	return ok("processes", fmt.Sprintf("%d MCP server(s) running, all on %s", n, version))
}

// ---------------------------------------------------------------- server

func checkServer(timeout time.Duration) check {
	target := client.LoadConfig().URL
	source := urlSource()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := &client.Client{URL: target, HTTP: &http.Client{}}
	var out struct {
		Version   string `json:"version"`
		MinClient string `json:"min_client"`
	}
	t0 := time.Now()
	err := c.Do(ctx, "GET", "/health", nil, &out)
	ms := time.Since(t0).Milliseconds()
	if err != nil {
		what, hint := diagnose(err, target, timeout)
		fix := hint
		if fix == "" {
			fix = "check the URL (set it with `teamx install --url URL` or TEAMX_URL)"
		}
		return fail("server", fmt.Sprintf("%s (URL from %s): %s", target, source, what), fix)
	}
	detail := fmt.Sprintf("%s (URL from %s): answers, database ok, server %s, %d ms", target, source,
		orUnknown(out.Version), ms)
	if update.Release(version) && update.Release(out.MinClient) && update.Compare(version, out.MinClient) < 0 {
		return fail("server", detail+fmt.Sprintf("; требуется обновление: этот teamx %s ниже минимальной версии клиента сервера %s", version, out.MinClient),
			"teamx updates itself at the next hook unless TEAMX_AUTOUPDATE=0; now: `teamx update`")
	}
	if ms > 1500 {
		return warn("server", detail, "slow answer: a VPN or a distant host adds delay to every hook; hooks give up after a few seconds")
	}
	if out.Version != "" && version != "dev" && out.Version != "dev" && out.Version != version {
		return warn("server", detail+fmt.Sprintf("; this teamx is %s", version),
			"client and server versions differ: update the older one")
	}
	return ok("server", detail)
}

func orUnknown(v string) string {
	if v == "" {
		return "version unknown (older than v0.1.1)"
	}
	return v
}

// ---------------------------------------------------------------- identity, repository

func checkIdentity(cwd string) check {
	a, nameFrom, emailFrom := ident.ActorSources(cwd, "")
	detail := fmt.Sprintf("name %q (%s), e-mail %q (%s), host %q, key %s", a.Name, nameFrom,
		a.Email, emailFrom, a.Host, a.Key())
	switch {
	case a.Key() == "":
		return fail("identity", "no name and no e-mail: teammates cannot tell who you are",
			"teamx whoami --set-name \"Your Name\" --set-email you@example.com (or git config --global user.name/user.email)")
	case a.Email == "":
		return warn("identity", detail, "no e-mail: your key is name@host and differs per machine; set it with `teamx whoami --set-email you@example.com`")
	}
	return ok("identity", detail)
}

func checkRepo(cwd string) check {
	repo, task := ident.Repo(cwd), ident.Task(cwd)
	if !strings.Contains(repo, "/") {
		return warn("repository", fmt.Sprintf("%s: no git remote origin, so the repository is the directory name %q; "+
			"clones in differently named directories will not match", cwd, repo),
			"run in a git checkout with an origin remote (`git remote add origin URL`) or set TEAMX_REPO")
	}
	if task == "" {
		task = "none (the branch name carries no task id)"
	}
	return ok("repository", fmt.Sprintf("%s, task %s", repo, task))
}

// ---------------------------------------------------------------- agents

func checkAgent(agent, cwd string) []check {
	a, err := adapter.Get(agent)
	if err != nil {
		return []check{fail(agent, err.Error(), "")}
	}
	inst := a.Inspect(cwd)
	hooksName, mcpName := agent+" hooks", agent+" MCP"
	if !inst.Used {
		return []check{ok(agent, inst.Home+" not found: "+agent+" is not used on this machine (skipped)")}
	}
	install := fmt.Sprintf("teamx install --agent %s", agent)
	var out []check
	edit := inst.EditEvent
	switch {
	case len(inst.Hooks) == 0:
		detail := "no teamx hooks found"
		if len(inst.Files) > 0 {
			detail += " in " + strings.Join(inst.Files, ", ")
		}
		out = append(out, warn(hooksName, detail, install))
	default:
		var missing []string
		pre := inst.PreEditEvent
		for _, e := range a.NativeEvents() {
			if len(inst.Hooks[e]) == 0 && e != edit && e != pre {
				missing = append(missing, e)
			}
		}
		sort.Strings(missing)
		bin := hookBinary(inst.Hooks, adapter.HookMark(agent))
		switch {
		case bin != "" && !fileExists(bin):
			out = append(out, fail(hooksName, "hooks call "+bin+", which no longer exists",
				"reinstall with the current binary: "+install))
		case len(missing) > 0:
			total := len(a.NativeEvents()) - 1 // the edit hooks are checked on their own lines
			if pre != "" {
				total--
			}
			out = append(out, warn(hooksName, fmt.Sprintf("%d of %d session events wired, missing %s",
				total-len(missing), total, strings.Join(missing, ", ")), install))
		default:
			out = append(out, ok(hooksName, fmt.Sprintf("session events wired (%s), binary %s",
				strings.Join(inst.Files, ", "), bin)))
		}
		// the edit hook came with v0.2: hooks installed by an older teamx lack it
		if len(inst.Hooks[edit]) == 0 {
			out = append(out, warn(agent+" edit hook", edit+" is not wired: overlaps with teammates' edits are "+
				"not reported (the hook came with teamx v0.2; older installs lack it)", "reinstall: "+install))
		} else {
			out = append(out, ok(agent+" edit hook", edit+" wired: edited files are reported, overlaps come back"))
		}
		// the warning before an edit came with v0.3
		if pre != "" {
			if len(inst.Hooks[pre]) == 0 {
				out = append(out, warn(agent+" pre-edit hook", pre+" is not wired: no warning before editing a file a "+
					"teammate's live session changed (the hook came with teamx v0.3)", "reinstall: "+install))
			} else {
				out = append(out, ok(agent+" pre-edit hook", pre+" wired: a warning (never a block) before editing a file "+
					"a teammate's live session changed"))
			}
		}
	}
	if inst.MCP != "" {
		out = append(out, ok(mcpName, "team tools configured in "+inst.MCP))
	} else {
		out = append(out, warn(mcpName, "the teamx MCP server is not configured: the agent has no team_* tools", install))
	}
	return out
}

// checkPrivate shows whether sessions started here are private: they read the team, publish nothing.
func checkPrivate(cwd string) check {
	if why := hook.WhyHere(cwd, ident.Repo(cwd)); why != "" {
		return ok("private mode", "on here ("+why+"): sessions read the team's context but publish nothing, "+
			"and ask, reply and remember are refused")
	}
	return ok("private mode", "off here: sessions publish their goal, progress and decisions to the team "+
		"(teamx private on, TEAMX_PRIVATE=1, private_repos or private_paths turn it on)")
}

// checkQuiet shows whether agents react to teammates.
func checkQuiet() check {
	switch {
	case hook.QuietEnv():
		return ok("quiet mode", "on for every session (TEAMX_QUIET): agents are not woken by teammates and do not answer them")
	case client.LoadConfig().Quiet:
		return ok("quiet mode", "on for every session (quiet in "+client.ConfigPath()+"): agents are not woken by teammates")
	}
	return ok("quiet mode", "off: agents follow the inbox and answer facts from their own work (`teamx quiet on` for one session)")
}

// checkNotify shows whether new questions and answers reach the desktop.
func checkNotify() check {
	if !client.NotifyOn() {
		return ok("desktop notifications", "off (TEAMX_NOTIFY=0 or notify false in "+client.ConfigPath()+")")
	}
	tool := map[string]string{"darwin": "osascript", "windows": "powershell.exe"}[runtime.GOOS]
	if tool == "" {
		tool = "notify-send"
	}
	if _, err := exec.LookPath(tool); err != nil {
		return warn("desktop notifications", "on, but "+tool+" is not on PATH: new questions show only in the agent session",
			"install "+tool+" (Linux: libnotify) or set TEAMX_NOTIFY=0")
	}
	return ok("desktop notifications", "on: a new question or answer shows once through "+tool)
}

// hookBinary is the executable named by the first teamx hook command.
func hookBinary(byEvent map[string][]string, mark string) string {
	events := make([]string, 0, len(byEvent))
	for e := range byEvent {
		events = append(events, e)
	}
	sort.Strings(events)
	for _, e := range events {
		cmd := byEvent[e][0]
		i := strings.Index(cmd, mark)
		if i < 0 {
			continue
		}
		return strings.Trim(strings.TrimSpace(cmd[:i]), `'"`)
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// ---------------------------------------------------------------- spool, breaker

func spoolCount(dir string) (n int, oldest time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, time.Time{}
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || strings.HasSuffix(name, ".tmp") || name == ".server-down" {
			continue
		}
		if !strings.HasSuffix(name, ".json") && !strings.Contains(name, ".sending-") {
			continue
		}
		n++
		if info, err := e.Info(); err == nil && (oldest.IsZero() || info.ModTime().Before(oldest)) {
			oldest = info.ModTime()
		}
	}
	return n, oldest
}

func checkSpool() check {
	dir := spool.Dir()
	n, oldest := spoolCount(dir)
	if n == 0 {
		return ok("spool", "no events waiting ("+dir+")")
	}
	detail := fmt.Sprintf("%d %s waiting in %s, oldest %s", n, plural(n, "event", "events"), dir, ago(time.Since(oldest)))
	return warn("spool", detail, "deliver them with `teamx spool flush` (needs the server); events older than 7 days are dropped")
}

func checkBreaker() check {
	url, left := hook.DownStatus()
	if left <= 0 {
		return ok("circuit breaker", "not tripped: hooks try the server on every event")
	}
	return warn("circuit breaker", fmt.Sprintf("hooks skip %s for another %ds after it failed to answer", url, int(left.Seconds())),
		"fix the server first (see the server line), then it clears itself; to clear now remove "+filepath.Join(spool.Dir(), ".server-down"))
}
