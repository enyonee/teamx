package mcp

import (
	"context"
	"time"

	"github.com/enyonee/teamx/internal/api"
	"github.com/enyonee/teamx/internal/hook"
	"github.com/enyonee/teamx/internal/ident"
	"github.com/enyonee/teamx/internal/privacy"
)

// How often Announce looks for a session it has not named yet: often while the agent starts (the
// session is known from its first hook), then seldom; and how long it leaves a server alone that
// failed or does not know the endpoint. Variables for tests.
var (
	helloFast  = 2 * time.Second
	helloSlow  = 30 * time.Second
	helloRetry = 10 * time.Minute
)

// helloFastFor is how many looks are fast ones.
const helloFastFor = 60

// Announce tells the server which version this process runs, once per agent session it serves, so
// that `teamx versions` sees a process still running an old version after an update. It returns
// when ctx ends. A private session is not named; failures are silent, the tools do not need it.
func (s *Server) Announce(ctx context.Context) {
	told := ""
	for n := 0; ; n++ {
		wait := helloSlow
		if n < helloFastFor {
			wait = helloFast
		}
		if id := s.session(); id != "" && id != told && !s.private(id) {
			recorded, err := s.hello(ctx, id)
			switch {
			case err != nil:
				wait = helloRetry
			case recorded:
				told = id
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (s *Server) private(session string) bool {
	return hook.Disabled() || hook.WhyHere(s.Cwd, ident.Repo(s.Cwd)) != "" || privacy.SessionOn(session)
}

func (s *Server) hello(ctx context.Context, session string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out api.MCPHelloResponse
	err := s.Client.Do(ctx, "POST", "/v1/mcp", api.MCPHello{Actor: ident.Actor(s.Cwd, s.Agent), SessionID: session}, &out)
	return out.Recorded, err
}
