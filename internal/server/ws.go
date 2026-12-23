package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/core"
)

// GET /v1/ws?user=&session=&prints=&topics=inbox,feed&repo=&last_id=
//
// A WebSocket that pushes what an inbox follower or a feed watcher would poll for:
//
//   - topic inbox (needs user; session and prints as in GET /v1/inbox): first a snapshot frame with what
//     GET /v1/inbox lists, then one frame per changed item (a new question, its answer, a new
//     addressee). After a reconnect the snapshot is the catch-up.
//   - topic feed (repo optional): with last_id, first the events after it (as GET /v1/feed
//     pages them), then each new event as it commits.
//
// Delivery between server processes rests on Postgres LISTEN/NOTIFY (see core/push.go): one
// listening connection per process, started with the first subscriber and closed some time
// after the last one leaves. The server pings every 25 s (load balancers close idle
// connections at 60 s), bounds every write, and drops a subscriber that does not keep up: it
// reconnects and catches up.

var (
	wsPingEvery  = 25 * time.Second
	wsWriteWait  = 5 * time.Second
	wsTouchEvery = time.Minute     // a session follower is recorded as following this often
	wsIdleListen = 2 * time.Minute // the listener stays this long after the last subscriber
	wsSendQueue  = 256             // frames queued per subscriber before it counts as slow
	wsMaxConns   = envInt("TEAMX_WS_MAX_CONNS", 2000)
	wsReadyWait  = 5 * time.Second // how long a new subscriber waits for LISTEN
)

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

type wsSub struct {
	user, session, repo string
	inbox, feed         bool
	prints              bool // the follower prints what the first snapshot lists (core.InboxFollowed)
	// silent: without prints, the items of the first snapshot (nil until it is read; under hub.mu)
	silent   map[int64]bool
	send     chan wsMsg
	resync   chan struct{}
	slow     chan struct{}
	slowOnce sync.Once
}

// wsMsg is a frame ready to write; feedID: the last feed event in it (0: none).
type wsMsg struct {
	b      []byte
	feedID int64
}

func (s *wsSub) kick() { s.slowOnce.Do(func() { close(s.slow) }) }

// enqueue hands a frame to the subscriber's writer; a full queue marks it slow (dropped).
func (s *wsSub) enqueue(m wsMsg) {
	select {
	case s.send <- m:
	default:
		s.kick()
	}
}

func (s *wsSub) wantResync() {
	select {
	case s.resync <- struct{}{}:
	default:
	}
}

// hub fans notifications out to this process's subscribers.
type hub struct {
	svc   *core.Service
	log   *slog.Logger
	conns atomic.Int64
	// wsSendQueue and wsWriteWait as they were when the hub was made
	sendQueue int
	writeWait time.Duration

	mu       sync.Mutex
	subs     map[*wsSub]struct{}
	byUser   map[string]map[*wsSub]struct{}
	feeds    map[*wsSub]struct{}
	running  bool          // the listener goroutine runs
	ready    chan struct{} // closed while LISTEN is in effect; replaced on reconnect
	idleStop *time.Timer
	stop     context.CancelFunc
	notes    chan core.PushNote
}

func newHub(svc *core.Service, log *slog.Logger) *hub {
	return &hub{svc: svc, log: log, sendQueue: wsSendQueue, writeWait: wsWriteWait, subs: map[*wsSub]struct{}{}, byUser: map[string]map[*wsSub]struct{}{},
		feeds: map[*wsSub]struct{}{}, ready: make(chan struct{})}
}

// add registers a subscriber and returns a channel closed once the listener hears (or nil
// with the hub's ready channel when it already does).
func (h *hub) add(s *wsSub) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subs[s] = struct{}{}
	if s.inbox {
		m := h.byUser[s.user]
		if m == nil {
			m = map[*wsSub]struct{}{}
			h.byUser[s.user] = m
		}
		m[s] = struct{}{}
	}
	if s.feed {
		h.feeds[s] = struct{}{}
	}
	if h.idleStop != nil {
		h.idleStop.Stop()
		h.idleStop = nil
	}
	if !h.running {
		h.running = true
		ctx, cancel := context.WithCancel(context.Background())
		h.stop = cancel
		h.notes = make(chan core.PushNote, 4096)
		go h.listen(ctx, h.notes)
		go h.dispatch(ctx, h.notes)
	}
	return h.ready
}

func (h *hub) remove(s *wsSub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, s)
	if m := h.byUser[s.user]; m != nil {
		delete(m, s)
		if len(m) == 0 {
			delete(h.byUser, s.user)
		}
	}
	delete(h.feeds, s)
	if len(h.subs) == 0 && h.running && h.idleStop == nil {
		h.idleStop = time.AfterFunc(wsIdleListen, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if len(h.subs) == 0 && h.running {
				h.stop()
				h.running = false
				h.ready = make(chan struct{})
			}
			h.idleStop = nil
		})
	}
}

