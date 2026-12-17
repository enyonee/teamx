package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/privacy"
)

const privateUsage = "usage: teamx private on|off|status [--session ID | --global]"

// privateCmd turns private mode on or off for one agent session or for all of them, or shows
// it. A private session reads the team's context and shares nothing, as with TEAMX_PRIVATE=1,
// which an app such as Claude Desktop cannot set. Without --session the session is the only
// one the hooks saw in this directory (or above it); with several the command refuses and
// lists them, since marking the wrong one would publish what the operator meant to keep.
func privateCmd(args []string, stdout, stderr io.Writer, cwd string) error {
	fs := newFlags("private", stderr)
	session := fs.String("session", "", "the agent session (default: the only one seen here)")
	global := fs.Bool("global", false, "every session: the client config's private setting")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || (*global && *session != "") {
		return errors.New(privateUsage)
	}
	verb := rest[0]
	switch verb {
	case "on", "off", "status":
	default:
		return errors.New(privateUsage)
	}
	if *global {
		if verb == "status" {
			printPrivateHere(stdout, cwd)
			return nil
		}
		var v any
		if verb == "on" {
			v = true
		}
		p, err := client.SetConfigKey("private", v)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Private mode %s for every session (%s).\n", verb, p)
		return nil
	}
	id, how := *session, "given"
	if id == "" {
		here := hook.SessionsHere(cwd)
		if verb == "status" && len(here) != 1 {
			for _, s := range here {
				state := "off"
				if privacy.SessionOn(s.Session) {
					state = "on"
				}
				fmt.Fprintf(stdout, "Session %s (%s, %s, last seen %s): private mode %s.\n",
					s.Session, s.Agent, s.Cwd, s.Seen.Local().Format("15:04"), state)
			}
			printPrivateHere(stdout, cwd)
			return nil
		}
		// several sessions may work in one directory and the list is updated at most once a
		// minute, so the latest one seen is no proof of whose command this is: a guess could
		// make a neighbour private (or public) instead
		switch len(here) {
		case 0:
			return errors.New("no agent session seen in this directory: pass --session ID (the teamx block at " +
				"session start names the exact command) or use --global")
		case 1:
			s := here[0]
			id, how = s.Session, fmt.Sprintf("the only %s session seen in %s, at %s", s.Agent, s.Cwd, s.Seen.Local().Format("15:04"))
		default:
			var b strings.Builder
			for _, s := range here {
				fmt.Fprintf(&b, "\n  %s  %s, %s, last seen %s", s.Session, s.Agent, s.Cwd, s.Seen.Local().Format("15:04"))
			}
			return fmt.Errorf("%d agent sessions were seen in this directory, so which one is yours is unknown; "+
				"nothing changed. Pass --session ID (the teamx block at session start names the exact command):%s",
				len(here), b.String())
		}
	}
	switch verb {
	case "on", "off":
		agent, dir := "", cwd
		if s, ok := hook.SessionSeen(id); ok && s.Cwd != "" {
			agent, dir = s.Agent, s.Cwd
		}
		// the server knows the session only when it was not private until now
		shared := verb == "on" && !hook.Disabled() && privacy.WhySession(dir, ident.Repo(dir), id) == ""
		if err := privacy.SetSession(id, verb == "on"); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Private mode %s for session %s (%s).\n", verb, id, how)
		if verb == "on" {
			fmt.Fprintln(stdout, "From its next hook on it shares nothing with the team; reading the team's context still works.")
			fmt.Fprintln(stdout, "Teammates' questions go to another session; its inbox follow command stops at its next check.")
			if shared {
				if err := hook.CloseShared(client.New(), id, agent, dir); err != nil {
					fmt.Fprintf(stdout, "The server could not be told (%v): until it closes the idle session, a teammate's question may wait for it, shown nowhere but in `teamx inbox`.\n", err)
				}
			}
		} else if why := privacy.Why(cwd, ident.Repo(cwd)); why != "" {
			fmt.Fprintf(stdout, "It stays private here: %s.\n", why)
		}
	default:
		state := "off"
		if privacy.SessionOn(id) {
			state = "on"
		}
		fmt.Fprintf(stdout, "Session %s (%s): private mode %s.\n", id, how, state)
		printPrivateHere(stdout, cwd)
	}
	return nil
}

func printPrivateHere(w io.Writer, cwd string) {
	if why := privacy.Why(cwd, ident.Repo(cwd)); why != "" {
		fmt.Fprintf(w, "Every session here: private (%s).\n", why)
		return
	}
	fmt.Fprintln(w, "Every session here: not private.")
}
