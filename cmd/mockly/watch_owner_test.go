package main

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// A reload swaps the entries of running servers in place, so it is refused
// when a server would change hands: the same protocol on the same port, but
// declared by another source than the one the server was started for.
func TestReloadRefusedWhenAServerChangesHands(t *testing.T) {
	redis := func(port int) config.ProtocolsConfig {
		return config.ProtocolsConfig{Redis: &config.RedisConfig{Enabled: true, Port: port}}
	}
	local := &config.Config{Protocols: redis(6379)}
	fromPack := func(source string) *config.Config {
		return &config.Config{Protocols: redis(6379), PackProtocols: map[string]string{"redis": source}}
	}
	own := func(source string) *config.Config {
		return &config.Config{PackServers: []config.PackServer{{Source: source, Protocols: redis(6380)}}}
	}
	for name, tc := range map[string]struct {
		running, reloaded *config.Config
		want              string
	}{
		"local server taken over by a pack":  {local, fromPack("reg/team/a"), "protocols.redis (declared by pack)"},
		"pack's server taken over by local":  {fromPack("reg/team/a"), local, "protocols.redis (declared by pack)"},
		"pack's server taken over by a pack": {fromPack("reg/team/a"), fromPack("reg/team/b"), "protocols.redis (declared by pack)"},
		"own server taken over by a pack":    {own("reg/team/a"), own("reg/team/b"), "pack reg/team/a (own server): protocols.redis"},
		"same owners":                        {fromPack("reg/team/a"), fromPack("reg/team/a"), ""},
		"same own servers":                   {own("reg/team/a"), own("reg/team/a"), ""},
	} {
		why := restartNeeded(tc.running, tc.reloaded)
		if (tc.want == "") != (why == "") || !strings.Contains(why, tc.want) {
			t.Errorf("%s: restartNeeded = %q, want it to mention %q", name, why, tc.want)
		}
	}
	// A setting of a pack's own server is startup-only like any other.
	changed := own("reg/team/a")
	changed.PackServers[0].Protocols.Redis.Mode = "stateful"
	if why := restartNeeded(own("reg/team/a"), changed); !strings.Contains(why, "own server") {
		t.Errorf("a changed setting of a pack's own server: restartNeeded = %q", why)
	}
	// ... and its mocks are not.
	mocks := own("reg/team/a")
	mocks.PackServers[0].Protocols.Redis.Mocks = []config.RedisMock{{ID: "m"}}
	if why := restartNeeded(own("reg/team/a"), mocks); why != "" {
		t.Errorf("new mocks on a pack's own server: restartNeeded = %q, want a reload", why)
	}
}