// listen keeps one LISTEN connection, reconnecting at once and then with a growing pause.
// After a reconnect every subscriber catches up: notifications sent meanwhile are lost.
func (h *hub) listen(ctx context.Context, notes chan<- core.PushNote) {
	pause, first := 100*time.Millisecond, true
	for ctx.Err() == nil {
		started := time.Now()
		err := h.svc.Listen(ctx, func() {
			h.mu.Lock()
			if ctx.Err() != nil { // stopped meanwhile: a newer listener owns ready
				h.mu.Unlock()
				return
			}
			select {
			case <-h.ready:
			default:
				close(h.ready)
			}
			if !first {
				for s := range h.subs {
					s.wantResync()
				}
			}
			first = false
			h.mu.Unlock()
		}, func(n core.PushNote) {
			select {
			case notes <- n:
			default: // the dispatcher fell behind: everyone catches up instead
				h.resyncAll()
			}
		})
		if ctx.Err() != nil {
			return
		}
		h.mu.Lock()
		select {
		case <-h.ready:
			h.ready = make(chan struct{})
		default:
		}
		h.mu.Unlock()
		h.log.Warn("push: listen connection lost, reconnecting", "err", err)
		if time.Since(started) > time.Minute {
			pause = 100 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Second)
	}
}

func (h *hub) resyncAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		s.wantResync()
	}
}

// dispatch reads each notified row once and hands it to the subscribers it concerns.
func (h *hub) dispatch(ctx context.Context, notes <-chan core.PushNote) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-notes:
			h.deliver(ctx, n)
		}
	}
}

type wsTarget struct {
	s      *wsSub
	toMe   bool
	prints bool // the follower prints this item: the question stays with its session
}

