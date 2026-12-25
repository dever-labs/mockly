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
