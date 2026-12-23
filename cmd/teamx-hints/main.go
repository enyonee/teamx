// Command teamx-hints measures which decisions a prompt brings (internal/core/hints.go) on a set
// of made-up decisions, questions about them in other words, and unrelated prompts, for a grid of
// thresholds. It goes through the same code as a hook's prompt event. Usage:
//
//	teamx-hints -db postgres://... [-schema hints_eval]
//
// Without TEAMX_EMBED_API_KEY only the search by words is measured. With it (and TEAMX_EMBED_URL,
// TEAMX_EMBED_MODEL as for the server) the search by meaning is measured too, with the latency of
// the embeddings API: every text of the set is embedded once.
//
// -db is required and never taken from the environment: the schema is DROPPED and filled anew.
// Use a scratch database.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed dataset.json
var builtin []byte

type prompt struct {
	Text string   `json:"text"`
	Goal string   `json:"goal"` // the goal of the session the prompt is typed in
	Want []string `json:"want"`
}

type dataset struct {
	Decisions []struct {
		Key  string `json:"key"`
		Text string `json:"text"`
	} `json:"decisions"`
	Questions []prompt `json:"questions"`
	Unrelated []prompt `json:"unrelated"`
}

const repo = "example.com/acme/shop"

var (
	author = api.Actor{Name: "Alice", Email: "alice@example.com", Host: "a"}
	reader = api.Actor{Name: "Bob", Email: "bob@example.com", Host: "b"}
)

