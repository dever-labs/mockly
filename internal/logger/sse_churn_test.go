package logger

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestServeSSESubscribersAreReleasedUnderChurn: hundreds of SSE clients
// that time out or hang up mid-stream while entries are logged as fast as
// possible, then WaitFor calls cancelled while matching entries arrive,
// leave no subscriber registered (and, under -race, no data race between
// a broadcast and a cancel). It runs in well under a second.
func TestServeSSESubscribersAreReleasedUnderChurn(t *testing.T) {
	l := New(100)
	srv := httptest.NewServer(http.HandlerFunc(l.ServeSSE))
	defer srv.Close()
	stop := make(chan struct{})
	var lw sync.WaitGroup
	for i := 0; i < 4; i++ {
		lw.Add(1)
		go func() {
			defer lw.Done()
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
	var wg sync.WaitGroup
	got := make(chan int, 300)
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(5+i%50)*time.Millisecond)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Error(err)
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close() //nolint:errcheck
			sc := bufio.NewScanner(resp.Body)
			n := 0
			for sc.Scan() {
				n++
				if i%3 == 0 && n > 5 {
					break // client closes early, server keeps writing
				}
			}
			got <- n
		}(i)
	}
	wg.Wait()
	close(stop)
	lw.Wait()
	close(got)
	total := 0
	for n := range got {
		total += n
	}
	deadline := time.Now().Add(5 * time.Second)
	for l.SubscriberCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c := l.SubscriberCount(); c != 0 {
		t.Fatalf("%d subscribers left after every client went away", c)
	}
	if total == 0 {
		t.Fatal("no SSE lines received")
	}
	// WaitFor calls, cancelled by their timeouts while matching entries
	// are being logged.
	var ww sync.WaitGroup
	for i := 0; i < 200; i++ {
		ww.Add(1)
		go func() {
			defer ww.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_, _ = l.WaitFor(ctx, "http", "", "nope", 1)
		}()
	}
	for i := 0; i < 1000; i++ {
		l.Log(Entry{Protocol: "http", MatchedID: "nope"})
	}
	ww.Wait()
	if c := l.SubscriberCount(); c != 0 {
		t.Fatalf("%d WaitFor subscribers leaked", c)
	}
}
