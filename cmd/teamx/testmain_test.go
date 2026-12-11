package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeNotifier records desktop notifications instead of showing them.
type fakeNotifier struct {
	mu    sync.Mutex
	shown []string
}

func (f *fakeNotifier) Notify(title, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shown = append(f.shown, title+" | "+text)
}

func (f *fakeNotifier) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shown...)
}

var fakeDesktop = &fakeNotifier{}

// TestMain keeps the commands away from the user's state directory and desktop.
func TestMain(m *testing.M) {
	dir, _ := os.MkdirTemp("", "teamx-cmd-")
	os.Setenv("TEAMX_STATE_DIR", filepath.Join(dir, "state"))
	os.Unsetenv("TEAMX_QUIET")
	os.Unsetenv("CLAUDE_PROJECT_DIR") // the agent running the tests sets its own
	os.Unsetenv("TEAMX_NOTIFY")
	desktop = fakeDesktop
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
