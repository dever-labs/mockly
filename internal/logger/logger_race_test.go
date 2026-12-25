package logger

import (
	"fmt"
	"sync"
	"testing"
)

// TestLogConcurrentWithCancel guards against Log sending to a subscriber
// channel that its cancel func has just closed ("send on closed channel").
// Log used to copy the subscribers under the lock and send after releasing
// it, so a cancel could close a channel between the copy and the send.
func TestLogConcurrentWithCancel(t *testing.T) {
	l := New(16)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					l.Log(Entry{Protocol: "http", Path: "/x"})
				}
			}
		}()
	}
	var sw sync.WaitGroup
	for s := 0; s < 4; s++ {
		sw.Add(1)
		go func(s int) {
			defer sw.Done()
			for i := 0; i < 5000; i++ {
				_, cancel := l.Subscribe(fmt.Sprintf("s%d-%d", s, i))
				cancel()
			}
		}(s)
	}
	sw.Wait()
	close(stop)
	wg.Wait()
	if n := l.SubscriberCount(); n != 0 {
		t.Fatalf("subscribers left: %d", n)
	}
}

// TestSubscribeSameIDKeepsBothSubscribers guards against two subscribers
// that share an id (the SSE handler and WaitFor build theirs from
// time.Now().UnixNano(), which repeats on a coarse clock) replacing each
// other: the first one would never get entries and its cancel would never
// close its channel, leaving a reader blocked on it.
func TestSubscribeSameIDKeepsBothSubscribers(t *testing.T) {
	l := New(16)
	a, cancelA := l.Subscribe("same")
	b, cancelB := l.Subscribe("same")
	if n := l.SubscriberCount(); n != 2 {
		t.Fatalf("subscribers = %d, want 2", n)
	}
	l.Log(Entry{Protocol: "http", Path: "/x"})
	for name, ch := range map[string]<-chan Entry{"first": a, "second": b} {
		select {
		case <-ch:
		default:
			t.Fatalf("%s subscriber got no entry", name)
		}
	}
	cancelA()
	cancelB()
	for name, ch := range map[string]<-chan Entry{"first": a, "second": b} {
		if _, ok := <-ch; ok {
			t.Fatalf("%s subscriber's channel still open after cancel", name)
		}
	}
	if n := l.SubscriberCount(); n != 0 {
		t.Fatalf("subscribers left: %d", n)
	}
}
