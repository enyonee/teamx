package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/enyonee/teamx/internal/adapter"
	"github.com/enyonee/teamx/internal/update"
)

// fakeReleases is a GitHub releases page with one archive per tag for this system; each
// archive's teamx is a shell script that reports its tag, so the real update.CheckBinary runs it.
type fakeReleases struct {
	latest    string
	files     map[string][]byte
	downloads atomic.Int64
}

func script(tag string) []byte {
	return []byte("#!/bin/sh\necho \"teamx " + tag + " (go, " + runtime.GOOS + "/" + runtime.GOARCH + ")\"\n")
}

func (rs *fakeReleases) add(tag string) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	bin := script(tag)
	_ = tw.WriteHeader(&tar.Header{Name: "teamx", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(bin)
	tw.Close()
	gz.Close()
	name := update.ArchiveName(tag, runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(buf.Bytes())
	rs.files[tag+"/"+name] = buf.Bytes()
	rs.files[tag+"/checksums.txt"] = []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n")
}

type updateEnv struct {
	home, exe, state string
	rs               *fakeReleases
	serverVer        atomic.Value
	rewired          []int
}

// newUpdateEnv: a release v0.3.0 binary in the home directory (a copy, never the user's), a
// server reporting v0.3.1, releases v0.3.1 and v0.3.2 (latest).
func newUpdateEnv(t *testing.T) *updateEnv {
	if runtime.GOOS == "windows" {
		t.Skip("the fake release binaries are shell scripts")
	}
	home, _ := doctorEnv(t)
	e := &updateEnv{home: home, state: filepath.Join(home, "state"), rs: &fakeReleases{latest: "v0.3.2", files: map[string][]byte{}}}
	t.Setenv("TEAMX_STATE_DIR", e.state)
	t.Setenv("TEAMX_AUTOUPDATE", "")
	e.rs.add("v0.3.1")
	e.rs.add("v0.3.2")
	e.serverVer.Store("v0.3.1")
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"ok":true,"version":%q}`, e.serverVer.Load().(string))
	}))
	t.Cleanup(health.Close)
	t.Setenv("TEAMX_URL", health.URL)
	rel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/releases/")
		switch {
		case p == "latest":
			http.Redirect(w, r, "/releases/tag/"+e.rs.latest, http.StatusFound)
		case strings.HasPrefix(p, "tag/"):
		case strings.HasPrefix(p, "download/") && e.rs.files[strings.TrimPrefix(p, "download/")] != nil:
			e.rs.downloads.Add(1)
			_, _ = w.Write(e.rs.files[strings.TrimPrefix(p, "download/")])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(rel.Close)
	t.Setenv("TEAMX_RELEASES_URL", rel.URL+"/releases")

	e.exe = filepath.Join(home, ".local", "bin", "teamx")
	if err := os.MkdirAll(filepath.Dir(e.exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.exe, script("v0.3.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExe, oldVer, oldRewire := update.Executable, version, rewireNew
	t.Cleanup(func() { update.Executable, version, rewireNew = oldExe, oldVer, oldRewire })
	update.Executable = func() (string, error) { return e.exe, nil }
	version = "v0.3.0"
	rewireNew = func(exe string, from int, out io.Writer) error {
		e.rewired = append(e.rewired, from)
		return nil
	}
	return e
}

func (e *updateEnv) binary(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(e.exe)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(string(b), "#!/bin/sh\n"))
}

func (e *updateEnv) run(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errw bytes.Buffer
	code := updateCmd(args, &out, &errw)
	return out.String(), errw.String(), code
}

// The automatic update installs the newest release that is not past the server's version,
// with the checksum checked, and asks the new binary to re-wire the agents.
func TestAutoUpdateNotPastServer(t *testing.T) {
	e := newUpdateEnv(t)
	if _, _, code := e.run(t, "--auto"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := e.binary(t); !strings.Contains(got, "teamx v0.3.1 ") {
		t.Fatalf("binary after the update: %q\nlog: %s", got, readLog(t, e.state))
	}
	if len(e.rewired) != 1 || e.rewired[0] != adapter.HooksFormat {
		t.Fatalf("rewire calls %v", e.rewired)
	}
	st := update.Load(e.state)
	if st.Result != "updated v0.3.0 -> v0.3.1" || st.Error != "" || st.Latest != "v0.3.2" || st.Server != "v0.3.1" {
		t.Fatalf("state %+v", st)
	}
	mustHave(t, readLog(t, e.state), "automatic update check", "sha256 ok", "updated v0.3.0 -> v0.3.1")
	if es, _ := filepath.Glob(filepath.Join(filepath.Dir(e.exe), "*")); len(es) != 1 {
		t.Fatalf("files beside the binary: %v", es)
	}

	// the server moves to the latest release: the next check follows it
	version = "v0.3.1"
	e.serverVer.Store("v0.3.2")
	if _, _, code := e.run(t, "--auto"); code != 0 || !strings.Contains(e.binary(t), "teamx v0.3.2 ") {
		t.Fatalf("exit %d, binary %q", code, e.binary(t))
	}
	// up to date: nothing is downloaded
	version = "v0.3.2"
	n := e.rs.downloads.Load()
	e.run(t, "--auto")
	if e.rs.downloads.Load() != n || update.Load(e.state).Result != "up to date" {
		t.Fatalf("up to date: downloads %d -> %d, state %+v", n, e.rs.downloads.Load(), update.Load(e.state))
	}
}

func readLog(t *testing.T, state string) string {
	t.Helper()
	b, _ := os.ReadFile(update.LogPath(state))
	return string(b)
}

// A corrupted archive is refused and the binary stays as it was; doctor shows the error.
func TestUpdateRefusesBadChecksum(t *testing.T) {
	e := newUpdateEnv(t)
	name := update.ArchiveName("v0.3.1", runtime.GOOS, runtime.GOARCH)
	a := e.rs.files["v0.3.1/"+name]
	a[len(a)-5] ^= 0xff
	_, errs, code := e.run(t)
	if code != 1 || !strings.Contains(errs, "sha256 mismatch") {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if got := e.binary(t); !strings.Contains(got, "teamx v0.3.0 ") {
		t.Fatalf("binary changed: %q", got)
	}
	if len(e.rewired) != 0 {
		t.Fatal("re-wired after a failed update")
	}
	if es, _ := filepath.Glob(filepath.Join(filepath.Dir(e.exe), "*")); len(es) != 1 {
		t.Fatalf("files beside the binary: %v", es)
	}
	out, _ := doctor(t)
	mustHave(t, line(t, out, "update"), "warn", "sha256 mismatch")
}

// Without the server's version the automatic update does nothing; a manual one takes the latest.
func TestAutoUpdateNeedsServerVersion(t *testing.T) {
	e := newUpdateEnv(t)
	t.Setenv("TEAMX_URL", "http://127.0.0.1:1")
	e.run(t, "--auto")
	if got := e.binary(t); !strings.Contains(got, "teamx v0.3.0 ") || e.rs.downloads.Load() != 0 {
		t.Fatalf("updated without the server's version: %q", got)
	}
	mustHave(t, update.Load(e.state).Result, "server's version is unknown")
	out, _, code := e.run(t)
	if code != 0 || !strings.Contains(e.binary(t), "teamx v0.3.2 ") {
		t.Fatalf("manual update: exit %d, binary %q\n%s", code, e.binary(t), out)
	}
	mustHave(t, out, "server unreachable", "note: the server's version is unknown")
}

func TestUpdateCheckChangesNothing(t *testing.T) {
	e := newUpdateEnv(t)
	out, _, code := e.run(t, "--check")
	if code != 0 || e.rs.downloads.Load() != 0 || !strings.Contains(e.binary(t), "teamx v0.3.0 ") {
		t.Fatalf("exit %d, downloads %d, binary %q", code, e.rs.downloads.Load(), e.binary(t))
	}
	mustHave(t, out, "latest release v0.3.2", "server v0.3.1", "update available: v0.3.1")
	out, _ = doctor(t)
	mustHave(t, line(t, out, "update"), "ok", "teamx v0.3.0", "automatic update on", "latest release v0.3.2", "update available: v0.3.1")
}

func TestAutoUpdateOff(t *testing.T) {
	e := newUpdateEnv(t)
	t.Setenv("TEAMX_AUTOUPDATE", "0")
	e.run(t, "--auto")
	if e.rs.downloads.Load() != 0 || !strings.Contains(e.binary(t), "teamx v0.3.0 ") {
		t.Fatal("updated with TEAMX_AUTOUPDATE=0")
	}
	if _, err := os.Stat(update.StatePath(e.state)); err == nil {
		t.Fatal("state written with TEAMX_AUTOUPDATE=0")
	}
	out, _ := doctor(t)
	mustHave(t, line(t, out, "update"), "automatic update off")
}

// A binary outside the home directory (package manager) or in a read-only directory is left
// alone; doctor says so.
func TestUpdateLeavesManagedBinary(t *testing.T) {
	e := newUpdateEnv(t)
	outside := filepath.Join(t.TempDir(), "teamx") // not under HOME
	if err := os.WriteFile(outside, script("v0.3.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.exe = outside
	_, errs, code := e.run(t)
	if code != 1 || !strings.Contains(errs, "outside your home directory") || e.rs.downloads.Load() != 0 {
		t.Fatalf("exit %d, downloads %d: %s", code, e.rs.downloads.Load(), errs)
	}
	out, _ := doctor(t)
	mustHave(t, line(t, out, "update"), "warn", "outside your home directory", "does not update itself")
	mustHave(t, out, "install.sh")

	if os.Geteuid() == 0 {
		return
	}
	e.exe = filepath.Join(e.home, ".local", "bin", "teamx")
	dir := filepath.Dir(e.exe)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, errs, code = e.run(t)
	if code != 1 || !strings.Contains(errs, "no write permission") || !strings.Contains(e.binary(t), "teamx v0.3.0 ") {
		t.Fatalf("read-only directory: exit %d: %s", code, errs)
	}
}

// The new binary re-runs install only when the hook format changed, and only for agents that
// are wired; install keeps a backup of what it changes.
func TestRewireOnlyOnFormatChange(t *testing.T) {
	home, bin := doctorEnv(t)
	t.Setenv("TEAMX_STATE_DIR", filepath.Join(home, "state"))
	old := update.Executable
	t.Cleanup(func() { update.Executable = old })
	update.Executable = func() (string, error) { return bin, nil }
	a, _ := adapter.Get("claude")
	if _, err := a.Install(adapter.InstallOptions{Scope: "user", Binary: bin}); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(home, ".claude", "settings.json")
	// an older format: one hook event is missing
	var doc map[string]any
	b, _ := os.ReadFile(settings)
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc["hooks"].(map[string]any), "SessionEnd")
	b, _ = json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(settings, b, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := rewireAgents(adapter.HooksFormat, &out); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(settings); !bytes.Equal(after, b) {
		t.Fatal("same hook format, but the settings changed")
	}
	mustHave(t, out.String(), "unchanged")
	out.Reset()
	if err := rewireAgents(adapter.HooksFormat-1, &out); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(settings)
	if !strings.Contains(string(after), "SessionEnd") {
		t.Fatalf("settings not re-wired:\n%s\n%s", after, out.String())
	}
	if backups, _ := filepath.Glob(settings + ".teamx-backup-*"); len(backups) == 0 {
		t.Fatal("no backup of the re-wired settings")
	}
	mustHave(t, out.String(), "teamx install --agent claude")
	if strings.Contains(out.String(), "--agent codex") || strings.Contains(out.String(), "--agent hermes") {
		t.Fatalf("re-wired agents that were not wired:\n%s", out.String())
	}
}

// An agent wired only in a project (Claude Code: the teamx MCP server under a project entry of
// ~/.claude.json, hooks in the project's settings) is not re-wired at user level by an update.
func TestRewireSkipsProjectOnlyWiring(t *testing.T) {
	home, bin := doctorEnv(t)
	t.Setenv("TEAMX_STATE_DIR", filepath.Join(home, "state"))
	old := update.Executable
	t.Cleanup(func() { update.Executable = old })
	update.Executable = func() (string, error) { return bin, nil }
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	cj := filepath.Join(home, ".claude.json")
	doc := `{"projects":{"/some/project":{"mcpServers":{"teamx":{"command":"teamx","args":["mcp"]}}}}}`
	if err := os.WriteFile(cj, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := rewireAgents(adapter.HooksFormat-1, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "--agent claude") {
		t.Fatalf("re-wired claude wired only in a project:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); err == nil {
		t.Fatal("user settings written for project-only wiring")
	}
	if after, _ := os.ReadFile(cj); string(after) != doc {
		t.Fatalf("~/.claude.json changed:\n%s", after)
	}
}
