package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// Session starts and prompts of a client older than the server carry client_update (for the
// client, not a text): with required when the client is below TEAMX_MIN_CLIENT; /health names
// the minimum. Up-to-date, unversioned and dev clients get none.
func TestClientUpdateAdvice(t *testing.T) {
	oldV, oldMin := server.Version, server.MinClient
	t.Cleanup(func() { server.Version, server.MinClient = oldV, oldMin })
	server.Version, server.MinClient = "v0.3.4", ""
	svc := core.New(testpg.Pool(t), core.Config{})
	srv := httptest.NewServer(server.Handler(svc, func(context.Context) error { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	n := 0
	send := func(ver, typ string) *api.ClientUpdate {
		t.Helper()
		n++
		ev := api.Event{Type: typ, EventID: fmt.Sprintf("cu%d", n), SessionID: "cs", Repo: "r", Text: "p",
			Actor: api.Actor{Name: "Alice", Email: "alice@example.com", Host: "h", Agent: "claude"}}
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
		if out.ClientUpdate != nil && strings.Contains(out.Context, out.ClientUpdate.Version) {
			t.Fatalf("the advice leaked into the model's context: %+v", out)
		}
		return out.ClientUpdate
	}
	for _, typ := range []string{api.SessionStart, api.Prompt} {
		if cu := send("v0.3.3", typ); cu == nil || cu.Version != "v0.3.4" || cu.Required {
			t.Fatalf("%s of a v0.3.3 client: %+v", typ, cu)
		}
	}
	if cu := send("v0.3.3", api.TurnEnd); cu != nil {
		t.Fatalf("a turn end carries the advice: %+v", cu)
	}
	for _, v := range []string{"v0.3.4", "v0.4.0", "dev", ""} {
		if cu := send(v, api.Prompt); cu != nil {
			t.Fatalf("%q client: %+v", v, cu)
		}
	}
	server.MinClient = "v0.3.3"
	if cu := send("v0.3.2", api.Prompt); cu == nil || !cu.Required {
		t.Fatalf("a client below the minimum: %+v", cu)
	}
	if cu := send("v0.3.3", api.Prompt); cu == nil || cu.Required {
		t.Fatalf("a client at the minimum: %+v", cu)
	}
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		MinClient string `json:"min_client"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	if h.MinClient != "v0.3.3" {
		t.Fatalf("/health min_client %q", h.MinClient)
	}
	server.Version = "dev"
	if cu := send("v0.3.2", api.Prompt); cu != nil {
		t.Fatalf("dev server: %+v", cu)
	}
}
