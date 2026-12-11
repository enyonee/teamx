// Package ident derives who is working (git identity + host) and where (repository, task)
// from the local machine, without asking the user anything.
package ident

import (
	"context"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
)

func git(cwd string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Actor returns the person behind this machine: TEAMX_USER_NAME / TEAMX_USER_EMAIL override
// user_name / user_email of the client config, which override `git config user.name` /
// `user.email`; the host is the hostname (TEAMX_HOST overrides).
func Actor(cwd, agent string) api.Actor {
	a, _, _ := ActorSources(cwd, agent)
	return a
}

// ActorSources is Actor with where the name and the e-mail came from.
func ActorSources(cwd, agent string) (a api.Actor, nameFrom, emailFrom string) {
	cfg := client.LoadConfig()
	pick := func(env, conf, cfgKey, gitKey string) (string, string) {
		if v := os.Getenv(env); v != "" {
			return v, env
		}
		if strings.TrimSpace(conf) != "" {
			return strings.TrimSpace(conf), cfgKey + " in " + client.ConfigPath()
		}
		if v := git(cwd, "config", gitKey); v != "" {
			return v, "git " + gitKey
		}
		return "", "unset"
	}
	name, nameFrom := pick("TEAMX_USER_NAME", cfg.UserName, "user_name", "user.name")
	email, emailFrom := pick("TEAMX_USER_EMAIL", cfg.UserEmail, "user_email", "user.email")
	host := os.Getenv("TEAMX_HOST")
	if host == "" {
		host, _ = os.Hostname()
	}
	if name == "" && email == "" {
		name, nameFrom = os.Getenv("USER"), "USER"
		if name == "" {
			name, nameFrom = os.Getenv("USERNAME"), "USERNAME" // Windows
		}
	}
	return api.Actor{Name: name, Email: email, Host: host, Agent: agent}, nameFrom, emailFrom
}

// Repo identifies the repository across clones: TEAMX_REPO, else the normalised origin URL,
// else the name of the top-level directory.
func Repo(cwd string) string {
	if r := os.Getenv("TEAMX_REPO"); r != "" {
		return r
	}
	if u := git(cwd, "config", "--get", "remote.origin.url"); u != "" {
		if n := NormalizeRemote(u); n != "" {
			return n
		}
	}
	top := TopLevel(cwd)
	if top == "" {
		top, _ = filepath.Abs(cwd)
	}
	return filepath.Base(top)
}

// TopLevel is the root directory of the git work tree containing dir ("" outside one).
// Git prints it with "/" on Windows too; it is returned in the system's form.
func TopLevel(dir string) string {
	if t := git(dir, "rev-parse", "--show-toplevel"); t != "" {
		return filepath.Clean(t)
	}
	return ""
}

// Task is TEAMX_TASK, else the current git branch (the short commit id when detached).
func Task(cwd string) string {
	if t := os.Getenv("TEAMX_TASK"); t != "" {
		return t
	}
	if b := git(cwd, "symbolic-ref", "--short", "-q", "HEAD"); b != "" {
		return b
	}
	return git(cwd, "rev-parse", "--short", "HEAD")
}

var scpLike = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// windowsDrive is a local Windows path such as C:\src\repo or C:/src/repo.git (not host:path).
var windowsDrive = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// NormalizeRemote turns any form of a git remote URL into "host/path" without credentials,
// port, scheme or ".git", lower-cased, so every clone of a repository maps to one id:
//
//	git@github.com:Org/Repo.git, https://user:pw@github.com/org/repo, ssh://git@github.com:22/org/repo.git
//	→ github.com/org/repo
func NormalizeRemote(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	var host, path string
	if i := strings.Index(u, "://"); i >= 0 {
		rest := u[i+3:]
		scheme := strings.ToLower(u[:i])
		if scheme == "file" {
			return localName(rest)
		}
		if j := strings.Index(rest, "/"); j >= 0 {
			host, path = rest[:j], rest[j+1:]
		} else {
			host = rest
		}
		if k := strings.LastIndex(host, "@"); k >= 0 {
			host = host[k+1:]
		}
		if k := strings.Index(host, ":"); k >= 0 {
			host = host[:k]
		}
	} else if m := scpLike.FindStringSubmatch(u); m != nil && !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, ".") &&
		!windowsDrive.MatchString(u) {
		host, path = m[1], m[2]
	} else {
		return localName(u)
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	if host == "" {
		return strings.ToLower(path)
	}
	if path == "" {
		return strings.ToLower(host)
	}
	return strings.ToLower(host + "/" + path)
}

// localName is the directory name of a local remote; "\\" separates too (Windows paths).
func localName(p string) string {
	p = strings.TrimSuffix(strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/"), ".git")
	return strings.ToLower(path.Base(p))
}
