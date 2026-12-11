package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Migrations 7 and 8 on a database that already holds data of v0.2: keys of one person are
// merged into the most recently seen one, cron sessions and edits are marked, decision keys
// are recomputed. Nothing is lost.
func TestMigrateV7OnExistingData(t *testing.T) {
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
	migrations = all[:6]
	_, err = Migrate(ctx, pool)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO people(user_key,name,email,host,last_seen) VALUES
  ('al@home.com','Alice','al@home.com','lap', now()-interval '2 h'),
  ('al@work.com','Alice','al@work.com','lap', now()-interval '1 h'),
  ('alice@srv','Alice','','srv', now()),
  ('bob@x.com','Bob','bob@x.com','lap', now());
INSERT INTO sessions(id,user_key,user_name,repo,goal) VALUES
  ('s1','al@home.com','Alice','r','g1'), ('s2','al@work.com','Alice','r','g2'),
  ('c1','alice@srv','Alice','r','[IMPORTANT: You are running as a scheduled cron job. x]');
INSERT INTO touches(session_id,user_key,repo,path) VALUES ('s1','al@home.com','r','a.go');
INSERT INTO events(session_id,user_key,repo,kind,text) VALUES ('s1','al@home.com','r','turn','t'), ('','al@home.com','r','question','q');
INSERT INTO knowledge(user_key,repo,text,norm_key) VALUES ('al@home.com','r','Decision: same text here ok','x'),
  ('al@work.com','r','Decision: same text here ok','x'), ('al@home.com','r','Решили:  Use   pgx.','y');
INSERT INTO docs(user_key,repo,source,ref,text) SELECT user_key,repo,'decision',id::text,text FROM knowledge;
INSERT INTO inbox(from_user,to_user,question,question_hash,expires_at) VALUES ('bob@x.com','al@home.com','q?','h',now());
INSERT INTO transcripts(session_id,user_key,text) VALUES ('s1','al@home.com','x');
INSERT INTO handoffs(session_id,user_key,task) VALUES ('s1','al@home.com','T');`); err != nil {
		t.Fatal(err)
	}
	applied, err := Migrate(ctx, pool)
	if err != nil || len(applied) != len(migrations)-6 {
		t.Fatalf("%v %v", applied, err)
	}
	check := func(sql string, want int) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: %d %v", sql, n, err)
		}
	}
	check(`SELECT count(*) FROM people WHERE alias_of='al@work.com'`, 1) // home -> work (seen last on lap)
	check(`SELECT count(*) FROM people WHERE alias_of IS NULL`, 3)
	check(`SELECT count(*) FROM sessions WHERE user_key='al@work.com'`, 2)
	check(`SELECT count(*) FROM events WHERE user_key='al@work.com'`, 2)
	check(`SELECT count(*) FROM knowledge WHERE user_key='al@work.com'`, 2) // the duplicate went
	check(`SELECT count(*) FROM docs WHERE user_key='al@home.com'`, 0)
	check(`SELECT count(*) FROM docs`, 2)
	check(`SELECT count(*) FROM inbox WHERE to_user='al@work.com'`, 1)
	check(`SELECT count(*) FROM touches WHERE user_key='al@work.com'`, 1)
	check(`SELECT count(*) FROM transcripts WHERE user_key='al@work.com'`, 1)
	check(`SELECT count(*) FROM handoffs WHERE user_key='al@work.com'`, 1)
	check(`SELECT count(*) FROM sessions WHERE kind='cron'`, 1)
	check(`SELECT count(*) FROM sessions WHERE edits`, 1)
	var nk string
	if err := pool.QueryRow(ctx, `SELECT norm_key FROM knowledge WHERE text LIKE 'Реш%'`).Scan(&nk); err != nil || nk != decisionKey("Решили:  Use   pgx.") {
		t.Fatalf("norm_key %q, Go %q, %v", nk, decisionKey("Решили:  Use   pgx."), err)
	}
	// idempotent: nothing left to apply
	if applied, err := Migrate(ctx, pool); err != nil || len(applied) != 0 {
		t.Fatalf("%v %v", applied, err)
	}
}
