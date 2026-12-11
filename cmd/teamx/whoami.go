package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/ident"
)

const whoamiUsage = "usage: teamx whoami [--set-name NAME] [--set-email EMAIL]"

// whoamiCmd shows who you are to the team and where each part comes from; --set-name and
// --set-email write user_name / user_email into the client config (an empty value removes
// it). TEAMX_USER_NAME / TEAMX_USER_EMAIL still override the config, git comes last.
func whoamiCmd(args []string, stdout, stderr io.Writer, cwd string) error {
	fs := newFlags("whoami", stderr)
	name := fs.String("set-name", "", "your name for the team (user_name in the config)")
	email := fs.String("set-email", "", "your e-mail for the team (user_email in the config)")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New(whoamiUsage)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, x := range []struct{ flag, key, val string }{{"set-name", "user_name", *name}, {"set-email", "user_email", *email}} {
		if !set[x.flag] {
			continue
		}
		v := strings.TrimSpace(x.val)
		if x.key == "user_email" {
			v = strings.ToLower(v)
			if v != "" && !strings.Contains(v, "@") {
				return fmt.Errorf("--set-email %q: not an e-mail address", x.val)
			}
		}
		p, err := client.SetConfigKey(x.key, v)
		if err != nil {
			return err
		}
		if v == "" {
			fmt.Fprintf(stdout, "Removed %s from %s.\n", x.key, p)
		} else {
			fmt.Fprintf(stdout, "Set %s to %q in %s.\n", x.key, v, p)
		}
	}
	a, nameFrom, emailFrom := ident.ActorSources(cwd, "")
	fmt.Fprintf(stdout, "name:   %s (%s)\ne-mail: %s (%s)\nhost:   %s\nkey:    %s\n", orNone(a.Name), nameFrom,
		orNone(a.Email), emailFrom, a.Host, orNone(a.Key()))
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
