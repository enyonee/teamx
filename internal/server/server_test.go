package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/server"
	"github.com/enyonee/teamx/internal/testpg"
)

// POST /v1/precheck: the contract the client's pre-edit hook calls.
func TestPrecheckEndpoint(t *testing.T) {
	ctx := context.Background()
	svc := core.New(testpg.Pool(t), core.Config{})
	alice := api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a"}
	for _, e := range []api.Event{
		{Type: api.SessionStart, SessionID: "a1", Actor: alice, Repo: "r", Task: "T-1"},
		{Type: api.Touch, SessionID: "a1", Actor: alice, Repo: "r", Task: "T-1", Paths: []string{"x/y.go"}},
	} {
		if _, err := svc.HandleEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(server.Handler(svc, func(context.Context) error { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer srv.Close()
	post := func(body string) (int, map[string]any) {
		resp, err := http.Post(srv.URL+"/v1/precheck", "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	code, out := post(`{"session":"b1","user_key":"bob@example.com","repo":"r","task":"T-2","paths":["x/y.go","z.go"]}`)
	cs, _ := out["conflicts"].([]any)
	if code != 200 || len(cs) != 1 {
		t.Fatalf("%d %v", code, out)
	}
	c := cs[0].(map[string]any)
	if c["path"] != "x/y.go" || c["user"] != "Alice" || c["session"] != "a1" || c["task"] != "T-1" || c["last_touch"] == "" {
		t.Fatalf("%v", c)
	}
	if code, out := post(`{"session":"b1","user_key":"bob@example.com","repo":"r","paths":["z.go"]}`); code != 200 || len(out["conflicts"].([]any)) != 0 {
		t.Fatalf("empty: %d %v", code, out)
	}
	if code, _ := post(`{"repo":"r","paths":["z.go"]}`); code != 400 {
		t.Fatalf("no user_key: %d", code)
	}
}
