package pack

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// TestCheckLockedHostSkipsEntriesOfOtherDeclaredPacks: the same
// namespace/name declared from a named registry and, unqualified, from the
// default one are two packs. The named one's lock entry is not a stale pin of
// the unqualified ref — treating it as one refused the fetch, and the error's
// advice (remove the entry) un-pinned the other pack.
func TestCheckLockedHostSkipsEntriesOfOtherDeclaredPacks(t *testing.T) {
	t.Setenv(defaultHostEnv, "default.example")
	parse := func(refs ...string) []Spec {
		t.Helper()
		in := make([]config.PackSpec, len(refs))
		for i, r := range refs {
			in[i] = config.PackSpec{Ref: r}
		}
		specs, err := ParseSpecs(in)
		if err != nil {
			t.Fatal(err)
		}
		return specs
	}
	check := func(lock *LockFile, specs []Spec) error {
		for _, s := range specs {
			if err := checkLockedHost(lock, s, specs); err != nil {
				return err
			}
		}
		return nil
	}

	both := parse("host1.example/acme/p:1.0.0", "acme/p:1.0.0")
	lock := &LockFile{Version: LockVersion, Packs: []LockEntry{{Ref: "host1.example/acme/p", Tag: "1.0.0", ResolvedTag: "1.0.0"}}}
	if err := check(lock, both); err != nil {
		t.Fatalf("both declared, only the named one locked yet: %v", err)
	}

	// The entry is still a stale pin when nothing else declares it …
	err := check(lock, parse("acme/p:1.0.0"))
	if err == nil || !strings.Contains(err.Error(), "host1.example") {
		t.Fatalf("only the unqualified ref declared: err = %v, want the changed default refused", err)
	}

	// … and an entry under an old default host is one even next to a
	// claimed entry.
	lock.Packs = append(lock.Packs, LockEntry{Ref: "old.example/acme/p", Tag: "1.0.0", ResolvedTag: "1.0.0"})
	err = check(lock, both)
	if err == nil || !strings.Contains(err.Error(), "pins it from old.example") {
		t.Fatalf("stale entry next to a claimed one: err = %v, want old.example reported", err)
	}
}
