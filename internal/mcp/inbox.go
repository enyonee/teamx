package mcp

import (
	"context"
	"fmt"
	"net/url"
	"strconv"

	"github.com/enyonee/teamx/internal/client"
	"github.com/enyonee/teamx/internal/core"
)

// Inbox reads the inbox of user for team_inbox and `teamx inbox`: what is open, cut short; with
// id one message in full; with history the latest messages in full. A server older than v0.4.1
// always sends the latest messages: the view says so.
func Inbox(ctx context.Context, c *client.Client, user string, id int64, history bool) (core.InboxView, error) {
	q := url.Values{"user": {user}}
	switch {
	case id != 0:
		q.Set("id", strconv.FormatInt(id, 10))
	case !history:
		q.Set("view", core.ViewOpen)
	}
	var out core.InboxView
	if err := c.Do(ctx, "GET", "/v1/inbox?"+q.Encode(), nil, &out); err != nil || out.View != "" || (history && id == 0) {
		return out, err
	}
	const old = "The teamx server is older than this client"
	if id == 0 {
		out.Note = old + ": it cannot list only what is open, so these are the latest messages."
		return out, nil
	}
	one := core.InboxView{View: core.ViewOne, ToMe: []core.InboxItem{}, FromMe: []core.InboxItem{}}
	for _, x := range out.ToMe {
		if x.ID == id {
			one.ToMe = append(one.ToMe, x)
		}
	}
	for _, x := range out.FromMe {
		if x.ID == id {
			one.FromMe = append(one.FromMe, x)
		}
	}
	if len(one.ToMe)+len(one.FromMe) == 0 {
		return one, fmt.Errorf("%s and sends only the latest messages: #%d is not among them", old, id)
	}
	return one, nil
}
