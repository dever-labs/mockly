package main

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestUnqualifiedRefLockedUnderAnotherDefaultHost is the regression test for
// MOCKLY_DEFAULT_REGISTRY_HOST and the lock: lock entries carry the resolved
// host, so a lock written with the variable set had no entry for the same
// unqualified ref read without it — and that run resolved the pack from the
// built-in default registry instead, without a word.
func TestUnqualifiedRefLockedUnderAnotherDefaultHost(t *testing.T) {
	const hostEnv = "MOCKLY_DEFAULT_REGISTRY_HOST"
	f := newPackFixture(t, "packs:\n  - ref: team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	t.Setenv(hostEnv, f.host)
	f.mustStart(pack.InstallOptions{})
	if e := f.locked("team/api"); e == nil {
		t.Fatalf("lock = %s, want team/api locked under %s", readFile(t, f.lockPath), f.host)
	}
	lock := readFile(t, f.lockPath)
	f.requests.Store(0)

	check := func(what, nowHost string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: succeeded, want the changed default registry refused", what)
		}
		for _, want := range []string{"team/api", nowHost, f.host, hostEnv, pack.LockFileName} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: err = %v, want it to mention %q", what, err, want)
			}
		}
	}

	// Another default registry (nothing listens there: a silent re-resolve
	// would fail on the network instead, or worse, succeed).
	t.Setenv(hostEnv, "127.0.0.1:1")
	_, err := f.start(pack.InstallOptions{})
	check("start", "127.0.0.1:1", err)
	_, err = f.start(pack.InstallOptions{Mode: pack.ModeFrozen})
	check("start --frozen-lockfile", "127.0.0.1:1", err)
	_, err = testReload(t, f.cfgPath, false)
	check("reload", "127.0.0.1:1", err)
	check("fetch", "127.0.0.1:1", f.run(fetchCmd))

	// The variable not set at all: the built-in default.
	t.Setenv(hostEnv, "")
	_, err = f.start(pack.InstallOptions{Mode: pack.ModeFrozen})
	check("start --frozen-lockfile, variable unset", pack.DefaultRegistryHost, err)
	if !strings.Contains(err.Error(), "built-in default") {
		t.Fatalf("err = %v, want it to say the built-in default is in use", err)
	}

	if n := f.requests.Load(); n != 0 {
		t.Fatalf("%d registry request(s) made", n)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("mockly.lock was rewritten:\n%s", got)
	}

	// Writing the host in the ref, as the error suggests, works whatever the
	// default is — and so does setting the variable back.
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:^1.0.0\n")
	f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: team/api:^1.0.0\n")
	t.Setenv(hostEnv, f.host)
	f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})

	// A ref that names another host itself is a different pack, not a
	// changed default: it is resolved from where it says.
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: 127.0.0.1:1/team/api:^1.0.0\n")
	if _, err := f.start(pack.InstallOptions{}); err == nil || strings.Contains(err.Error(), hostEnv) {
		t.Fatalf("explicit other host: err = %v, want an ordinary fetch failure", err)
	}
}
