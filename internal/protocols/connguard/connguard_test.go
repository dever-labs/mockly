package connguard_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/connguard"
)

func TestRecover_StopsPanicAndLogsIt(t *testing.T) {
	log := logger.New(10)
	closed := false
	func() {
		defer func() { closed = true }()
		defer connguard.Recover(log, "test")
		panic("boom")
	}()
	if !closed {
		t.Fatal("the handler's other deferred calls did not run")
	}
	entries := log.Entries()
	if len(entries) != 1 || entries[0].Method != "PANIC" || entries[0].Protocol != "test" || !strings.Contains(entries[0].Body, "boom") {
		t.Fatalf("log entries = %+v, want one PANIC entry naming the panic", entries)
	}
}

func TestRecover_NilLoggerAndNoPanic(t *testing.T) {
	func() {
		defer connguard.Recover(nil, "test")
		panic("no logger")
	}()
	func() {
		defer connguard.Recover(nil, "test")
	}()
}
