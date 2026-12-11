// Package spool is the local outbox for events that a hook may not deliver itself because its
// agent allows it too little time (Codex: SessionEnd hooks are killed after 1–3 s).
//
// The hook writes the finished event to the spool directory and starts a detached
// `teamx spool flush`, which posts every spooled event and removes it once the server has
// answered. Events keep their event id, so a repeated delivery is idempotent on the server.
package spool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/client"
)

// MaxAge is how long an undeliverable event is kept before it is dropped.
const MaxAge = 7 * 24 * time.Hour

// Dir is TEAMX_SPOOL, else $XDG_STATE_HOME/teamx/spool, else ~/.local/state/teamx/spool (on
// Windows %LOCALAPPDATA%\teamx\spool).
func Dir() string {
	if d := os.Getenv("TEAMX_SPOOL"); d != "" {
		return d
	}
	return filepath.Join(client.BaseDir("XDG_STATE_HOME", filepath.Join(".local", "state"), "LOCALAPPDATA", "Local"), "teamx", "spool")
}

// StateDir is where client commands keep small state files that are not events (the spool
// directory holds events only): TEAMX_STATE_DIR, else $XDG_STATE_HOME/teamx/state, else
// ~/.local/state/teamx/state (on Windows %LOCALAPPDATA%\teamx\state).
func StateDir() string {
	if d := os.Getenv("TEAMX_STATE_DIR"); d != "" {
		return d
	}
	return filepath.Join(client.BaseDir("XDG_STATE_HOME", filepath.Join(".local", "state"), "LOCALAPPDATA", "Local"), "teamx", "state")
}

// Put writes one event to the spool directory atomically.
func Put(dir string, ev *api.Event) (string, error) {
	if ev.EventID == "" {
		return "", errors.New("spooled events need an event id")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), ev.EventID)
	tmp := filepath.Join(dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	return p, os.Rename(tmp, p)
}

// Pending reports whether the spool holds events (including ones a dead flusher claimed).
func Pending(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			return true
		}
		if _, ok := orphan(e.Name()); ok {
			return true
		}
	}
	return false
}

const claimMark = ".sending-"

// orphan reports whether name is a claim (".<event file>.sending-<pid>") of a flusher that
// is no longer running, and the event file it came from.
func orphan(name string) (string, bool) {
	i := strings.LastIndex(name, claimMark)
	if !strings.HasPrefix(name, ".") || i < 0 {
		return "", false
	}
	pid, err := strconv.Atoi(name[i+len(claimMark):])
	orig := name[1:i]
	if err != nil || pid <= 0 || !strings.HasSuffix(orig, ".json") || strings.HasPrefix(orig, ".") || alive(pid) {
		return "", false
	}
	return orig, true
}

// reclaim returns the events of dead flushers to the queue.
func reclaim(dir string, ents []os.DirEntry) bool {
	moved := false
	for _, e := range ents {
		if orig, ok := orphan(e.Name()); ok && os.Rename(filepath.Join(dir, e.Name()), filepath.Join(dir, orig)) == nil {
			moved = true
		}
	}
	return moved
}

// Result summarises one Flush.
type Result struct {
	Sent, Dropped, Kept int
}

// Flush delivers spooled events in order. An event the server answered (2xx, or a 4xx that a
// retry cannot fix) is removed; an event that failed on the network is kept for the next
// flush; one older than MaxAge is dropped. Concurrent flushes skip files claimed by another.
func Flush(ctx context.Context, dir string, c *client.Client) (Result, error) {
	var r Result
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if reclaim(dir, ents) {
		if ents, err = os.ReadDir(dir); err != nil {
			return r, err
		}
	}
	for _, e := range ents { // ReadDir sorts by name: oldest first
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		p := filepath.Join(dir, name)
		claimed := filepath.Join(dir, "."+name+claimMark+strconv.Itoa(os.Getpid()))
		if os.Rename(p, claimed) != nil {
			continue // another flusher has it
		}
		info, _ := os.Stat(claimed)
		b, err := os.ReadFile(claimed)
		var ev api.Event
		if err != nil || json.Unmarshal(b, &ev) != nil || (info != nil && time.Since(info.ModTime()) > MaxAge) {
			_ = os.Remove(claimed)
			r.Dropped++
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = c.Do(cctx, "POST", "/v1/events", &ev, nil)
		cancel()
		var h *client.HTTPError
		switch {
		case err == nil:
			_ = os.Remove(claimed)
			r.Sent++
		case errors.As(err, &h) && h.Status >= 400 && h.Status < 500 && h.Status != 408 && h.Status != 429:
			_ = os.Remove(claimed)
			r.Dropped++
		default:
			_ = os.Rename(claimed, p)
			r.Kept++
		}
	}
	return r, nil
}

// StartFlusher starts `<binary> spool flush` detached from the hook's process group (on Windows
// also from its console and job object), with no stdio, so the agent neither waits for it nor
// kills it with the hook. Tests replace it.
var StartFlusher = func() error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	cmd, err := startDetached(bin, "spool", "flush")
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Detach starts this teamx binary with args detached from the caller, like StartFlusher (no
// stdio; the agent neither waits for it nor kills it with the hook).
func Detach(args ...string) error {
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	cmd, err := startDetached(bin, args...)
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Alive reports whether a process with this id exists (always true where that cannot be told).
func Alive(pid int) bool { return pid > 0 && alive(pid) }
