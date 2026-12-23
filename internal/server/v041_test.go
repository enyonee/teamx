package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/testpg"
)

// The version a client sends is kept with its session; one that sends none is unknown.
func TestClientVersionInNow(t *testing.T) {
	srv, _ := newTestServer(t, testpg.Pool(t))
	for sid, ver := range map[string]string{"new": "v0.4.1", "old": ""} {
		b, _ := json.Marshal(api.Event{Type: api.Prompt, SessionID: sid, Actor: wsBob, Repo: "r", Text: "go"})
		req, _ := http.NewRequest("POST", srv.URL+"/v1/events", strings.NewReader(string(b)))
		if ver != "" {
			req.Header.Set("X-Teamx-Version", ver)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatal(resp, err)
		}
		resp.Body.Close()
	}
	var now api.NowResponse
	getJSON(t, srv.URL, "/v1/now?repo=r", &now)
	got := map[string]string{}
	for _, x := range now.Sessions {
		got[x.Session] = x.ClientVersion
	}
	if got["new"] != "v0.4.1" || got["old"] != "unknown" {
		t.Fatalf("%v", got)
	}
}

// The inbox as older clients read it stays the whole list without a view.
func TestInboxViews(t *testing.T) {
	srv, _ := newTestServer(t, testpg.Pool(t))
	start(t, srv.URL, "bob-1", wsBob, "r", "main")
	var ar api.AskResponse
	postJSON(t, srv.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "q"}, &ar)
	postJSON(t, srv.URL, "/v1/reply", api.ReplyRequest{Actor: wsBob, QuestionID: ar.QuestionID, Answer: "a"}, nil)
	var whole map[string][]core.InboxItem
	getJSON(t, srv.URL, "/v1/inbox?user=bob@example.com", &whole)
	if len(whole) != 2 || len(whole["to_me"]) != 1 {
		t.Fatalf("%+v", whole)
	}
	var v core.InboxView
	getJSON(t, srv.URL, "/v1/inbox?user=bob@example.com&view=open", &v)
	if v.View != "open" || len(v.ToMe) != 0 {
		t.Fatalf("%+v", v)
	}
	getJSON(t, srv.URL, "/v1/inbox?user=bob@example.com&id=1", &v)
	if v.View != "one" || len(v.ToMe) != 1 {
		t.Fatalf("%+v", v)
	}
}

// A question pushed to the follower of a session stays with that session.
func TestPushedQuestionStays(t *testing.T) {
	pool := testpg.Pool(t)
	srv, svc := newTestServer(t, pool)
	start(t, srv.URL, "bob-topic", wsBob, "r", "main")
	start(t, srv.URL, "bob-last", wsBob, "other", "main")
	postJSON(t, srv.URL, "/v1/events", api.Event{Type: api.Prompt, SessionID: "bob-last", Actor: wsBob, Repo: "other", Text: "go"}, nil)
	c := dialWS(t, srv.URL, "user=bob@example.com&session=bob-topic")
	readFrame(t, c, 5*time.Second)
	postJSON(t, srv.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "q", Repo: "r"}, nil)
	if f := readFrame(t, c, 5*time.Second); len(f.ToMe) != 1 {
		t.Fatalf("%+v", f)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, "UPDATE inbox SET ts=now()-interval '1 hour'"); err != nil {
		t.Fatal(err)
	}
	box, err := svc.InboxFor(ctx, "bob@example.com", "")
	if err != nil || box["to_me"][0].TargetSession != "bob-topic" {
		t.Fatalf("%+v %v", box, err)
	}
}

