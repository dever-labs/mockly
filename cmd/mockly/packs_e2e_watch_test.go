package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestE2EWatchReloadDoesNotMoveASourceToAnotherServer: a --watch reload
// swaps the entries of running servers in place, so it may only be applied
// when every running server still belongs to the source it was started for.
//
// Two packs each run Redis on a port of their own; the first declared is the
// protocol's server in Config.Protocols, the other a server of its own in
// Config.PackServers. Swapping the two packs: entries changes nothing about
// what Mockly listens on, but which pack owns which server: applied in place
// (runServers' reloaders), the server started from pack a's block — a's
// port, a's settings — is handed pack b's mocks, and a's are served nowhere.
// For a protocol whose servers serve one source only, that needs a restart.
func TestE2EWatchReloadDoesNotMoveASourceToAnotherServer(t *testing.T) {
	ports := e2ePorts(t, 2)
	redis := exclusiveCases[1]
	f := newPackFixture(t, "packs:\n"+packEntry("team/a:1.0.0")+packEntry("team/b:1.0.0"))
	f.publishConfig("team/a:1.0.0", redis.localYAML(ports[0]))
	f.publishConfig("team/b:1.0.0", redis.packYAML(ports[1]))
	running := f.mustStart(pack.InstallOptions{})
	if r := running.Protocols.Redis; r == nil || r.Port != ports[0] || len(running.PackServers) != 1 || running.PackServers[0].Source != f.host+"/team/b" {
		t.Fatalf("setup: redis %+v, pack servers %+v", r, running.PackServers)
	}

	writeTestFile(t, f.cfgPath, strings.ReplaceAll("packs:\n"+packEntry("team/b:1.0.0")+packEntry("team/a:1.0.0"), "HOST", f.host))
	reloaded, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if r := reloaded.Protocols.Redis; r == nil || r.Port != ports[1] || len(reloaded.PackServers) != 1 || reloaded.PackServers[0].Source != f.host+"/team/a" {
		t.Fatalf("after the swap: redis %+v, pack servers %+v", r, reloaded.PackServers)
	}
	if why := restartNeeded(running, reloaded.Config); why == "" {
		t.Errorf("the reload would be applied in place: the Redis server on :%d, started for %s/team/a, would get the mocks of team/b (now Config.Protocols.Redis), and team/a's would be served nowhere",
			ports[0], f.host)
	}
}

// TestE2EWatchReloadDoesNotHandALocalServerToAPack: the owner of a server
// can change without anything about what Mockly listens on changing. A
// local Redis on port P is replaced by a pack's Redis on the same port with
// the same settings — only the mocks, and whose they are, differ. Applied in
// place the server started for the local config would serve the pack's
// entries as local ones (state, scenarios and capabilities keyed by the
// wrong source). (The swap test above changes ports too, so it is caught by
// the listen check even without the owner check; this one is not.)
func TestE2EWatchReloadDoesNotHandALocalServerToAPack(t *testing.T) {
	port := e2ePorts(t, 1)[0]
	redis := exclusiveCases[1]
	f := newPackFixture(t, "packs:\n"+packEntry("team/b:1.0.0"))
	f.publishConfig("team/b:1.0.0", "protocols:\n"+strings.ReplaceAll(redis.pack, "%d", fmt.Sprint(port)))
	f.mustRun(fetchCmd) // mockly.lock and the cache now hold team/b

	writeTestFile(t, f.cfgPath, "protocols:\n"+strings.ReplaceAll(redis.local, "%d", fmt.Sprint(port)))
	running, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, f.cfgPath, strings.ReplaceAll("packs:\n"+packEntry("team/b:1.0.0"), "HOST", f.host))
	reloaded, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if r := reloaded.Protocols.Redis; r == nil || r.Port != port || reloaded.PackProtocols["redis"] != f.host+"/team/b" {
		t.Fatalf("setup: redis %+v, declared by %q", r, reloaded.PackProtocols["redis"])
	}
	if a, b := listening(running.Config), listening(reloaded.Config); fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("setup: the listen set changes (%v -> %v), so this is not the same-port case", a, b)
	}
	why := restartNeeded(running.Config, reloaded.Config)
	if !strings.Contains(why, "protocols.redis (declared by pack)") {
		t.Fatalf("restartNeeded = %q: the local Redis server on :%d would be handed team/b's mocks in place", why, port)
	}
}
