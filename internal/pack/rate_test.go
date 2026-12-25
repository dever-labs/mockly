package pack_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

const kib = 1 << 10

// simLink plays a transfer against a clock of its own: a body that arrives
// at a steady rate, with pauses, each Read advancing the clock by the time
// the link would have taken. Minutes of transfer run in microseconds, and
// exactly the same way every time.
type simLink struct {
	now    time.Time
	rate   int64           // bytes per second while data flows
	chunk  int             // bytes per Read
	total  int64           // bytes still to deliver; < 0 means endless
	pauses []pause         // sorted by at
	final  error           // returned with the last chunk instead of io.EOF, if set
	start  time.Time       // set on first use
	events []time.Duration // when each Read returned, since start
}

// pause is the link going silent for d once the transfer is at seconds in.
type pause struct{ at, d time.Duration }

func newSimLink(rate int64, total int64, pauses ...pause) *simLink {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	chunk := int(max(rate/10, 1)) // ten reads a second
	return &simLink{now: t0, start: t0, rate: rate, chunk: chunk, total: total, pauses: pauses}
}

func (l *simLink) clock() time.Time       { return l.now }
func (l *simLink) elapsed() time.Duration { return l.now.Sub(l.start) }

func (l *simLink) Read(p []byte) (int, error) {
	if l.total == 0 {
		return 0, io.EOF
	}
	// A pause that is due happens before the next bytes arrive.
	for len(l.pauses) > 0 && l.elapsed() >= l.pauses[0].at {
		l.now = l.now.Add(l.pauses[0].d)
		l.pauses = l.pauses[1:]
	}
	n := min(l.chunk, len(p))
	if l.total > 0 {
		n = int(min(int64(n), l.total))
		l.total -= int64(n)
	}
	l.now = l.now.Add(time.Duration(float64(n) / float64(l.rate) * float64(time.Second)))
	if l.total == 0 && l.final != nil {
		return n, l.final
	}
	return n, nil
}

// run reads the link to its end through a guard of client c, and returns the
// error (nil for a clean EOF), when it came, and whether the request was
// cancelled.
func (l *simLink) run(t *testing.T, c *pack.Client) (err error, at time.Duration, cancelled bool) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	body, stop := pack.GuardedDownload(c, cancel, l, l.clock)
	defer stop()
	buf := make([]byte, 1<<20)
	for {
		_, err := body.Read(buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return err, l.elapsed(), ctx.Err() != nil
		}
		if l.elapsed() > 100*time.Hour {
			return errors.New("the simulated transfer never ended"), l.elapsed(), false
		}
	}
}

// TestDefaultClientEnforcesTheDefaultRate: a Client nobody configured has
// the rule, at 16 KiB/s over two-minute windows.
func TestDefaultClientEnforcesTheDefaultRate(t *testing.T) {
	if pack.DefaultMinRate != 16*kib {
		t.Fatalf("DefaultMinRate = %d, want 16 KiB/s", pack.DefaultMinRate)
	}
	for _, c := range []*pack.Client{{}, pack.NewClient()} {
		// Endless, at half the minimum: ended at the first window's end.
		err, at, cancelled := newSimLink(8*kib, -1).run(t, c)
		if !errors.Is(err, pack.ErrTooSlow) || !cancelled {
			t.Fatalf("8 KiB/s: err = %v (cancelled: %v), want ErrTooSlow", err, cancelled)
		}
		if at < 120*time.Second || at > 121*time.Second {
			t.Errorf("8 KiB/s: given up on after %s, want at the end of the first 120s window", at)
		}
		if !strings.Contains(err.Error(), "below the minimum of 16384 B/s") {
			t.Errorf("err = %v", err)
		}
		// Just under and just over the minimum, for an hour's worth.
		if err, at, _ := newSimLink(16*kib-200, -1).run(t, c); !errors.Is(err, pack.ErrTooSlow) || at > 121*time.Second {
			t.Errorf("just under the minimum: err = %v after %s", err, at)
		}
		if err, at, cancelled := newSimLink(16*kib+200, 3600*(16*kib+200)).run(t, c); err != nil || cancelled {
			t.Errorf("just over the minimum: err = %v after %s", err, at)
		}
		// Slow, but over before the first window is: never judged.
		if err, at, cancelled := newSimLink(10, 1190).run(t, c); err != nil || cancelled || at < 118*time.Second {
			t.Errorf("a 119s transfer at 10 B/s: err = %v after %s", err, at)
		}
	}
}

