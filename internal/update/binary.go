package update

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Binary is the teamx binary file a long-running process started from. An update renames a
// new file over that path; the running process keeps its old code until it is started again.
type Binary struct {
	path string
	fi   os.FileInfo
}

// Running remembers the binary of this process (nil when it cannot be told).
func Running() *Binary {
	p, err := Executable()
	if err != nil {
		return nil
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	// on Windows os.SameFile reads the file's identity lazily, by path: read it now, while
	// the path still names this binary
	_ = os.SameFile(fi, fi)
	return &Binary{path: p, fi: fi}
}

// Replaced reports whether another file now stands at the binary's path (an update replaced
// it). A missing file is not a replacement: an update is renaming, or teamx was removed.
func (b *Binary) Replaced() bool {
	if b == nil {
		return false
	}
	fi, err := os.Stat(b.path)
	if err != nil {
		return false
	}
	return !os.SameFile(b.fi, fi) || !fi.ModTime().Equal(b.fi.ModTime()) || fi.Size() != b.fi.Size()
}

// Proc is a long-running teamx process (the MCP server) recorded in the state directory, so
// `teamx doctor` can tell which of them still run an older version after an update.
type Proc struct {
	Kind    string    `json:"kind"`
	PID     int       `json:"pid"`
	Version string    `json:"version"`
	Started time.Time `json:"started"`
}

func procDir(dir string) string { return filepath.Join(dir, "procs") }

// Register records this process; the returned func removes the record (call it on exit).
func Register(dir, kind, version string) func() {
	d := procDir(dir)
	if err := os.MkdirAll(d, 0o700); err != nil {
		return func() {}
	}
	p := filepath.Join(d, fmt.Sprintf("%s-%d.json", kind, os.Getpid()))
	b, _ := json.Marshal(Proc{Kind: kind, PID: os.Getpid(), Version: version, Started: time.Now()})
	if os.WriteFile(p, b, 0o600) != nil {
		return func() {}
	}
	return func() { _ = os.Remove(p) }
}

// Procs lists the recorded processes that still run (alive), oldest first; the records of
// processes that are gone are removed.
func Procs(dir string, alive func(int) bool) []Proc {
	ents, err := os.ReadDir(procDir(dir))
	if err != nil {
		return nil
	}
	var out []Proc
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(procDir(dir), e.Name())
		var pr Proc
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &pr) != nil || pr.PID <= 0 {
			continue
		}
		if !alive(pr.PID) || !strings.HasSuffix(strings.TrimSuffix(e.Name(), ".json"), "-"+strconv.Itoa(pr.PID)) {
			_ = os.Remove(p)
			continue
		}
		out = append(out, pr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}
