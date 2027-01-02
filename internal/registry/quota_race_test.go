package registry_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// racingPublishes publishes every ref at once, with the pack locks of names
// held until all of the uploads have arrived in full — so every one of them
// has passed the quota check made before the body is read, and the only
// thing left to stop one is the check made again under the pack lock. It
// returns each publish's status and message, in the order of refs.
func racingPublishes(t *testing.T, s *testServer, names []string, refs []pack.Reference) (statuses []int, msgs []string) {
	t.Helper()
	tarballs := make([][]byte, len(refs))
	var total int64
	for i, ref := range refs {
		tarballs[i] = buildPack(t, ref, "v-"+ref.Tag+"-"+ref.Name, "d")
		total += int64(len(tarballs[i]))
	}
	var unlocks []func()
	for _, name := range names {
		unlocks = append(unlocks, s.srv.LockPack(name))
	}
	unlocked := false
	unlockAll := func() {
		if !unlocked {
			unlocked = true
			for _, u := range unlocks {
				u()
			}
		}
	}
	t.Cleanup(unlockAll)

	type answer struct {
		status int
		msg    string
	}
	done := make([]chan answer, len(refs))
	for i, ref := range refs {
		done[i] = make(chan answer, 1)
		go func() {
			// publishStatus may call t.Fatalf, which must not run off the
			// test goroutine: report through the channel instead.
			_, created, err := s.client(adminToken).Publish(t.Context(), ref, tarballs[i])
			a := answer{status: http.StatusCreated}
			if err != nil {
				a = answer{status: -1, msg: err.Error()}
				var se *pack.StatusError
				if errors.As(err, &se) {
					a = answer{status: se.Status, msg: se.Detail}
				}
			} else if !created {
				a.status = http.StatusOK
			}
			done[i] <- a
		}()
	}
	waitFor(t, "every upload to have arrived in full", func() bool {
		entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging"))
		var got int64
		n := 0
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "upload-") {
				continue
			}
			if fi, err := e.Info(); err == nil {
				got += fi.Size()
				n++
			}
		}
		return n == len(refs) && got == total
	})
	for i := range done {
		select {
		case a := <-done[i]:
			t.Fatalf("%s was answered (%d %s) while its pack was locked", refs[i], a.status, a.msg)
		default:
		}
	}
	unlockAll()
	for i := range done {
		select {
		case a := <-done[i]:
			statuses = append(statuses, a.status)
			msgs = append(msgs, a.msg)
		case <-time.After(30 * time.Second):
			t.Fatalf("%s was never answered", refs[i])
		}
	}
	return statuses, msgs
}

// oneWinner checks that exactly one of the racing publishes was stored and
// every other was refused with wantStatus and a message containing want. It
// returns the index of the one stored.
func oneWinner(t *testing.T, refs []pack.Reference, statuses []int, msgs []string, wantStatus int, want string) int {
	t.Helper()
	winner := -1
	for i := range refs {
		switch {
		case statuses[i] == http.StatusCreated:
			if winner >= 0 {
				t.Fatalf("both %s and %s were stored", refs[winner], refs[i])
			}
			winner = i
		case statuses[i] != wantStatus || !strings.Contains(msgs[i], want):
			t.Fatalf("%s: %d %q, want 201, or %d saying %q", refs[i], statuses[i], msgs[i], wantStatus, want)
		}
	}
	if winner < 0 {
		t.Fatalf("no publish was stored: %v %q", statuses, msgs)
	}
	return winner
}

// TestQuotaIsRecheckedUnderThePackLock: the version cap and the namespace
// quota are looked at before an upload is read, but only decided once the
// upload is stored, under the pack's lock — two publishes that both passed
// the first look must not both be stored.
func TestQuotaIsRecheckedUnderThePackLock(t *testing.T) {
	t.Run("max_versions_per_pack", func(t *testing.T) {
		s := newServer(t, func(c *registry.Config) { c.MaxVersionsPerPack = 1 })
		refs := []pack.Reference{s.ref("team/a:1.0.0"), s.ref("team/a:1.0.1")}
		statuses, msgs := racingPublishes(t, s, []string{"team/a"}, refs)
		oneWinner(t, refs, statuses, msgs, http.StatusBadRequest, "too many versions")
		if got := indexTags(t, s, "team/a"); len(got) != 1 {
			t.Fatalf("index after two racing publishes to a pack capped at one version: %v", got)
		}
		_, metrics := s.get("/metrics", "")
		if got := metricValue(string(metrics), `mockly_registry_publishes_total{result="quota"}`); got != 1 {
			t.Errorf(`publishes_total{result="quota"} = %v, want 1`, got)
		}
	})

	t.Run("max_namespace_bytes", func(t *testing.T) {
		probe := newServer(t, nil)
		size := int64(len(buildPack(t, probe.ref("team/a:1.0.0"), "v-1.0.0-a", "d")))
		// Room for one pack, not two. Different packs, so different locks:
		// the namespace's usage is what they race for.
		s := newServer(t, func(c *registry.Config) { c.MaxNamespaceBytes = registry.ByteSize(size + size/2) })
		refs := []pack.Reference{s.ref("team/a:1.0.0"), s.ref("team/b:1.0.0")}
		statuses, msgs := racingPublishes(t, s, []string{"team/a", "team/b"}, refs)
		winner := oneWinner(t, refs, statuses, msgs, http.StatusInsufficientStorage, "max_namespace_bytes")
		loser := refs[1-winner]
		if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team", loser.Name)); !os.IsNotExist(err) {
			t.Fatalf("the publish refused over quota was stored: %v", err)
		}
		if resp, _ := s.get("/v1/packs/team/"+loser.Name+"/index.json", ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("index of the refused pack: %s, want 404", resp.Status)
		}
		if got := gauge(t, s, "mockly_registry_stored_bytes"); got < float64(size)-64 || got > float64(size)+64 {
			t.Errorf("mockly_registry_stored_bytes = %v, want about %d (one pack)", got, size)
		}
	})
}

// TestEarlyQuotaCheckReservesNothing: the quota check made before an
// upload is read is a look. It used to reserve the bytes and give them
// back right away, and a concurrent publish to the same namespace that was
// checked in between counted them and was refused with 507 (#519).
func TestEarlyQuotaCheckReservesNothing(t *testing.T) {
	const quota = 100_000
	s := newServer(t, func(c *registry.Config) {
		c.MaxNamespaceBytes, c.MaxStorageBytes = quota, quota
	})
	ref := s.ref("team/a:1.0.0")
	if got := s.srv.EarlyQuotaCheck(ref, quota); got != "" {
		t.Fatalf("early check of an upload the size of the quota: refused (%s)", got)
	}
	if n := s.srv.Reservations(); n != 0 {
		t.Fatalf("the early check reserved quota %d time(s), want none", n)
	}
	done, err := s.srv.ReserveQuota("team", quota)
	if err != nil {
		t.Fatalf("reserving the whole quota after the early check: %v", err)
	}
	done(false)
	if got := s.srv.EarlyQuotaCheck(ref, quota+1); got == "" {
		t.Fatal("early check let an upload over the quota through")
	}
}