// TestPauseShorterThanTheIdleTimeoutNeverTripsTheRateRule is the regression
// test for the minimum-rate rule pre-empting the idle timeout: with a 30s
// window a 40s pause on a 100 KiB/s link failed a quarter of the time, and
// even a 28s pause could — although no data for under 60s is documented as
// fine. One pause the idle timeout allows, wherever it falls, must not end a
// transfer on a link of at least twice the minimum rate.
func TestPauseShorterThanTheIdleTimeoutNeverTripsTheRateRule(t *testing.T) {
	c := &pack.Client{}
	const length = 10 * time.Minute
	for _, link := range []struct {
		name string
		rate int64
	}{{"100 KiB/s", 100 * kib}, {"1 MiB/s", 1024 * kib}, {"32 KiB/s (twice the minimum)", 32 * kib}} {
		for _, d := range []time.Duration{59 * time.Second, 40 * time.Second, 28 * time.Second} {
			// The pause at every second of the first five minutes: at the
			// start of a window, across its end, anywhere.
			for at := time.Duration(0); at <= 5*time.Minute; at += time.Second {
				l := newSimLink(link.rate, link.rate*int64(length/time.Second), pause{at, d})
				if err, when, cancelled := l.run(t, c); err != nil || cancelled {
					t.Fatalf("%s link, %s pause %s in: %v (after %s)", link.name, d, at, err, when)
				}
			}
		}
	}

	// The arithmetic in transferGuard's comment, to the number: the worst
	// place for a 59s pause is the start of a window, leaving 61s.
	for rate, ok := range map[int64]bool{32 * kib: true, 31*kib + 512: true, 31 * kib: false, 24 * kib: false} {
		err, _, _ := newSimLink(rate, rate*600, pause{0, 59 * time.Second}).run(t, c)
		if (err == nil) != ok {
			t.Errorf("%d B/s with a 59s pause at the start: err = %v, want ok = %v (61s x rate against 120s x 16 KiB)", rate, err, ok)
		}
	}
	// What the rule is for still trips it: a link that is silent for most
	// of every window.
	err, at, _ := newSimLink(100*kib, -1, pause{0, 59 * time.Second}, pause{59500 * time.Millisecond, 59 * time.Second}).run(t, c)
	if !errors.Is(err, pack.ErrTooSlow) || at > 180*time.Second {
		t.Fatalf("two 59s pauses in one window on a 100 KiB/s link: err = %v after %s", err, at)
	}
}

// TestRateWindowFollowsTheIdleTimeout: a longer idle timeout allows longer
// pauses, so the default window grows with it (twice the idle timeout); an
// explicit window is taken as given.
func TestRateWindowFollowsTheIdleTimeout(t *testing.T) {
	patient := &pack.Client{IdleTimeout: 5 * time.Minute}
	for at := time.Duration(0); at <= 20*time.Minute; at += 10 * time.Second {
		l := newSimLink(100*kib, 100*kib*3600, pause{at, 299 * time.Second})
		if err, when, _ := l.run(t, patient); err != nil {
			t.Fatalf("a 299s pause %s in, under a 5m idle timeout: %v (after %s)", at, err, when)
		}
	}
	// Its window is ten minutes: a dripper is given up on at its end.
	if err, at, _ := newSimLink(8*kib, -1).run(t, patient); !errors.Is(err, pack.ErrTooSlow) || at < 10*time.Minute || at > 10*time.Minute+time.Second {
		t.Fatalf("under a 5m idle timeout: err = %v after %s, want ErrTooSlow at 10m", err, at)
	}
	// A short idle timeout does not shorten the window below the default.
	if err, at, _ := newSimLink(8*kib, -1).run(t, &pack.Client{IdleTimeout: time.Second}); !errors.Is(err, pack.ErrTooSlow) || at < 120*time.Second || at > 121*time.Second {
		t.Fatalf("under a 1s idle timeout: err = %v after %s, want ErrTooSlow at 2m", err, at)
	}
	explicit := &pack.Client{IdleTimeout: 5 * time.Minute, RateWindow: 30 * time.Second}
	if err, at, _ := newSimLink(8*kib, -1).run(t, explicit); !errors.Is(err, pack.ErrTooSlow) || at < 30*time.Second || at > 31*time.Second {
		t.Fatalf("with RateWindow set to 30s: err = %v after %s", err, at)
	}
}

// TestRateWindowsAreJudgedOneByOne: each window stands on its own. A fast
// start does not buy a slow rest, and a window is measured from when the
// previous one was judged.
func TestRateWindowsAreJudgedOneByOne(t *testing.T) {
	c := &pack.Client{}
	// 150s at 1 MiB/s, then a crawl. The second window (120s-240s) still
	// holds 30s of the fast part — 30 MiB, far over what it needs — and
	// passes; the third (240s-360s) is all crawl and fails at its end. Had
	// the count not been reset, the first 150 MiB would have covered for
	// two and a half hours.
	l := &fastThenSlow{simLink: newSimLink(1024*kib, -1), fastFor: 150 * time.Second, slowRate: 1 * kib}
	err, at, _ := l.run(t, c)
	if !errors.Is(err, pack.ErrTooSlow) {
		t.Fatalf("err = %v, want ErrTooSlow", err)
	}
	if at < 360*time.Second || at > 362*time.Second {
		t.Fatalf("given up on after %s, want at the end of the third window (360s)", at)
	}
	if !strings.Contains(err.Error(), " bytes in the last 2m0") {
		t.Errorf("err = %v, want it to speak of the last window only", err)
	}
}

