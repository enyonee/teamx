// Package update lets teamx replace its own binary with a newer release: it reads the latest
// release of GitHub (the source install.sh uses), downloads the archive of this system, checks
// its sha256 against checksums.txt and swaps the binary atomically. It also keeps the small
// state of the automatic check that the SessionStart hook starts at most every Interval.
//
// The package imports only the standard library: the hook reads its state on every session
// start.
package update

import (
	"strconv"
	"strings"
)

// semver is a parsed release version vMAJOR.MINOR.PATCH[-pre].
type semver struct {
	n   [3]int
	pre string
}

// parse reads a release version ("v0.3.1", "v1.0.0-rc.1"); false for "dev", pseudo-versions
// with build metadata and anything else.
func parse(v string) (semver, bool) {
	var s semver
	if !strings.HasPrefix(v, "v") || strings.Contains(v, "+") {
		return s, false
	}
	v = v[1:]
	if i := strings.IndexByte(v, '-'); i >= 0 {
		v, s.pre = v[:i], v[i+1:]
		if s.pre == "" {
			return s, false
		}
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return s, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" || (len(p) > 1 && p[0] == '0') {
			return s, false
		}
		s.n[i] = n
	}
	return s, true
}

// Release reports whether v is a release version teamx can compare ("dev" and module
// pseudo-versions are not: such a build never updates itself).
func Release(v string) bool {
	s, ok := parse(v)
	// a Go pseudo-version (v0.0.0-20261211...-abcdef) is a development build too
	return ok && !(s.pre != "" && strings.Count(s.pre, "-") >= 1 && len(s.pre) > 20)
}

// Compare compares two release versions: -1 when a is older than b, 0 when equal, 1 when newer.
// A version that is not a release sorts before every release.
func Compare(a, b string) int {
	x, okx := parse(a)
	y, oky := parse(b)
	switch {
	case !okx && !oky:
		return 0
	case !okx:
		return -1
	case !oky:
		return 1
	}
	for i := range 3 {
		if x.n[i] != y.n[i] {
			if x.n[i] < y.n[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case x.pre == y.pre:
		return 0
	case x.pre == "": // a release is newer than its pre-releases
		return 1
	case y.pre == "":
		return -1
	}
	return comparePre(x.pre, y.pre)
}

// comparePre orders pre-release tags as semver does: dot-separated parts left to right,
// numeric parts as numbers (rc.10 after rc.9) and before alphanumeric ones, and a tag that is a
// prefix of another before it.
func comparePre(a, b string) int {
	xs, ys := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(xs) && i < len(ys); i++ {
		x, y := xs[i], ys[i]
		if x == y {
			continue
		}
		nx, errx := strconv.ParseUint(x, 10, 64)
		ny, erry := strconv.ParseUint(y, 10, 64)
		switch {
		case errx == nil && erry == nil:
			if nx < ny {
				return -1
			}
			return 1
		case errx == nil:
			return -1
		case erry == nil:
			return 1
		case x < y:
			return -1
		}
		return 1
	}
	switch {
	case len(xs) < len(ys):
		return -1
	case len(xs) > len(ys):
		return 1
	}
	return 0
}

// Target is the version to update to: the latest release, but never past the server's version
// (a client ahead of its server may send what the server does not understand). "" when the
// current version is already the target or newer. With requireServer the server's version must
// be a known release; otherwise an unknown server version leaves the latest release as target.
func Target(current, latest, server string, requireServer bool) string {
	if !Release(current) || !Release(latest) {
		return ""
	}
	t := latest
	switch {
	case Release(server):
		if Compare(server, t) < 0 {
			t = server
		}
	case requireServer:
		return ""
	}
	if Compare(t, current) <= 0 {
		return ""
	}
	return t
}

// ForceTarget is the version `teamx update --force` installs: the latest release, never past
// the server's version (an unknown server version leaves the latest release), even when it is
// the current version. "" when that would go back from the current version or a version is
// not a release.
func ForceTarget(current, latest, server string) string {
	if !Release(current) || !Release(latest) {
		return ""
	}
	t := latest
	if Release(server) && Compare(server, t) < 0 {
		t = server
	}
	if Compare(t, current) < 0 {
		return ""
	}
	return t
}
