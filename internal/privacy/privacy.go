// Package privacy decides whether a session is private: it may read the team's context but
// publishes nothing about itself. Decided on the client; the server knows nothing about it.
//
// A session is private when TEAMX_PRIVATE is 1/true/yes/on or "private": true is in the client
// config (teamx private on --global), or `teamx private on` marked the session (WhySession),
// or its repository matches an entry of private_repos, or its working directory lies under an
// entry of private_paths (client config file). By default nothing is private.
package privacy

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/enyonee/teamx/internal/client"
)

// Why is the reason a session is private, or "" when it is not.
func Why(cwd, repo string) string {
	return why(cwd, repo, client.LoadConfig())
}

// Is reports whether the session is private.
func Is(cwd, repo string) bool { return Why(cwd, repo) != "" }

func why(cwd, repo string, cfg client.Config) string {
	switch strings.ToLower(os.Getenv("TEAMX_PRIVATE")) {
	case "1", "true", "yes", "on":
		return "TEAMX_PRIVATE is set"
	}
	if cfg.Private {
		return "private in " + client.ConfigPath()
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	for _, pat := range cfg.PrivateRepos {
		if pat = strings.ToLower(strings.TrimSpace(pat)); pat != "" && globMatch(pat, repo) {
			return "repository " + repo + " matches private_repos entry " + pat
		}
	}
	if cwd != "" {
		for _, pat := range cfg.PrivatePaths {
			if pathMatch(pat, cwd) {
				return "directory " + cwd + " matches private_paths entry " + pat
			}
		}
	}
	return ""
}

// globMatch: `*` matches any run of characters (slashes included), `?` one character.
func globMatch(pat, s string) bool {
	var b strings.Builder
	b.WriteString("^")
	for _, r := range pat {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return err == nil && re.MatchString(s)
}

// goos is the system whose path rules apply; tests replace it.
var goos = runtime.GOOS

func expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || (goos == "windows" && strings.HasPrefix(p, `~\`)) {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	return filepath.Clean(p)
}

// norm makes a path comparable with "/" separators. On Windows a path may come as C:\x or C:/x
// (git prints the latter) and in any letter case (NTFS ignores it), so separators are unified
// and the case is folded.
func norm(p string) string {
	if goos == "windows" {
		p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	}
	return path.Clean(p)
}

// pathMatch: pat is a directory (glob allowed) and cwd is it or lies below it; with a leading
// `=` only the directory itself matches. Symlinks are resolved on both sides when possible.
func pathMatch(pat, cwd string) bool {
	pat = strings.TrimSpace(pat)
	exact := strings.HasPrefix(pat, "=")
	pat = strings.TrimSpace(strings.TrimPrefix(pat, "="))
	if pat == "" {
		return false
	}
	pat = expand(pat)
	cwds := []string{norm(cwd)}
	if r, err := filepath.EvalSymlinks(cwd); err == nil && norm(r) != cwds[0] {
		cwds = append(cwds, norm(r))
	}
	pats := []string{norm(pat)}
	if !strings.ContainsAny(pat, "*?") {
		if r, err := filepath.EvalSymlinks(pat); err == nil && norm(r) != pats[0] {
			pats = append(pats, norm(r))
		}
	}
	for _, c := range cwds {
		for _, p := range pats {
			if globMatch(p, c) {
				return true
			}
			if exact {
				continue
			}
			for prev, d := c, path.Dir(c); d != prev && d != "/" && d != "."; prev, d = d, path.Dir(d) {
				if globMatch(p, d) {
					return true
				}
			}
		}
	}
	return false
}
