package update_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/update"
)

func TestCompareAndTarget(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.3.0", "v0.3.1", -1}, {"v0.3.10", "v0.3.9", 1}, {"v1.0.0", "v1.0.0", 0},
		{"v1.0.0-rc.1", "v1.0.0", -1}, {"dev", "v0.1.0", -1}, {"v0.1.0", "dev", 1},
		{"v1.0.0-rc.10", "v1.0.0-rc.9", 1}, {"v1.0.0-rc.9", "v1.0.0-rc.10", -1}, {"v1.0.0-rc.2", "v1.0.0-rc.2", 0},
		{"v1.0.0-rc.1", "v1.0.0-rc.1.1", -1}, {"v1.0.0-1", "v1.0.0-alpha", -1}, {"v1.0.0-beta", "v1.0.0-alpha", 1},
	} {
		if got := update.Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	for _, v := range []string{"dev", "", "0.3.1", "v0.3", "v0.3.01", "v0.0.0-20261211123456-abcdef123456", "v1.0.0+meta"} {
		if update.Release(v) {
			t.Errorf("Release(%q) = true", v)
		}
	}
	for _, c := range []struct {
		cur, latest, server string
		require             bool
		want                string
	}{
		{"v0.3.0", "v0.3.2", "v0.3.2", true, "v0.3.2"},
		{"v0.3.0", "v0.3.2", "v0.3.1", true, "v0.3.1"}, // never past the server
		{"v0.3.1", "v0.3.2", "v0.3.1", true, ""},       // already at the server's version
		{"v0.3.1", "v0.3.2", "v0.3.0", true, ""},       // server older: no downgrade
		{"v0.3.0", "v0.3.2", "", true, ""},             // automatic: server unknown, no update
		{"v0.3.0", "v0.3.2", "dev", true, ""},
		{"v0.3.0", "v0.3.2", "", false, "v0.3.2"}, // manual: latest
		{"dev", "v0.3.2", "v0.3.2", false, ""},    // development builds never update
		{"v0.3.2", "v0.3.2", "v0.3.2", true, ""},
	} {
		if got := update.Target(c.cur, c.latest, c.server, c.require); got != c.want {
			t.Errorf("Target(%s, %s, %s, %v) = %q, want %q", c.cur, c.latest, c.server, c.require, got, c.want)
		}
	}
}

// releases serves a fake GitHub releases page: /latest redirects to the tag, /download/<tag>/
// serves the archives and checksums.txt of every tag.
type releases struct {
	latest    string
	files     map[string][]byte // "<tag>/<file>"
	downloads atomic.Int64
}

