package core

import (
	"testing"

	"github.com/enyonee/teamx/internal/api"
)

func TestVersionState(t *testing.T) {
	for _, x := range []struct {
		server, client string
		mcp            []string
		want           string
	}{
		{"v0.5.1", "v0.5.1", nil, api.VersionMCPUnknown},
		{"v0.5.1", "v0.5.1", []string{"v0.5.1"}, api.VersionCurrent},
		{"v0.5.1", "v0.6.0", []string{"v0.6.0"}, api.VersionCurrent},
		{"v0.5.1", "v0.6.0", []string{"v0.5.1"}, api.VersionRestart},
		{"v0.5.1", "v0.5.1", []string{"v0.5.1", "v0.5.0"}, api.VersionRestart},
		{"v0.5.1", "v0.5.1", []string{""}, api.VersionRestart},
		{"v0.5.1", "v0.5.1", []string{"dev", "v0.5.0"}, api.VersionRestart},
		{"v0.5.1", "v0.5.1", []string{"dev"}, api.VersionDevelopment},
		{"v0.5.1", "v0.5.0", []string{"v0.3.8"}, api.VersionOutdated},
		{"v0.5.1", "dev", []string{"v0.3.8"}, api.VersionDevelopment},
		{"dev", "v0.5.0", nil, api.VersionDevelopment},
		{"dev", "", nil, api.VersionNoData},
		{"v0.5.1", "", []string{"v0.5.1"}, api.VersionNoData},
	} {
		r := clientRow{VersionRow: api.VersionRow{ClientVersion: x.client, MCPVersions: x.mcp}}
		if r.judge(x.server, nil); r.State != x.want {
			t.Errorf("%+v: %s", x, r.State)
		}
	}
}
