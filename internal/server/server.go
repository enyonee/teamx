// Package server exposes the core service as a JSON HTTP API. No UI, no authentication:
// run it on an internal network only.
package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
	"github.com/enyonee/teamx/internal/update"
)

// Version is the server build version reported by GET /health; main sets it.
var Version = "dev"

// MinClient is the lowest client version the server takes without asking for an update
// (TEAMX_MIN_CLIENT; "" for none): a client below it is told the update is required and
// `teamx doctor` reports it. main sets it.
var MinClient = ""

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
//	GET  /v1/versions  the teamx version of every teammate's clients against the server's
//	POST /v1/mcp       an MCP process names the agent session it serves (its version: the header)
//	POST /v1/ask       ask a teammate
//	POST /v1/reply     answer a question
//	POST /v1/announce  one message for information to the whole team
//	POST /v1/remember  record a decision / finding / lesson
//	POST /v1/knowledge edit, hide or restore a decision
//	GET  /v1/knowledge ?id=N  a decision with its history; ?repo=  the latest changes
//	GET  /v1/search    ?q=&repo=&limit=  full-text search over decisions and session summaries
//	GET  /v1/inbox     ?user=[&session=]  questions to and from a user (session: only what wakes it);
//	                   ?view=open: only what is open, cut short; ?id=N: one message in full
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
		h := map[string]any{"ok": true, "version": Version}
		if update.Release(MinClient) {
			h["min_client"] = MinClient
		}
		writeJSON(w, http.StatusOK, h)
	})
	mux.HandleFunc("POST /v1/events", post(log, func(ctx context.Context, ev api.Event) (api.EventResponse, error) {
		out, err := svc.HandleEvent(ctx, ev)
		if err == nil && ev.Type == api.SessionStart {
			out = withUpgrade(out, ev.Actor.Agent, upgradeNotice(clientVersion(ctx), publicURL(ctx)))
		}
		if err == nil && (ev.Type == api.SessionStart || ev.Type == api.Prompt) {
			out.ClientUpdate = clientUpdate(clientVersion(ctx))
		}
		return out, err
	}))
	// MCP processes before v0.5.1 do not name their session by themselves (POST /v1/mcp): their
	// version comes from the tools that write
	mux.HandleFunc("POST /v1/ask", post(log, fromMCP(svc, log, svc.Ask, func(r api.AskRequest) (api.Actor, string) { return r.Actor, r.SessionID })))
	mux.HandleFunc("POST /v1/reply", post(log, fromMCP(svc, log, svc.Reply, func(r api.ReplyRequest) (api.Actor, string) { return r.Actor, r.SessionID })))
	mux.HandleFunc("POST /v1/announce", post(log, fromMCP(svc, log, svc.Announce, func(r api.AnnounceRequest) (api.Actor, string) { return r.Actor, r.SessionID })))
	mux.HandleFunc("POST /v1/remember", post(log, fromMCP(svc, log, svc.Remember, func(r api.RememberRequest) (api.Actor, string) { return r.Actor, r.SessionID })))
	mux.HandleFunc("POST /v1/knowledge", post(log, fromMCP(svc, log, svc.Revise, func(r api.ReviseRequest) (api.Actor, string) { return r.Actor, r.SessionID })))
	mux.HandleFunc("POST /v1/mcp", post(log, func(ctx context.Context, r api.MCPHello) (api.MCPHelloResponse, error) {
		ok, err := svc.SawMCP(ctx, r.Actor, r.SessionID)
		return api.MCPHelloResponse{Recorded: ok}, err
	}))
	mux.HandleFunc("GET /v1/versions", func(w http.ResponseWriter, r *http.Request) {
		out, err := svc.Versions(r.Context(), Version)
		respond(w, log, out, err)
	})
	mux.HandleFunc("GET /v1/knowledge", func(w http.ResponseWriter, r *http.Request) {
		var id int64
		if v := r.URL.Query().Get("id"); v != "" {
			var err error
			if id, err = strconv.ParseInt(v, 10, 64); err != nil || id <= 0 {
				writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: "id must be the number of a decision"})
				return
			}
		}
		out, err := svc.History(r.Context(), id, r.URL.Query().Get("repo"))
		respond(w, log, out, err)
	})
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
		if v := r.URL.Query().Get("id"); v != "" {
			id, _ := strconv.ParseInt(v, 10, 64)
			out, err := svc.InboxItemOf(r.Context(), user, id)
			respond(w, log, out, err)
			return
		}
		if r.URL.Query().Get("view") == core.ViewOpen {
			out, err := svc.InboxOpen(r.Context(), user)
			respond(w, log, out, err)
			return
		}
		// session: the poll of that session's inbox follower, which lists only what wakes it
		// (prints: see core.InboxFollowed)
		list := svc.InboxFor
		if r.URL.Query().Get("prints") == "1" {
			list = svc.InboxFollowed
		}
		out, err := list(r.Context(), user, r.URL.Query().Get("session"))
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
	mux.HandleFunc("GET /v1/stats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		d, err := core.ParseSince(cmp.Or(q.Get("since"), "7d"))
		if err != nil {
			respond(w, log, nil, err)
			return
		}
		out, err := svc.Stats(r.Context(), d, q.Get("user"))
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
		ctx = context.WithValue(ctx, requestKey{}, r)
		ctx = core.WithClientVersion(ctx, clientVersion(ctx))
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

// fromMCP records the version of the MCP process a tool's request comes from; who names its actor
// and session. The request does not depend on it.
func fromMCP[Req, Resp any](svc *core.Service, log *slog.Logger, fn func(context.Context, Req) (Resp, error),
	who func(Req) (api.Actor, string)) func(context.Context, Req) (Resp, error) {
	return func(ctx context.Context, req Req) (Resp, error) {
		if a, session := who(req); session != "" {
			if _, err := svc.SawMCP(ctx, a, session); err != nil {
				log.Warn("MCP version not recorded", "err", err)
			}
		}
		return fn(ctx, req)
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

// requestKey keeps the request in its context for what the handlers pass on (client version,
// public URL).
type requestKey struct{}

// versionHeader is client.VersionHeader (the server does not import the client package).
const versionHeader = "X-Teamx-Version"

// clientVersion is the version the client sent: "" for clients before v0.3.1, which send none.
func clientVersion(ctx context.Context) string {
	if r, ok := ctx.Value(requestKey{}).(*http.Request); ok {
		return strings.TrimSpace(r.Header.Get(versionHeader))
	}
	return ""
}

var hostRe = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]{1,255}$`)

// publicURL is the server's URL as the client reached it (behind a proxy, its
// X-Forwarded-Proto/-Host); "" when it cannot be told.
func publicURL(ctx context.Context) string {
	r, ok := ctx.Value(requestKey{}).(*http.Request)
	if !ok {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])); p == "http" || p == "https" {
		scheme = p
	}
	host := r.Host
	if h := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); h != "" {
		host = h
	}
	if !hostRe.MatchString(host) {
		return ""
	}
	return scheme + "://" + host
}

// upgradeNotice is the one line that tells the person at an outdated client to update: a
// client that sends its version and is older than the server updates with `teamx update`
// (and does so on its own unless turned off); a client that sends no version is older than
// v0.3.1 and has no update command, so it gets the installer. "" for an up-to-date client and
// for a development server.
func upgradeNotice(clientVer, url string) string {
	if !update.Release(Version) {
		return ""
	}
	switch {
	case clientVer == "":
		cmd := "curl -fsSL https://raw.githubusercontent.com/" + update.Repo + "/main/install.sh | TEAMX_URL=" + url + " sh"
		if url == "" {
			cmd = "curl -fsSL https://raw.githubusercontent.com/" + update.Repo + "/main/install.sh | TEAMX_URL=<server URL> sh"
		}
		return "teamx: доступна " + Version + " — обнови: " + cmd + " (Windows: install.ps1)"
	case update.Release(clientVer) && update.Compare(clientVer, Version) < 0:
		return "teamx: доступна " + Version + " — обнови: teamx update"
	}
	return ""
}

// clientUpdate is the advice to a client of version clientVer: update now to the server's
// version when the client is older (required when it is below MinClient). nil for an
// up-to-date client, a client that sends no version or a development build on either side.
func clientUpdate(clientVer string) *api.ClientUpdate {
	if !update.Release(Version) || !update.Release(clientVer) || update.Compare(clientVer, Version) >= 0 {
		return nil
	}
	return &api.ClientUpdate{Version: Version,
		Required: update.Release(MinClient) && update.Compare(clientVer, MinClient) < 0}
}

// withUpgrade adds the upgrade line for the person: as the notice the agent shows to the
// person and not to the model (Claude Code, Codex), so the agent never runs the command; an
// agent that shows no notices (Hermes) gets a line in the context that names no command: the
// model reads it and could run one.
func withUpgrade(out api.EventResponse, agent, line string) api.EventResponse {
	if line == "" {
		return out
	}
	if agent == "hermes" {
		note := "teamx: доступна " + Version + " — попроси человека обновить клиент (см. README)"
		if strings.TrimSpace(out.Context) == "" {
			out.Context = note
		} else {
			out.Context += "\n\n" + note
		}
		return out
	}
	if out.Notice == "" {
		out.Notice = line
	} else {
		out.Notice += "\n" + line
	}
	return out
}
