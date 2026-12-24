package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/enyonee/teamx/internal/api"
)

// Rows written before migration 17 keep the reason that was recorded: the last event of a session
// came before the server kept versions (migration 15), or after it and named none.
func TestMigrateV17OnExistingData(t *testing.T) {
	url := os.Getenv("TEAMX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEAMX_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "m_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") //nolint:errcheck
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	all := migrations
	defer func() { migrations = all }()
	step := func(n int, sql string) {
		t.Helper()
		migrations = all[:n]
		if _, err := Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	step(14, `INSERT INTO people(user_key,name) VALUES ('past','past'),('mute','mute'),('told','told'),('alone','alone');
		INSERT INTO sessions(id,user_key,heartbeat_at) VALUES ('past','past',now()-interval '40 days')`)
	step(16, `INSERT INTO sessions(id,user_key,client_version) VALUES ('mute','mute',''),('told','told','v0.5.0')`)
	step(17, `SELECT 1`)
	out, err := New(pool, Config{}).Versions(ctx, "v0.5.1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range out.Clients {
		got[r.User] = r.State + " " + r.Reason
	}
	for user, want := range map[string]string{
		"past":  api.VersionNoData + " " + api.VersionUntracked,
		"mute":  api.VersionNoData + " " + api.VersionNotSent,
		"told":  api.VersionOutdated + " ",
		"alone": api.VersionNoData + " " + api.VersionUntracked,
	} {
		if got[user] != want {
			t.Errorf("%s: %q, want %q", user, got[user], want)
		}
	}
}