// A question that waited before a follower connected stays with its session only when the
// follower says that it prints it (prints=1); one older than v0.4.1 keeps silent about it.
func TestFollowerFirstRead(t *testing.T) {
	ctx := context.Background()
	for _, x := range []struct {
		name, query, before, want string
		poll                      bool
	}{
		{"older", "", "", "bob-last", false},
		{"older, poll", "", "", "bob-last", true},
		// the first read itself addresses the question, and the change is pushed right after it
		{"older, no addressee yet", "", "UPDATE inbox SET target_session=NULL", "bob-last", false},
		{"prints", "&prints=1", "", "bob-topic", false},
		{"prints, poll", "&prints=1", "", "bob-topic", true},
	} {
		t.Run(x.name, func(t *testing.T) {
			pool := testpg.Pool(t)
			srv, svc := newTestServer(t, pool)
			start(t, srv.URL, "bob-topic", wsBob, "r", "main")
			start(t, srv.URL, "bob-last", wsBob, "other", "main")
			postJSON(t, srv.URL, "/v1/events", api.Event{Type: api.Prompt, SessionID: "bob-last", Actor: wsBob, Repo: "other", Text: "go"}, nil)
			postJSON(t, srv.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: "q", Repo: "r"}, nil)
			if x.before != "" {
				if _, err := pool.Exec(ctx, x.before); err != nil {
					t.Fatal(err)
				}
			}
			q := "user=bob@example.com&session=bob-topic" + x.query
			var toMe []core.InboxItem
			if x.poll {
				var box map[string][]core.InboxItem
				getJSON(t, srv.URL, "/v1/inbox?"+q, &box)
				toMe = box["to_me"]
			} else {
				toMe = readFrame(t, dialWS(t, srv.URL, q), 5*time.Second).ToMe
				time.Sleep(300 * time.Millisecond) // what is pushed meanwhile
			}
			if len(toMe) != 1 {
				t.Fatalf("%+v", toMe)
			}
			if _, err := pool.Exec(ctx, "UPDATE inbox SET ts=now()-interval '1 hour', routed_at=NULL"); err != nil {
				t.Fatal(err)
			}
			box, err := svc.InboxFor(ctx, "bob@example.com", "")
			if err != nil || box["to_me"][0].TargetSession != x.want {
				t.Fatalf("%+v %v", box, err)
			}
		})
	}
}

// A question passed to the operator does not wake the session that passed it on.
func TestPassedOnWakesNoOne(t *testing.T) {
	srv, _ := newTestServer(t, testpg.Pool(t))
	start(t, srv.URL, "bob-1", wsBob, "r", "main")
	ask := func(q string) (r api.AskResponse) {
		postJSON(t, srv.URL, "/v1/ask", api.AskRequest{Actor: wsAlice, ToUser: "bob@example.com", Question: q}, &r)
		return r
	}
	first := ask("first")
	postJSON(t, srv.URL, "/v1/events", api.Event{Type: api.Prompt, SessionID: "bob-1", Actor: wsBob, Repo: "r", Text: "go"}, nil)
	postJSON(t, srv.URL, "/v1/events", api.Event{Type: api.SessionEnd, SessionID: "bob-1", Actor: wsBob, Repo: "r"}, nil)
	start(t, srv.URL, "bob-2", wsBob, "r", "main")
	c := dialWS(t, srv.URL, "user=bob@example.com&session=bob-2")
	readFrame(t, c, 5*time.Second)
	postJSON(t, srv.URL, "/v1/reply", api.ReplyRequest{Actor: wsBob, QuestionID: first.QuestionID, SessionID: "bob-2", ToOperator: true}, nil)
	second := ask("second")
	if f := readFrame(t, c, 5*time.Second); len(f.ToMe) != 1 || f.ToMe[0].ID != second.QuestionID {
		t.Fatalf("pushed: %+v", f)
	}
	var box map[string][]core.InboxItem
	getJSON(t, srv.URL, "/v1/inbox?user=bob@example.com&session=bob-2", &box)
	if len(box["to_me"]) != 1 || box["to_me"][0].ID != second.QuestionID {
		t.Fatalf("polled: %+v", box["to_me"])
	}
}

func getJSON(t *testing.T, base, path string, out any) {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}
