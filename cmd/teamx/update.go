package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/spool"
	"github.com/enyonee/teamx/internal/update"
)

// releaseSource is where `teamx update` reads releases; tests replace it.
var releaseSource = update.NewSource

// rewireNew runs the freshly installed binary's `update --rewire-from <format>`: the new binary
// knows its own hook format and how to write it. Tests replace it.
var rewireNew = func(exe string, from int, out io.Writer) error {
	cmd := exec.Command(exe, "update", "--rewire-from", strconv.Itoa(from))
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

// updateCmd runs `teamx update [--check|--force]`, the detached automatic `update --auto` the
// SessionStart hook starts, and the new binary's `update --rewire-from N`.
func updateCmd(args []string, stdout, stderr io.Writer) int {
	fs := newFlags("update", stderr)
	check := fs.Bool("check", false, "only report the versions and whether an update is available")
	force := fs.Bool("force", false, "reinstall the latest release (never past the server's version) even when it is this version: repairs a broken installation")
	auto := fs.Bool("auto", false, "the automatic update the SessionStart hook starts (logs to the state directory)")
	from := fs.Int("rewire-from", -1, "internal: re-run install for wired agents when the hook format differs from this")
	// a download that stops receiving bytes gives up after update.IdleTimeout; this bounds the
	// whole run, so a slow connection still finishes
	timeout := fs.Duration("timeout", 10*time.Minute, "give up after this long in all (a download without data for "+update.IdleTimeout.String()+" gives up sooner)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *force && (*check || *auto) {
		fmt.Fprintln(stderr, "teamx update: --force goes with neither --check nor --auto")
		return 2
	}
	if *from >= 0 {
		if err := rewireAgents(*from, stdout); err != nil {
			fmt.Fprintln(stderr, "teamx update:", err)
			return 1
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if *auto {
		autoUpdateRun(ctx)
		return 0
	}
	if !*check {
		release, ok := update.Lock(spool.StateDir(), spool.Alive)
		if !ok {
			fmt.Fprintln(stderr, "teamx update: another update is running (see "+update.LogPath(spool.StateDir())+")")
			return 1
		}
		defer release()
	}
	if err := runUpdate(ctx, stdout, false, *check, *force); err != nil {
		fmt.Fprintln(stderr, "teamx update:", err)
		return 1
	}
	return 0
}

// autoUpdateRun is the detached automatic update: off when turned off, one at a time, its
// output in the log of the state directory.
func autoUpdateRun(ctx context.Context) {
	if !update.Enabled(client.LoadConfig().AutoUpdate) {
		return
	}
	dir := spool.StateDir()
	release, ok := update.Lock(dir, spool.Alive)
	if !ok {
		return
	}
	defer release()
	logf, err := update.OpenLog(dir)
	if err != nil {
		return
	}
	defer logf.Close()
	fmt.Fprintf(logf, "--- %s automatic update check, teamx %s\n", time.Now().Format(time.RFC3339), version)
	if err := runUpdate(ctx, logf, true, false, false); err != nil {
		fmt.Fprintln(logf, "error:", err)
	}
}

// serverVersion is the version the configured server reports on GET /health.
func serverVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c := &client.Client{URL: client.LoadConfig().URL, HTTP: &http.Client{}}
	var out struct {
		Version string `json:"version"`
	}
	if err := c.Do(ctx, "GET", "/health", nil, &out); err != nil {
		return "", fmt.Errorf("server %s: %w", c.URL, err)
	}
	return out.Version, nil
}

// runUpdate checks the versions and, unless check, replaces the binary with the target release
// and re-wires the agents when the hook format changed. auto needs the server's version (never
// past it); a manual update without a reachable server takes the latest release. force
// reinstalls the target even when it is the current version.
func runUpdate(ctx context.Context, out io.Writer, auto, check, force bool) error {
	dir := spool.StateDir()
	st := update.Load(dir)
	now := time.Now()
	if !auto || st.CheckedAt.IsZero() {
		st.CheckedAt = now // a manual check restarts the automatic interval
	}
	st.Current, st.Latest, st.Server = version, "", ""
	finish := func(result string, err error) error {
		st.FinishedAt, st.Result, st.Error = time.Now(), result, ""
		if err != nil {
			st.Error = err.Error()
		}
		_ = update.Save(dir, st)
		if result != "" {
			fmt.Fprintln(out, result)
		}
		return err
	}
	exe, err := update.Executable()
	if err != nil {
		return finish("", err)
	}
	update.CleanOld(exe)
	if !update.Release(version) {
		return finish("", fmt.Errorf("this is a development build (%s): it does not update itself", version))
	}
	sv, serr := serverVersion(ctx)
	latest, err := releaseSource().Latest(ctx)
	if err != nil {
		return finish("", err)
	}
	st.Latest, st.Server = latest, sv
	server := sv
	switch {
	case serr != nil:
		server = "unreachable (" + serr.Error() + ")"
	case sv == "":
		server = "version unknown"
	}
	fmt.Fprintf(out, "teamx %s at %s; latest release %s; server %s\n", version, exe, latest, server)
	target := update.Target(version, latest, sv, auto)
	if force {
		target = update.ForceTarget(version, latest, sv)
		if target == "" {
			return finish("", fmt.Errorf("--force does not go back: %s is newer than the release to install (latest %s, server %s)", version, latest, server))
		}
	}
	if target == "" {
		switch {
		case update.Compare(version, latest) >= 0:
			return finish("up to date", nil)
		case auto && !update.Release(sv):
			return finish("not updating: the server's version is unknown, and teamx never runs ahead of its server", nil)
		default:
			return finish(fmt.Sprintf("up to date with the server (%s); %s waits until the server runs it", sv, latest), nil)
		}
	}
	if !auto && !update.Release(sv) {
		fmt.Fprintf(out, "note: the server's version is unknown; updating to the latest release %s\n", target)
	}
	if check {
		return finish("update available: "+target+" (run `teamx update`)", nil)
	}
	if err := update.Writable(exe); err != nil {
		return finish("", fmt.Errorf("%w; update it the way it was installed, or reinstall: %s", err, installHint()))
	}
	data, err := releaseSource().Download(ctx, target, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return finish("", err)
	}
	fmt.Fprintf(out, "sha256 ok: %s\n", update.ArchiveName(target, runtime.GOOS, runtime.GOARCH))
	if err := update.Replace(exe, data, target, runtime.GOOS); err != nil {
		return finish("", err)
	}
	result := fmt.Sprintf("updated %s -> %s", version, target)
	if target == version {
		result = "reinstalled " + target
	}
	if err := rewireNew(exe, adapter.HooksFormat, out); err != nil {
		return finish(result, fmt.Errorf("updated, but re-wiring the agents failed (%w): run `teamx install --agent <agent>`", err))
	}
	return finish(result, nil)
}

// installHint is the installer command for this system.
func installHint() string {
	if runtime.GOOS == "windows" {
		return "irm https://raw.githubusercontent.com/" + update.Repo + "/main/install.ps1 | iex"
	}
	return "curl -fsSL https://raw.githubusercontent.com/" + update.Repo + "/main/install.sh | TEAMX_URL=" +
		client.LoadConfig().URL + " sh"
}

// rewireAgents runs in the new binary after an update: when its hook format differs from the
// old binary's (from), it re-runs install for every agent whose user configuration has teamx
// hooks or the MCP server (install keeps a backup of each file it changes); otherwise it leaves
// the configurations alone.
func rewireAgents(from int, out io.Writer) error {
	if from == adapter.HooksFormat {
		fmt.Fprintf(out, "hook format %d unchanged: agent configurations left as they are\n", from)
		return nil
	}
	exe, err := update.Executable()
	if err != nil {
		return err
	}
	// a directory that does not exist: only the user-level wiring is read
	none := filepath.Join(spool.StateDir(), "no-project-"+strconv.Itoa(os.Getpid()))
	var errs []error
	for _, name := range adapter.Names() {
		a, err := adapter.Get(name)
		if err != nil {
			continue
		}
		// only agents wired at user level: a project's wiring stays the project's
		if !a.Inspect(none).UserWired {
			continue
		}
		changes, err := installAgent(a, adapter.InstallOptions{Scope: "user", Binary: exe})
		fmt.Fprint(out, installSummary("install", name, "user", false, changes, err))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// installAgent is adapter.Install; tests replace it.
var installAgent = func(a adapter.Adapter, opts adapter.InstallOptions) ([]string, error) {
	return a.Install(opts)
}
