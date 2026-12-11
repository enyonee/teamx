package core

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The listening connection outlives quiet periods: a wait that times out checks the
// connection and goes on listening.
func TestListenSurvivesQuiet(t *testing.T) {
	url := os.Getenv("TEAMX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEAMX_TEST_DATABASE_URL is not set")
	}
	old := listenWait
	listenWait = 100 * time.Millisecond
	t.Cleanup(func() { listenWait = old })
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := New(pool, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready, got, done := make(chan struct{}), make(chan PushNote, 1), make(chan error, 1)
	go func() {
		done <- s.Listen(ctx, func() { close(ready) }, func(n PushNote) { got <- n })
	}()
	<-ready
	time.Sleep(500 * time.Millisecond) // several timed-out waits
	if _, err := pool.Exec(context.Background(),
		`SELECT pg_notify('teamx_' || current_schema(), '{"t":"f","id":42,"r":"quiet-test"}')`); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n.ID != 42 {
			t.Fatalf("%+v", n)
		}
	case err := <-done:
		t.Fatalf("Listen ended: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no notification after quiet waits")
	}
}
