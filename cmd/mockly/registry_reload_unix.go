//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/dever-labs/mockly/internal/registry"
)

// reloadOnSignal reloads srv's tokens on every SIGHUP until the returned
// function is called.
func reloadOnSignal(srv *registry.Server) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-ch:
				_ = srv.Reload("SIGHUP") // a failure is logged and keeps the tokens in force
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
