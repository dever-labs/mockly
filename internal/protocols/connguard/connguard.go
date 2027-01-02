// Package connguard keeps a panic in one connection's (or one datagram's)
// handler from taking down the whole mockly process.
package connguard

import (
	"fmt"
	"log/slog"
	"runtime/debug"

	"github.com/dever-labs/mockly/internal/logger"
)

// Recover must be deferred directly by a handler goroutine
// (`defer connguard.Recover(s.log, "imap")`). If the handler panics, it
// stops the panic there, logs it with its stack to log (when non-nil, so it
// shows in the request log) and to the process log, and returns normally,
// so the handler's other deferred calls (e.g. closing its connection) run
// and every other connection keeps being served.
func Recover(log *logger.Logger, protocol string) {
	r := recover()
	if r == nil {
		return
	}
	stack := string(debug.Stack())
	slog.Error("recovered from a panic handling a connection", "protocol", protocol, "panic", fmt.Sprint(r), "stack", stack)
	if log != nil {
		log.Log(logger.Entry{
			Protocol: protocol,
			Method:   "PANIC",
			Body:     fmt.Sprintf("internal error handling this connection (it was closed): %v\n%s", r, stack),
		})
	}
}
