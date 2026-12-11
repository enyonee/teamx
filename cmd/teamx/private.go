package main

import (
	"errors"
	"fmt"
	"io"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/privacy"
)

const privateUsage = "usage: teamx private on|off|status [--session ID | --global]"

// privateCmd turns private mode on or off for one agent session or for all of them, or shows
// it. A private session reads the team's context and shares nothing, as with TEAMX_PRIVATE=1,
// which an app such as Claude Desktop cannot set. Without --session the session is the one
// `teamx quiet` would choose: the latest one the hooks saw in this directory (or above it),
// else the latest one at all; the command names it.
func privateCmd(args []string, stdout, stderr io.Writer, cwd string) error {
	fs := newFlags("private", stderr)
	session := fs.String("session", "", "the agent session (default: the latest one seen here)")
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
		s, ok := hook.GuessSession(cwd)
		if !ok {
			if verb == "status" {
				printPrivateHere(stdout, cwd)
				return nil
			}
			return errors.New("no agent session seen yet: pass --session ID (teamx names it in its hint at session start) or use --global")
		}
		id, how = s.Session, fmt.Sprintf("latest %s session seen in %s at %s", s.Agent, s.Cwd, s.Seen.Local().Format("15:04"))
	}
	switch verb {
	case "on", "off":
		if err := privacy.SetSession(id, verb == "on"); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Private mode %s for session %s (%s).\n", verb, id, how)
		if verb == "on" {
			fmt.Fprintln(stdout, "From its next hook on it shares nothing with the team; reading the team's context still works.")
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
