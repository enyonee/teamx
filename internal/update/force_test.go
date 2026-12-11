package update_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/update"
)

// The check the server asks for starts at most once per Retry (a failing update does not loop
// with every hook), past the 6-hour Interval, and records what the server asked for.
func TestClaimNowRetry(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	if !update.Claim(dir, now) {
		t.Fatal("interval claim refused")
	}
	if !update.ClaimNow(dir, now.Add(time.Minute), "v0.3.4", false) {
		t.Fatal("the server's request waited for the interval")
	}
	for _, d := range []time.Duration{2 * time.Minute, update.Retry} {
		if update.ClaimNow(dir, now.Add(d), "v0.3.4", true) {
			t.Fatalf("second start %s after the first", d-time.Minute)
		}
	}
	if st := update.Load(dir); st.Wanted != "v0.3.4" || !st.Required {
		t.Fatalf("request not recorded: %+v", st)
	}
	if !update.ClaimNow(dir, now.Add(time.Minute+update.Retry), "v0.3.4", false) {
		t.Fatal("claim after Retry refused")
	}
	if !update.ClaimNow(dir, now.Add(-48*time.Hour), "v0.3.4", false) {
		t.Fatal("claim after the clock went back refused")
	}
	// it restarts the interval too: the 6-hour check does not follow right after
	if update.Claim(dir, now.Add(-48*time.Hour+time.Minute)) {
		t.Fatal("interval claim right after a requested check")
	}
}

func TestForceTarget(t *testing.T) {
	for _, c := range []struct{ cur, latest, server, want string }{
		{"v0.3.3", "v0.3.3", "v0.3.3", "v0.3.3"}, // same version: reinstalled
		{"v0.3.3", "v0.3.4", "v0.3.4", "v0.3.4"},
		{"v0.3.3", "v0.3.5", "v0.3.4", "v0.3.4"}, // never past the server
		{"v0.3.3", "v0.3.4", "", "v0.3.4"},       // unknown server: the latest release
		{"v0.3.4", "v0.3.4", "v0.3.3", ""},       // does not go back
		{"dev", "v0.3.4", "v0.3.4", ""},
	} {
		if got := update.ForceTarget(c.cur, c.latest, c.server); got != c.want {
			t.Errorf("ForceTarget(%s, %s, %s) = %q, want %q", c.cur, c.latest, c.server, got, c.want)
		}
	}
}

// A long-running process notices an update that renamed a new binary over its own.
func TestRunningBinaryReplaced(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "teamx")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := update.Executable
	t.Cleanup(func() { update.Executable = old })
	update.Executable = func() (string, error) { return exe, nil }
	b := update.Running()
	if b == nil || b.Replaced() {
		t.Fatalf("fresh binary reported replaced: %v", b)
	}
	tmp := exe + ".new"
	if err := os.WriteFile(tmp, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		t.Fatal(err)
	}
	if !b.Replaced() {
		t.Fatal("replacement not noticed")
	}
	var none *update.Binary
	if none.Replaced() {
		t.Fatal("nil binary reported replaced")
	}
}

func TestProcs(t *testing.T) {
	dir := t.TempDir()
	done := update.Register(dir, "mcp", "v0.3.3")
	ps := update.Procs(dir, func(pid int) bool { return pid == os.Getpid() })
	if len(ps) != 1 || ps[0].Kind != "mcp" || ps[0].Version != "v0.3.3" || ps[0].PID != os.Getpid() {
		t.Fatalf("procs: %+v", ps)
	}
	if ps := update.Procs(dir, func(int) bool { return false }); len(ps) != 0 {
		t.Fatalf("a dead process listed: %+v", ps)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "procs")); len(ents) != 0 {
		t.Fatalf("the dead process's record stays: %v", ents)
	}
	done()
}

// A download gives up only when no byte arrives for Source.Idle: a slow download that keeps
// moving runs past it; a stalled one stops with ErrIdle, long before the caller's limit.
func TestDownloadIdleTimeout(t *testing.T) {
	stall := make(chan struct{})
	defer close(stall)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		switch r.URL.Path {
		case "/slow":
			for range 8 { // 8 × 100 ms: 800 ms in all, never 300 ms without a byte
				_, _ = w.Write([]byte("x"))
				fl.Flush()
				time.Sleep(100 * time.Millisecond)
			}
		case "/stall":
			_, _ = w.Write([]byte("x"))
			fl.Flush()
			select {
			case <-stall:
			case <-r.Context().Done():
			}
		}
	}))
	defer srv.Close()
	s := update.Source{Base: srv.URL, HTTP: srv.Client(), Idle: 300 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if b, err := update.Get(s, ctx, srv.URL+"/slow"); err != nil || string(b) != "xxxxxxxx" {
		t.Fatalf("slow download: %q, %v", b, err)
	}
	t0 := time.Now()
	_, err := update.Get(s, ctx, srv.URL+"/stall")
	if !errors.Is(err, update.ErrIdle) || time.Since(t0) > 3*time.Second {
		t.Fatalf("stalled download: %v after %s", err, time.Since(t0))
	}
}

// A failed check or update (a dropped download) is retried by the next session start after
// Retry, not after Interval.
func TestClaimRetriesFailure(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	if !update.Claim(dir, now) {
		t.Fatal("first claim refused")
	}
	s := update.Load(dir)
	s.Error = "download: no data received for 30s"
	_ = update.Save(dir, s)
	if update.Claim(dir, now.Add(update.Retry-time.Second)) {
		t.Fatal("retry before Retry")
	}
	if !update.Claim(dir, now.Add(update.Retry)) {
		t.Fatal("no retry after Retry")
	}
}