func (rs *releases) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/releases/latest":
			http.Redirect(w, r, "/releases/tag/"+rs.latest, http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/releases/tag/"):
			_, _ = w.Write([]byte("release page"))
		case strings.HasPrefix(r.URL.Path, "/releases/download/"):
			b, ok := rs.files[strings.TrimPrefix(r.URL.Path, "/releases/download/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			rs.downloads.Add(1)
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// add publishes tag with an archive per system holding bin as the teamx binary.
func (rs *releases) add(tag string, bin []byte) {
	if rs.files == nil {
		rs.files = map[string][]byte{}
	}
	var sums strings.Builder
	for _, sys := range [][2]string{{runtime.GOOS, runtime.GOARCH}, {"windows", "amd64"}, {"linux", "arm64"}} {
		name := update.ArchiveName(tag, sys[0], sys[1])
		var a []byte
		if sys[0] == "windows" {
			a = zipOf(update.BinaryName("windows"), bin)
		} else {
			a = tarGzOf(update.BinaryName(sys[0]), bin)
		}
		rs.files[tag+"/"+name] = a
		sum := sha256.Sum256(a)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	rs.files[tag+"/checksums.txt"] = []byte(sums.String())
}

func tarGzOf(name string, data []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		n string
		b []byte
	}{{"LICENSE", []byte("MIT")}, {name, data}} {
		_ = tw.WriteHeader(&tar.Header{Name: f.n, Mode: 0o755, Size: int64(len(f.b)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(f.b)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipOf(name string, data []byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(name)
	_, _ = w.Write(data)
	zw.Close()
	return buf.Bytes()
}

func TestLatestAndDownloadVerify(t *testing.T) {
	rs := &releases{latest: "v0.3.2"}
	rs.add("v0.3.2", []byte("new binary"))
	src := update.Source{Base: rs.server(t).URL + "/releases", HTTP: &http.Client{}}
	ctx := context.Background()
	tag, err := src.Latest(ctx)
	if err != nil || tag != "v0.3.2" {
		t.Fatalf("Latest = %q, %v", tag, err)
	}
	for _, sys := range [][2]string{{runtime.GOOS, runtime.GOARCH}, {"windows", "amd64"}} {
		b, err := src.Download(ctx, "v0.3.2", sys[0], sys[1])
		if err != nil || string(b) != "new binary" {
			t.Fatalf("Download %v = %q, %v", sys, b, err)
		}
	}
	// a corrupted archive is refused
	name := update.ArchiveName("v0.3.2", runtime.GOOS, runtime.GOARCH)
	good := rs.files["v0.3.2/"+name]
	bad := append([]byte(nil), good...)
	bad[len(bad)/2] ^= 0xff
	rs.files["v0.3.2/"+name] = bad
	if _, err := src.Download(ctx, "v0.3.2", runtime.GOOS, runtime.GOARCH); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("corrupted archive: %v", err)
	}
	// an archive missing from checksums.txt is refused
	rs.files["v0.3.2/"+name] = good
	rs.files["v0.3.2/checksums.txt"] = []byte("deadbeef  other.tar.gz\n")
	if _, err := src.Download(ctx, "v0.3.2", runtime.GOOS, runtime.GOARCH); err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Fatalf("unlisted archive: %v", err)
	}
	// no release
	rs.latest = "not-a-tag"
	if _, err := src.Latest(ctx); err == nil {
		t.Fatal("Latest accepted a page that is not a release tag")
	}
}

func fakeExe(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "teamx")
	if err := os.WriteFile(exe, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestReplaceAtomic(t *testing.T) {
	old := update.CheckBinary
	t.Cleanup(func() { update.CheckBinary = old })
	var checked string
	update.CheckBinary = func(bin, ver string) error {
		b, _ := os.ReadFile(bin)
		checked = string(b)
		if string(b) == "broken" {
			return errors.New("the new binary does not run")
		}
		return nil
	}
	exe := fakeExe(t, "old")
	if err := update.Replace(exe, []byte("broken"), "v0.3.2", "linux"); err == nil {
		t.Fatal("a binary that fails its check replaced the old one")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatalf("old binary changed to %q", b)
	}
	if es := entries(t, filepath.Dir(exe)); len(es) != 1 {
		t.Fatalf("left behind: %v", es)
	}
	if err := update.Replace(exe, []byte("new"), "v0.3.2", "linux"); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(exe)
	// Windows has no executable bit
	if b, _ := os.ReadFile(exe); string(b) != "new" || checked != "new" || (runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0) {
		t.Fatalf("after replace: %q (checked %q), mode %v", b, checked, st.Mode())
	}
	if es := entries(t, filepath.Dir(exe)); len(es) != 1 {
		t.Fatalf("left behind: %v", es)
	}
}

// The Windows way: the running exe is renamed aside, the new one takes its name, and the next
// run removes the old one.
func TestReplaceWindowsRenamesRunningExe(t *testing.T) {
	old := update.CheckBinary
	t.Cleanup(func() { update.CheckBinary = old })
	update.CheckBinary = func(string, string) error { return nil }
	exe := fakeExe(t, "old")
	if err := update.Replace(exe, []byte("new"), "v0.3.2", "windows"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe = %q", b)
	}
	olds, _ := filepath.Glob(exe + ".old-*")
	if len(olds) != 1 {
		t.Fatalf("old copies: %v", olds)
	}
	if b, _ := os.ReadFile(olds[0]); string(b) != "old" {
		t.Fatalf("old copy = %q", b)
	}
	update.CleanOld(exe)
	if es := entries(t, filepath.Dir(exe)); len(es) != 1 || es[0] != "teamx" {
		t.Fatalf("after CleanOld: %v", es)
	}
}

func TestWritable(t *testing.T) {
	home := t.TempDir()
	// the long form of the path, as Writable resolves the home directory (Windows temp
	// directories come in the short 8.3 form, e.g. RUNNER~1)
	if r, err := filepath.EvalSymlinks(home); err == nil {
		home = r
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	in := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(in, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := update.Writable(filepath.Join(in, "teamx")); err != nil {
		t.Fatalf("binary in the home directory: %v", err)
	}
	if err := update.Writable("/usr/bin/teamx"); !errors.Is(err, update.ErrManaged) || !strings.Contains(err.Error(), "outside your home") {
		t.Fatalf("/usr/bin: %v", err)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // directory permissions do not stop these
	}
	ro := filepath.Join(home, "ro")
	if err := os.MkdirAll(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if err := update.Writable(filepath.Join(ro, "teamx")); !errors.Is(err, update.ErrManaged) || !strings.Contains(err.Error(), "no write permission") {
		t.Fatalf("read-only directory: %v", err)
	}
}

func TestClaimThrottlesAndEnabled(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	if !update.Claim(dir, now) {
		t.Fatal("first claim refused")
	}
	if update.Claim(dir, now.Add(update.Interval-time.Minute)) {
		t.Fatal("claim within the interval")
	}
	if !update.Claim(dir, now.Add(update.Interval)) {
		t.Fatal("claim after the interval refused")
	}
	// a clock that went back does not block the check for good
	if !update.Claim(dir, now.Add(-48*time.Hour)) {
		t.Fatal("claim after the clock went back refused")
	}
	f := false
	for _, c := range []struct {
		env  string
		cfg  *bool
		want bool
	}{{"", nil, true}, {"0", nil, false}, {"off", nil, false}, {"", &f, false}, {"1", &f, true}} {
		t.Setenv("TEAMX_AUTOUPDATE", c.env)
		if got := update.Enabled(c.cfg); got != c.want {
			t.Errorf("Enabled(env %q, cfg %v) = %v", c.env, c.cfg, got)
		}
	}
}

func TestLock(t *testing.T) {
	dir := t.TempDir()
	alive := func(int) bool { return true }
	release, ok := update.Lock(dir, alive)
	if !ok {
		t.Fatal("first lock refused")
	}
	if _, ok := update.Lock(dir, alive); ok {
		t.Fatal("second lock taken while the first lives")
	}
	if r2, ok := update.Lock(dir, func(int) bool { return false }); !ok {
		t.Fatal("lock of a dead update not taken over")
	} else {
		r2()
	}
	release()
}

// The release source follows redirects to https and to plain http on a loopback host only.
func TestCheckRedirect(t *testing.T) {
	for _, c := range []struct {
		url string
		ok  bool
	}{
		{"https://github.com/enyonee/teamx/releases/tag/v0.3.1", true},
		{"http://127.0.0.1:8080/releases/tag/v0.3.1", true},
		{"http://localhost/releases/tag/v0.3.1", true},
		{"http://[::1]:9/releases/tag/v0.3.1", true},
		{"http://github.com/enyonee/teamx/releases/tag/v0.3.1", false},
		{"http://10.0.0.1/releases/tag/v0.3.1", false},
		{"ftp://example.com/teamx", false},
	} {
		req, _ := http.NewRequest("GET", c.url, nil)
		if err := update.CheckRedirect(req, nil); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.url, err, c.ok)
		}
	}
	req, _ := http.NewRequest("GET", "https://github.com/", nil)
	if update.CheckRedirect(req, make([]*http.Request, 10)) == nil {
		t.Error("an 11th redirect was followed")
	}
	// end to end: NewSource refuses a plain-http redirect off this machine before connecting
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://teamx.invalid/releases/tag/v9.9.9", http.StatusFound)
	}))
	defer srv.Close()
	t.Setenv("TEAMX_RELEASES_URL", srv.URL+"/releases")
	if _, err := update.NewSource().Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("plain-http redirect: %v", err)
	}
}