func (h *hub) deliver(ctx context.Context, n core.PushNote) {
	switch n.T {
	case "i":
		h.mu.Lock()
		var ts []wsTarget
		for s := range h.byUser[n.To] {
			if s.session == "" || s.session == n.Target {
				ts = append(ts, wsTarget{s, true, s.prints || s.silent != nil && !s.silent[n.ID]})
			}
		}
		for s := range h.byUser[n.From] {
			if s.session == "" || s.session == n.FromSession {
				ts = append(ts, wsTarget{s, false, false})
			}
		}
		h.mu.Unlock()
		if len(ts) == 0 {
			return
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		// a question a follower gets stays with its session: recorded before the row is read, so
		// one that has just gone on to another session is not sent to this one as well
		var err error
		for _, t := range ts {
			if t.prints && t.s.session != "" && err == nil {
				err = h.svc.Woken(qctx, t.s.session, n.ID)
			}
		}
		var it core.InboxItem
		if err == nil {
			it, err = h.svc.InboxItemByID(qctx, n.ID)
		}
		cancel()
		if err != nil {
			h.log.Warn("push: inbox item unreadable", "id", n.ID, "err", err)
			for _, t := range ts {
				t.s.wantResync()
			}
			return
		}
		one := []core.InboxItem{it}
		toMe, _ := json.Marshal(core.PushFrame{Type: "inbox", ToMe: one})
		fromMe, _ := json.Marshal(core.PushFrame{Type: "inbox", FromMe: one})
		for _, t := range ts {
			if t.toMe && (it.ToOperatorAt != nil || t.s.session != "" && t.s.session != it.TargetSession) {
				continue // passed to the operator: nothing to wake up for
			}
			if t.toMe {
				t.s.enqueue(wsMsg{b: toMe})
			} else {
				t.s.enqueue(wsMsg{b: fromMe})
			}
		}
	case "f":
		h.mu.Lock()
		var ts []*wsSub
		for s := range h.feeds {
			if s.repo == "" || s.repo == n.Repo {
				ts = append(ts, s)
			}
		}
		h.mu.Unlock()
		if len(ts) == 0 {
			return
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		it, err := h.svc.FeedItemByID(qctx, n.ID)
		cancel()
		if err != nil {
			h.log.Warn("push: feed event unreadable", "id", n.ID, "err", err)
			for _, s := range ts {
				s.wantResync()
			}
			return
		}
		b, _ := json.Marshal(core.PushFrame{Type: "feed", Events: []core.FeedItem{it}})
		for _, s := range ts {
			s.enqueue(wsMsg{b: b, feedID: it.ID})
		}
	}
}

// serveWS is GET /v1/ws.
func (h *hub) serveWS(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	topics := map[string]bool{}
	for _, t := range strings.Split(q.Get("topics"), ",") {
		topics[strings.TrimSpace(t)] = true
	}
	if !topics["inbox"] && !topics["feed"] {
		topics["inbox"] = true
	}
	sub := &wsSub{session: strings.TrimSpace(q.Get("session")), repo: q.Get("repo"), prints: q.Get("prints") == "1",
		inbox: topics["inbox"], feed: topics["feed"],
		send: make(chan wsMsg, h.sendQueue), resync: make(chan struct{}, 1), slow: make(chan struct{})}
	lastID := int64(-1)
	if v := q.Get("last_id"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			lastID = n
		}
	}
	if sub.inbox {
		user := q.Get("user")
		if user == "" {
			writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: "user required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		key, err := h.svc.CanonUser(ctx, user)
		cancel()
		if err != nil {
			respond(w, h.log, nil, err)
			return
		}
		sub.user = key
	}
	if h.conns.Add(1) > int64(wsMaxConns) {
		h.conns.Add(-1)
		writeJSON(w, http.StatusServiceUnavailable, api.ErrorResponse{Error: "too many push connections"})
		return
	}
	defer h.conns.Add(-1)
	// a WebSocket outlives the server's read and write timeouts for plain requests
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4096)
	ctx := c.CloseRead(context.Background()) // the client sends nothing; this handles control frames

	ready := h.add(sub)
	defer h.remove(sub)
	select {
	case <-ready:
	case <-time.After(wsReadyWait):
		c.Close(websocket.StatusTryAgainLater, "push unavailable")
		return
	case <-ctx.Done():
		return
	}

	write := func(b []byte) bool {
		wctx, cancel := context.WithTimeout(ctx, h.writeWait)
		defer cancel()
		return c.Write(wctx, websocket.MessageText, b) == nil
	}
	catchUp := func() bool {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if sub.inbox {
			// what GET /v1/inbox lists; it also records the follower's poll
			list := h.svc.InboxFor
			if sub.prints {
				list = h.svc.InboxFollowed
			}
			box, err := list(qctx, sub.user, sub.session)
			if err != nil {
				if st := core.StatusOf(err); st < 500 {
					c.Close(websocket.StatusPolicyViolation, err.Error())
				} else {
					h.log.Warn("push: inbox snapshot failed", "err", err)
				}
				return false
			}
			h.mu.Lock()
			if sub.silent == nil {
				sub.silent = map[int64]bool{}
				for _, it := range box["to_me"] {
					sub.silent[it.ID] = true
				}
			}
			h.mu.Unlock()
			b, _ := json.Marshal(core.PushFrame{Type: "inbox", Snapshot: true, ToMe: box["to_me"], FromMe: box["from_me"]})
			if !write(b) {
				return false
			}
		}
		if sub.feed && lastID >= 0 {
			// events that committed while an older transaction elsewhere still runs are not
			// listed yet, and their notifications came before this subscription: wait for them.
			// Hidden is asked before the read: asked after it, an event that becomes visible in
			// between would be neither read nor waited for. Out of time, the connection closes and
			// the client comes back with its last_id; giving up here would lose the event.
			for {
				hidden, err := h.svc.FeedHidden(qctx, sub.repo, lastID)
				var evs []core.FeedItem
				if err == nil {
					evs, err = h.svc.Feed(qctx, sub.repo, lastID, 500)
				}
				if err != nil {
					h.log.Warn("push: feed catch-up failed", "err", err)
					return false
				}
				if len(evs) > 0 {
					b, _ := json.Marshal(core.PushFrame{Type: "feed", Events: evs})
					if !write(b) {
						return false
					}
					lastID = evs[len(evs)-1].ID
				}
				if len(evs) == 500 {
					continue
				}
				if !hidden {
					break
				}
				select {
				case <-qctx.Done():
					return false
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		return true
	}
	if !catchUp() {
		c.Close(websocket.StatusInternalError, "catch-up failed")
		return
	}
	go func() { // pings run beside the writer: a pong wait must not hold frames back
		t := time.NewTicker(wsPingEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(ctx, 2*h.writeWait)
				err := c.Ping(pctx)
				cancel()
				if err != nil {
					c.CloseNow()
					return
				}
			}
		}
	}()
	touch := time.NewTicker(wsTouchEvery)
	defer touch.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.slow:
			c.Close(websocket.StatusPolicyViolation, "client too slow")
			return
		case m := <-sub.send:
			if !write(m.b) {
				return
			}
			if m.feedID > 0 {
				lastID = max(lastID, m.feedID)
			}
		case <-sub.resync:
			if !catchUp() {
				c.Close(websocket.StatusInternalError, "catch-up failed")
				return
			}
		case <-touch.C:
			if sub.inbox {
				tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := h.svc.FollowTouch(tctx, sub.user, sub.session); err != nil && !errors.Is(err, context.Canceled) {
					h.log.Warn("push: follow touch failed", "err", err)
				}
				cancel()
			}
		}
	}
}