func main() {
	dbURL := flag.String("db", "", "Postgres URL of a scratch database (required; never taken from the environment)")
	schema := flag.String("schema", "hints_eval", "schema to DROP and fill anew")
	file := flag.String("data", "", "another data set (JSON as cmd/teamx-hints/dataset.json)")
	shares := flag.String("share", "0.2,0.25,0.3,0.35,0.4,0.5", "floors of the search by words")
	distances := flag.String("distance", "0.4,0.45,0.5,0.55,0.6,0.65,0.7", "floors of the search by meaning")
	margins := flag.String("margin", "0.03,0.05,0.08,0.12,0.2", "allowances from the closest decision")
	verbose := flag.Bool("v", false, "list what every prompt brought with the default thresholds")
	flag.Parse()
	if *dbURL == "" {
		log.Fatal("-db is required: a scratch database, its schema " + *schema + " is dropped")
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(*schema) || *schema == "public" {
		log.Fatal("-schema must be a plain name other than public")
	}
	raw := builtin
	if *file != "" {
		var err error
		if raw, err = os.ReadFile(*file); err != nil {
			log.Fatal(err)
		}
	}
	var data dataset
	if err := json.Unmarshal(raw, &data); err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	pool, err := open(ctx, *dbURL, *schema)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	e := &eval{pool: pool, data: data, keys: map[int64]string{}}
	plain := core.New(pool, core.Config{Embed: core.EmbedConfig{URL: "http://127.0.0.1:1"}}) // no key: by words
	for _, d := range data.Decisions {
		r, err := plain.Remember(ctx, api.RememberRequest{Actor: author, Repo: repo, Text: d.Text})
		if err != nil || !r.Stored {
			log.Fatalf("%s: %+v %v", d.Key, r, err)
		}
		e.keys[r.ID] = d.Key
	}
	fmt.Printf("%d decisions, %d questions, %d unrelated prompts\n", len(data.Decisions), len(data.Questions), len(data.Unrelated))
	fmt.Println("found: questions that brought the right decision; to the point: share of right lines among those shown;")
	fmt.Println("empty: unrelated prompts that brought nothing; p50, p95: time of the whole prompt event")
	e.baseline(6)
	head := func(what string) {
		fmt.Printf("\n%-26s %12s %12s %10s %8s %8s\n", what, "found", "to the point", "empty", "p50 ms", "p95 ms")
	}
	noKey := core.EmbedConfig{URL: "http://127.0.0.1:1"}
	head("by words")
	e.run(ctx, "no hints", core.Config{Embed: noKey, Hints: core.HintConfig{Max: -1}}, false)
	for _, s := range floats(*shares) {
		e.run(ctx, fmt.Sprintf("share %.2f", s), core.Config{Embed: noKey, Hints: core.HintConfig{Share: s}}, false)
	}
	e.run(ctx, "defaults", core.Config{Embed: noKey}, *verbose)

	c := core.EmbedConfigFromEnv()
	if c.APIKey == "" {
		fmt.Println("\nTEAMX_EMBED_API_KEY is not set: the search by meaning was not measured")
		return
	}
	if c.URL == "" {
		c.URL = "https://api.openai.com/v1"
	}
	px := &proxy{upstream: strings.TrimRight(c.URL, "/"), cache: map[string]json.RawMessage{}}
	srv := httptest.NewServer(px)
	defer srv.Close()
	c.URL = srv.URL
	if err := core.New(pool, core.Config{Embed: c}).EmbedPending(ctx); err != nil {
		log.Fatal(err)
	}
	// the first pass asks the API, one prompt at a time as in production; the rest reads the cache
	px.times = nil
	slow := core.HintConfig{Wait: 20 * time.Second, Total: 30 * time.Second}
	head("by meaning")
	e.run(ctx, "(filling the cache)", core.Config{Embed: c, Hints: slow}, false)
	lat := slices.Clone(px.times)
	for _, d := range floats(*distances) {
		for _, m := range floats(*margins) {
			h := slow
			h.Distance, h.Margin = d, m
			e.run(ctx, fmt.Sprintf("distance %.2f margin %.2f", d, m), core.Config{Embed: c, Hints: h}, false)
		}
	}
	e.run(ctx, "defaults", core.Config{Embed: c, Hints: slow}, *verbose)
	if px.failed > 0 {
		log.Fatalf("%d requests to the embeddings API failed: the numbers are not valid", px.failed)
	}
	p50, p95 := quantiles(lat)
	fmt.Printf("\nembeddings API, one prompt: p50 %.0f ms, p95 %.0f ms, %d requests (--hint-wait must be above it)\n", p50, p95, len(lat))
}

func floats(list string) []float64 {
	var out []float64
	for _, x := range strings.Split(list, ",") {
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			log.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func open(ctx context.Context, url, schema string) (*pgxpool.Pool, error) {
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE; CREATE SCHEMA "+schema); err != nil {
		return nil, err
	}
	cfg, err := core.PoolConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	_, err = core.Migrate(ctx, pool)
	return pool, err
}

type eval struct {
	pool *pgxpool.Pool
	data dataset
	keys map[int64]string
	n    int
}

// baseline is what a session had before there were hints: the latest decisions, the same for
// every prompt.
func (e *eval) baseline(n int) {
	found, right := 0, 0
	last := e.data.Decisions[max(len(e.data.Decisions)-n, 0):]
	for _, q := range e.data.Questions {
		hit := false
		for _, d := range last {
			if slices.Contains(q.Want, d.Key) {
				hit = true
				right++
			}
		}
		if hit {
			found++
		}
	}
	fmt.Printf("\nbefore (the latest %d decisions, whatever the prompt): found %d/%d, to the point %d%%, empty 0/%d\n",
		n, found, len(e.data.Questions), 100*right/(len(last)*len(e.data.Questions)), len(e.data.Unrelated))
}

var shownRx = regexp.MustCompile(`(?m)^- #(\d+) \[`)

// ask sends one prompt in a session of its own and returns the decisions its block shows.
func (e *eval) ask(ctx context.Context, s *core.Service, p prompt) ([]string, time.Duration) {
	e.n++
	sid := fmt.Sprintf("eval-%d", e.n)
	// a session in the middle of its work, at the end of the feed
	if _, err := e.pool.Exec(ctx, `INSERT INTO sessions(id,user_key,user_name,agent,repo,task,goal,cursor_tx)
		VALUES ($1,$2,$3,'claude',$4,'main',$5,pg_snapshot_xmax(pg_current_snapshot()))`, sid, reader.Key(), reader.Name, repo, p.Goal); err != nil {
		log.Fatal(err)
	}
	t0 := time.Now()
	r, err := s.HandleEvent(ctx, api.Event{Type: api.Prompt, SessionID: sid, Actor: reader, Repo: repo, Task: "main", Text: p.Text})
	d := time.Since(t0)
	if err != nil {
		log.Fatal(err)
	}
	var keys []string
	for _, m := range shownRx.FindAllStringSubmatch(r.Context, -1) {
		id, _ := strconv.ParseInt(m[1], 10, 64)
		keys = append(keys, e.keys[id])
	}
	return keys, d
}

func (e *eval) run(ctx context.Context, name string, cfg core.Config, verbose bool) {
	s := core.New(e.pool, cfg)
	var times []time.Duration
	found, lines, right, empty := 0, 0, 0, 0
	for _, q := range e.data.Questions {
		got, d := e.ask(ctx, s, q)
		times = append(times, d)
		n := 0
		for _, k := range got {
			if slices.Contains(q.Want, k) {
				n++
			}
		}
		lines, right = lines+len(got), right+n
		if n > 0 {
			found++
		}
		if verbose {
			fmt.Printf("  %-5v %s -> %v, want %v\n", n > 0, q.Text, got, q.Want)
		}
	}
	for _, q := range e.data.Unrelated {
		got, d := e.ask(ctx, s, q)
		times = append(times, d)
		if len(got) == 0 {
			empty++
		} else if verbose {
			fmt.Printf("  noise %s -> %v\n", q.Text, got)
		}
	}
	point := "-"
	if lines > 0 {
		point = fmt.Sprintf("%d%% of %d", 100*right/lines, lines)
	}
	p50, p95 := quantiles(times)
	fmt.Printf("%-26s %12s %12s %10s %8.1f %8.1f\n", name, fmt.Sprintf("%d/%d", found, len(e.data.Questions)), point,
		fmt.Sprintf("%d/%d", empty, len(e.data.Unrelated)), p50, p95)
}

func quantiles(ds []time.Duration) (p50, p95 float64) {
	if len(ds) == 0 {
		return 0, 0
	}
	ds = slices.Clone(ds)
	slices.Sort(ds)
	at := func(p float64) float64 {
		return float64(ds[min(int(p*float64(len(ds))), len(ds)-1)].Microseconds()) / 1000
	}
	return at(0.5), at(0.95)
}

// proxy stands before the embeddings API and asks it once per text.
type proxy struct {
	upstream string
	mu       sync.Mutex
	cache    map[string]json.RawMessage
	times    []time.Duration
	failed   int
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var req struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	fail := func(err error) {
		p.failed++
		log.Printf("embeddings: %v", err)
		http.Error(w, "embeddings API failed", http.StatusBadGateway)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(err)
		return
	}
	var missing []string
	for _, t := range req.Input {
		if p.cache[t] == nil && !slices.Contains(missing, t) {
			missing = append(missing, t)
		}
	}
	type item struct {
		Index     int             `json:"index"`
		Embedding json.RawMessage `json:"embedding"`
	}
	type answer struct {
		Data []item `json:"data"`
	}
	if len(missing) > 0 {
		body, _ := json.Marshal(map[string]any{"model": req.Model, "input": missing})
		up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.upstream+"/embeddings", bytes.NewReader(body))
		if err != nil {
			fail(err)
			return
		}
		up.Header.Set("Content-Type", "application/json")
		up.Header.Set("Authorization", r.Header.Get("Authorization"))
		t0 := time.Now()
		resp, err := http.DefaultClient.Do(up)
		if err != nil {
			fail(err)
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		p.times = append(p.times, time.Since(t0))
		var a answer
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if err == nil {
			err = json.Unmarshal(raw, &a)
		}
		if err == nil && len(a.Data) != len(missing) {
			err = fmt.Errorf("%d vectors for %d texts", len(a.Data), len(missing))
		}
		if err != nil {
			fail(err)
			return
		}
		for _, d := range a.Data {
			if d.Index >= 0 && d.Index < len(missing) {
				p.cache[missing[d.Index]] = d.Embedding
			}
		}
	}
	var out answer
	for i, t := range req.Input {
		out.Data = append(out.Data, item{i, p.cache[t]})
	}
	_ = json.NewEncoder(w).Encode(out)
}
