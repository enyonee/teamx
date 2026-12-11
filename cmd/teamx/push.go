package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/enyonee/teamx/internal/core"
)

// The inbox follower and teamx watch take news over the server's WebSocket (GET /v1/ws): the
// server pushes a question or an answer as it commits instead of being asked every few
// seconds. A dropped connection is opened again at once, then twice more within a second; the
// server sends what was missed (the inbox snapshot, feed events after the last one seen).
// After pushMaxFails failed connects in a row, or with a server without /v1/ws, the command
// polls as before and tries the WebSocket again after pushRetry. TEAMX_PUSH=0 turns it off.

var (
	pushBackoff  = []time.Duration{0, 250 * time.Millisecond, 500 * time.Millisecond}
	pushMaxFails = len(pushBackoff)
	pushRetry    = time.Minute
	pushDialWait = 5 * time.Second
	pushPing     = 25 * time.Second
)

// pushOff reports whether TEAMX_PUSH turns the WebSocket off.
func pushOff() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TEAMX_PUSH"))) {
	case "0", "off", "false", "no":
		return true
	}
	return false
}

// errNoPush: the server answered without a WebSocket (an older server, or no room for one).
var errNoPush = errors.New("server has no push endpoint")

// pushDial opens GET /v1/ws with query q.
func (x *cli) pushDial(ctx context.Context, q url.Values) (*websocket.Conn, error) {
	u := x.c.URL + "/v1/ws?" + q.Encode()
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + strings.TrimPrefix(u, "https://")
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + strings.TrimPrefix(u, "http://")
	}
	dctx, cancel := context.WithTimeout(ctx, pushDialWait)
	defer cancel()
	hc := x.c.HTTP
	if hc == nil || hc.Timeout != 0 {
		hc = &http.Client{}
	}
	c, resp, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPClient: hc,
		CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		if resp != nil { // the server answered without upgrading: an older server, or it refuses push now
			return nil, errNoPush
		}
		return nil, err
	}
	c.SetReadLimit(32 << 20)
	return c, nil
}

// pushRead reads frames into frames until the connection fails or ctx ends; it pings the
// server so that a dead connection is noticed.
func pushRead(ctx context.Context, c *websocket.Conn, frames chan<- core.PushFrame) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(pushPing)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := c.Ping(pctx)
				pcancel()
				if err != nil {
					c.CloseNow()
					return
				}
			}
		}
	}()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return err
		}
		var f core.PushFrame
		if json.Unmarshal(b, &f) != nil {
			continue
		}
		select {
		case frames <- f:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pushLoop holds the WebSocket opened with query() (asked again on every connect), calling on
// for each frame and tick every tickEvery. It returns true when on or tick says stop or ctx
// ends, false when the caller should poll: the server has no /v1/ws, or pushMaxFails connects
// in a row failed.
func (x *cli) pushLoop(ctx context.Context, query func() url.Values, on func(core.PushFrame) bool,
	tickEvery time.Duration, tick func() bool) bool {
	fails := 0
	for {
		if ctx.Err() != nil {
			return true
		}
		c, err := x.pushDial(ctx, query())
		if err != nil {
			if ctx.Err() != nil {
				return true
			}
			fails++
			if errors.Is(err, errNoPush) || fails >= pushMaxFails {
				return false
			}
			select {
			case <-ctx.Done():
				return true
			case <-time.After(pushBackoff[fails]):
			}
			continue
		}
		stop, healthy := x.pushServe(ctx, c, on, tickEvery, tick)
		c.CloseNow()
		if stop {
			return true
		}
		if healthy {
			fails = 0
			continue // reconnect at once
		}
		fails++
		if fails >= pushMaxFails {
			return false
		}
		select {
		case <-ctx.Done():
			return true
		case <-time.After(pushBackoff[fails]):
		}
	}
}

// pushServe runs one connection: stop says the caller is done; healthy that the connection
// delivered its catch-up and ended without an error status from the server (a refusal, such as
// a session of another person, or a server error, counts as a failed connect).
func (x *cli) pushServe(ctx context.Context, c *websocket.Conn, on func(core.PushFrame) bool,
	tickEvery time.Duration, tick func() bool) (stop, healthy bool) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	frames := make(chan core.PushFrame, 16)
	errc := make(chan error, 1)
	go func() { errc <- pushRead(cctx, c, frames) }()
	t := time.NewTicker(max(tickEvery, 100*time.Millisecond))
	defer t.Stop()
	got := false
	for {
		select {
		case <-ctx.Done():
			c.Close(websocket.StatusNormalClosure, "")
			return true, true
		case f := <-frames:
			got = true
			if on(f) {
				c.Close(websocket.StatusNormalClosure, "")
				return true, true
			}
		case <-t.C:
			if tick != nil && tick() {
				c.Close(websocket.StatusNormalClosure, "")
				return true, true
			}
		case err := <-errc:
			// drain what was read before the failure
			for {
				select {
				case f := <-frames:
					got = true
					if on(f) {
						return true, true
					}
				default:
					st := websocket.CloseStatus(err)
					refused := st == websocket.StatusInternalError || st == websocket.StatusTryAgainLater ||
						(st == websocket.StatusPolicyViolation && !strings.Contains(err.Error(), "too slow"))
					return ctx.Err() != nil, got && !refused
				}
			}
		}
	}
}
