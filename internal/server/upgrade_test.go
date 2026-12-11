package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

// A session start of a client older than the server carries one line for the person: the
// installer for clients before v0.3.1 (they send no version), `teamx update` for later ones;
// as a notice (shown to the person, not the model), in the context only for Hermes.
func TestUpgradeNoticeForOutdatedClients(t *testing.T) {
	old := server.Version
	t.Cleanup(func() { server.Version = old })
	server.Version = "v0.3.1"
	svc := core.New(testpg.Pool(t), core.Config{})
	srv := httptest.NewServer(server.Handler(svc, func(context.Context) error { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	n := 0
	start := func(agent, ver, typ string) api.EventResponse {
		t.Helper()
		n++
		ev := api.Event{Type: typ, EventID: "u" + string(rune('a'+n)), SessionID: "s" + string(rune('a'+n)), Repo: "r",
			Actor: api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: agent}}
		b, _ := json.Marshal(ev)
		req, _ := http.NewRequest("POST", srv.URL+"/v1/events", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if ver != "" {
			req.Header.Set("X-Teamx-Version", ver)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out api.EventResponse
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
		return out
	}
	out := start("claude", "", api.SessionStart)
	want := "teamx: доступна v0.3.1 — обнови: curl -fsSL https://raw.githubusercontent.com/enyonee/teamx/main/install.sh | TEAMX_URL=" + srv.URL + " sh"
	if !strings.Contains(out.Notice, want) || strings.Contains(out.Context, "доступна") {
		t.Fatalf("client without a version: %+v", out)
	}
	if out := start("codex", "v0.3.0", api.SessionStart); out.Notice != "teamx: доступна v0.3.1 — обнови: teamx update" {
		t.Fatalf("v0.3.0 client: %+v", out)
	}
	for _, v := range []string{"v0.3.1", "v0.4.0", "dev"} {
		if out := start("claude", v, api.SessionStart); strings.Contains(out.Notice+out.Context, "доступна") {
			t.Fatalf("%s client: %+v", v, out)
		}
	}
	// Hermes puts the line into the model's context: no command in it
	for _, v := range []string{"v0.3.0", ""} {
		out := start("hermes", v, api.SessionStart)
		if !strings.Contains(out.Context, "teamx: доступна v0.3.1 — попроси человека обновить клиент (см. README)") ||
			strings.Contains(out.Context, "teamx update") || strings.Contains(out.Context, "curl") || out.Notice != "" {
			t.Fatalf("hermes %q: %+v", v, out)
		}
	}
	if out := start("claude", "", api.Prompt); strings.Contains(out.Notice+out.Context, "доступна") {
		t.Fatalf("a prompt carries the line: %+v", out)
	}
	server.Version = "dev"
	if out := start("claude", "", api.SessionStart); strings.Contains(out.Notice+out.Context, "доступна") {
		t.Fatalf("dev server: %+v", out)
	}
}