// fastThenSlow is a link whose rate drops after a while.
type fastThenSlow struct {
	*simLink
	fastFor  time.Duration
	slowRate int64
}

func (l *fastThenSlow) Read(p []byte) (int, error) {
	if l.elapsed() >= l.fastFor && l.rate != l.slowRate {
		l.rate, l.chunk = l.slowRate, int(max(l.slowRate/10, 1))
	}
	return l.simLink.Read(p)
}

func (l *fastThenSlow) run(t *testing.T, c *pack.Client) (error, time.Duration, bool) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	body, stop := pack.GuardedDownload(c, cancel, l, l.clock)
	defer stop()
	buf := make([]byte, 1<<20)
	for {
		if _, err := body.Read(buf); err != nil {
			return err, l.elapsed(), ctx.Err() != nil
		}
		if l.elapsed() > 100*time.Hour {
			return errors.New("the simulated transfer never ended"), l.elapsed(), false
		}
	}
}

// TestRateRuleDoesNotJudgeTheEndOfABody: the read that delivers the last
// bytes (or fails) is passed through as it is. The transfer is over; calling
// it too slow now would fail a download that has just completed, and would
// replace a real error by a made-up one.
func TestRateRuleDoesNotJudgeTheEndOfABody(t *testing.T) {
	c := &pack.Client{}
	// 121 seconds at a tenth of the minimum, ending exactly as the window
	// would be judged.
	done := newSimLink(1600, 1600*121)
	done.chunk = 1600 * 121 // one read: the last bytes and the end of the window together
	done.final = io.EOF
	if err, at, cancelled := done.run(t, c); err != nil || cancelled {
		t.Fatalf("a body that ended: err = %v after %s (cancelled: %v), want a clean end", err, at, cancelled)
	}
	boom := errors.New("connection reset")
	failed := newSimLink(1600, 1600*121)
	failed.chunk = 1600 * 121
	failed.final = boom
	if err, _, cancelled := failed.run(t, c); !errors.Is(err, boom) || errors.Is(err, pack.ErrTooSlow) || cancelled {
		t.Fatalf("a body that failed: err = %v (cancelled: %v), want the connection's own error", err, cancelled)
	}
}

// TestWorstCaseHoldIsBounded: whatever a server does, a body of n bytes is
// held open for at most n/MinRate + RateWindow + IdleTimeout. The worst a
// server can do is to send each window's quota and then say nothing for as
// long as the idle timeout lets it.
func TestWorstCaseHoldIsBounded(t *testing.T) {
	c := &pack.Client{}
	const size = pack.MaxTarballBytes
	bound := time.Duration(size/pack.DefaultMinRate)*time.Second + 120*time.Second + 60*time.Second
	if bound != 71*time.Minute+16*time.Second {
		t.Fatalf("the bound is %s, the documentation says 71m16s", bound)
	}
	// Exactly the minimum: of every 120s window, two seconds of sending and
	// two silences of 59s — every window passes, as slowly as allowed.
	var pauses []pause
	for at := time.Duration(0); at < 2*bound; at += 120 * time.Second {
		pauses = append(pauses, pause{at + time.Second, 59 * time.Second}, pause{at + 61*time.Second, 59 * time.Second})
	}
	quota := int64(16 * kib * 120)
	l := newSimLink(quota/2, size, pauses...) // a window's quota in its two seconds of sending
	err, at, _ := l.run(t, c)
	t.Logf("the slowest transfer the rules allow: 64 MiB in %s (the bound is %s)", at.Round(time.Second), bound)
	if err != nil {
		t.Fatalf("a transfer that meets the minimum in every window was ended after %s: %v", at, err)
	}
	if at > bound {
		t.Fatalf("held for %s, over the bound of %s", at, bound)
	}
	if at < bound-10*time.Minute {
		t.Fatalf("the transfer took only %s: this is not the slow one the test is about", at)
	}
	// A dripper is cut at the first judgement, at most a window and an idle
	// timeout in.
	if err, at, _ := newSimLink(1, -1, pause{119 * time.Second, 59 * time.Second}).run(t, c); !errors.Is(err, pack.ErrTooSlow) || at > 180*time.Second {
		t.Fatalf("a byte a second with a pause across the window's end: err = %v after %s", err, at)
	}
}

// TestDownloadThatNeverSendsABodyByteIsStalled: the idle timeout runs from
// the moment the response headers are in, not from the first byte of the
// body — a server that sends headers and then nothing is given up on.
func TestDownloadThatNeverSendsABodyByteIsStalled(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	c := clientFor(srv)
	c.IdleTimeout = 200 * time.Millisecond
	c.MinRate = -1 // the idle rule alone

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err := c.DownloadTarball(ctx, mustRef(t, "reg.example/team/api"), "1.0.0", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "stalled") || !strings.Contains(err.Error(), "no data for 200ms") {
		t.Fatalf("err = %v after %s, want a stalled transfer", err, time.Since(start))
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("took %s to give up: the idle timeout was not running", took)
	}
}
