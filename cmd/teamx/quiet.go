package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
)

const quietUsage = "usage: teamx quiet on|off|status [--session ID | --global]"

// quietCmd turns quiet mode on or off for one agent session or for all of them, or shows it.
//
// In quiet mode a session is not woken by teammates: no hint to follow the inbox, its follow
// command stops, and the agent does not answer questions on its own. Questions still wait in
// the inbox and show in the teamx block. Warnings before an edit stay: they are about the
// session's own work, not a reaction to teammates.
//
// Without --session the session is the latest one the hooks saw in this directory (or above
// it), else the latest one at all; the command names the session it chose.
func quietCmd(args []string, stdout, stderr io.Writer, cwd string) error {
	fs := newFlags("quiet", stderr)
	session := fs.String("session", "", "the agent session (default: the latest one seen here)")
	global := fs.Bool("global", false, "every session: the client config's quiet setting")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || (*global && *session != "") {
		return errors.New(quietUsage)
	}
	verb := rest[0]
	switch verb {
	case "on", "off", "status":
	default:
		return errors.New(quietUsage)
	}
	if *global {
		if verb == "status" {
			printQuietGlobal(stdout)
			return nil
		}
		p, err := client.SetQuietConfig(verb == "on")
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Quiet mode %s for every session (%s).\n", verb, p)
		if verb == "off" && hook.QuietEnv() {
			fmt.Fprintln(stdout, "TEAMX_QUIET is still set in this environment: sessions started with it stay quiet.")
		}
		return nil
	}
	id, how := *session, "given"
	if id == "" {
		s, ok := hook.GuessSession(cwd)
		if !ok {
			if verb == "status" {
				printQuietGlobal(stdout)
				return nil
			}
			return errors.New("no agent session seen yet: pass --session ID (teamx names it in its hint at session start) or use --global")
		}
		id, how = s.Session, fmt.Sprintf("latest %s session seen in %s at %s", s.Agent, s.Cwd, s.Seen.Local().Format("15:04"))
	}
	switch verb {
	case "on", "off":
		if err := hook.SetQuiet(id, verb == "on"); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Quiet mode %s for session %s (%s).\n", verb, id, how)
		if verb == "on" {
			fmt.Fprintln(stdout, "Its inbox follow command stops at its next check; questions wait in the inbox (teamx inbox).")
		} else if hook.QuietGlobal() {
			fmt.Fprintln(stdout, "Quiet mode is still on for every session (TEAMX_QUIET or the config's quiet): see `teamx quiet status --global`.")
		}
	default:
		state := "off"
		if hook.QuietSession(id) {
			state = "on"
		}
		fmt.Fprintf(stdout, "Session %s (%s): quiet mode %s.\n", id, how, state)
		printQuietGlobal(stdout)
	}
	return nil
}

func printQuietGlobal(w io.Writer) {
	switch {
	case hook.QuietEnv():
		fmt.Fprintln(w, "Every session: quiet mode on (TEAMX_QUIET is set).")
	case client.LoadConfig().Quiet:
		fmt.Fprintf(w, "Every session: quiet mode on (quiet in %s).\n", client.ConfigPath())
	default:
		fmt.Fprintln(w, "Every session: quiet mode off.")
	}
}
