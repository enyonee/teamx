// Package server exposes the core service as a JSON HTTP API. No UI, no authentication:
// run it on an internal network only.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
)

// Version is the server build version reported by GET /health; main sets it.
var Version = "dev"

const (
	maxBody = 2 << 20
	// requestTimeout bounds every request's database work; the hook client gives up sooner.
	requestTimeout = 15 * time.Second
)

// Handler returns the HTTP API:
//
//	GET  /health
//	POST /v1/events    neutral agent event -> context to inject
//	GET  /v1/now       ?repo=&task=  session cards
//	GET  /v1/people    known teammates
//	POST /v1/ask       ask a teammate
//	POST /v1/reply     answer a question
//	POST /v1/remember  record a decision / finding / lesson
//	GET  /v1/search    ?q=&repo=&limit=  full-text search over decisions and session summaries
//	GET  /v1/inbox     ?user=[&session=]  questions to and from a user (session: only what wakes it)
//	GET  /v1/feed      ?repo=&since_id=&limit=  events after a cursor; ?tail=N: the newest N
//	GET  /v1/handoff   ?repo=&task=  what closed sessions left for the next one on a task
//	GET  /v1/standup   ?since=24h&repo=&user=  per person: sessions, decisions, questions
//	POST /v1/precheck  files about to be edited -> teammates' live sessions that changed them
//	GET  /v1/ws        ?user=&session=&topics=inbox,feed&repo=&last_id=  WebSocket push (see ws.go)
func Handler(svc *core.Service, ping func(context.Context) error, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := ping(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, api.ErrorResponse{Error: "database unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
	})
	mux.HandleFunc("POST /v1/events", post(log, svc.HandleEvent))
	mux.HandleFunc("POST /v1/ask", post(log, svc.Ask))
	mux.HandleFunc("POST /v1/reply", post(log, svc.Reply))
	mux.HandleFunc("POST /v1/remember", post(log, svc.Remember))
	mux.HandleFunc("POST /v1/precheck", post(log, svc.Precheck))
	mux.HandleFunc("GET /v1/now", func(w http.ResponseWriter, r *http.Request) {
		out, err := svc.Now(r.Context(), r.URL.Query().Get("repo"), r.URL.Query().Get("task"))
		respond(w, log, out, err)
	})
	mux.HandleFunc("GET /v1/people", func(w http.ResponseWriter, r *http.Request) {
		out, err := svc.People(r.Context())
		if out == nil {
			out = []api.Person{}
		}
		respond(w, log, map[string]any{"people": out}, err)
	})
	mux.HandleFunc("GET /v1/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		out, err := svc.Search(r.Context(), q.Get("q"), q.Get("repo"), limit)
		respond(w, log, out, err)
	})
	mux.HandleFunc("GET /v1/inbox", func(w http.ResponseWriter, r *http.Request) {
		user := r.URL.Query().Get("user")
		if user == "" {
			writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: "user required"})
			return
		}
		// session: the poll of that session's inbox follower, which lists only what wakes it
		out, err := svc.InboxFor(r.Context(), user, r.URL.Query().Get("session"))
		respond(w, log, out, err)
	})
	mux.HandleFunc("GET /v1/handoff", func(w http.ResponseWriter, r *http.Request) {
		out, err := svc.Handoffs(r.Context(), r.URL.Query().Get("repo"), r.URL.Query().Get("task"))
		respond(w, log, out, err)
	})
	mux.HandleFunc("GET /v1/feed", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if t := q.Get("tail"); t != "" {
			n, _ := strconv.Atoi(t)
			out, err := svc.FeedTail(r.Context(), q.Get("repo"), n)
			respond(w, log, map[string]any{"events": out}, err)
			return
		}
		since, _ := strconv.ParseInt(q.Get("since_id"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit == 0 {
			limit = 100
		}
		out, err := svc.Feed(r.Context(), q.Get("repo"), since, limit)
		respond(w, log, map[string]any{"events": out}, err)
	})
	mux.HandleFunc("GET /v1/standup", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		d, err := core.ParseSince(q.Get("since"))
		if err != nil {
			respond(w, log, nil, err)
			return
		}
		out, err := svc.Standup(r.Context(), d, q.Get("repo"), q.Get("user"))
		respond(w, log, out, err)
	})
	push := newHub(svc, log)
	mux.HandleFunc("GET /v1/ws", push.serveWS)
	return withTimeout(mux)
}

// withTimeout cancels a request's context (and so its queries) after requestTimeout; a
// WebSocket (GET /v1/ws) bounds its own work.
func withTimeout(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/ws" {
			h.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}

func post[Req, Resp any](log *slog.Logger, fn func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		if err := dec.Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeJSON(w, http.StatusRequestEntityTooLarge, api.ErrorResponse{Error: "request body too large"})
				return
			}
			if errors.Is(err, io.EOF) {
				err = errors.New("empty body")
			}
			writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: "invalid JSON: " + err.Error()})
			return
		}
		out, err := fn(r.Context(), req)
		respond(w, log, out, err)
	}
}

func respond(w http.ResponseWriter, log *slog.Logger, out any, err error) {
	if err != nil {
		status := core.StatusOf(err)
		msg := err.Error()
		if status >= 500 {
			log.Error("request failed", "err", err)
			msg = "internal error"
		}
		writeJSON(w, status, api.ErrorResponse{Error: msg})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
