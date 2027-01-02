package snmpserver

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
)

// TestSNMPServer_PanicAnsweringIsContained: a panic answering a datagram
// (here: no agent) answers nothing and is logged instead of taking the
// process down.
func TestSNMPServer_PanicAnsweringIsContained(t *testing.T) {
	log := logger.New(10)
	srv := New(&config.SNMPConfig{Enabled: true}, nil, nil, log)
	resp, err := srv.respond(nil, []byte{0x30, 0x00})
	if resp != nil || err != nil {
		t.Errorf("respond = %v, %v; want nothing", resp, err)
	}
	if e := log.Entries(); len(e) != 1 || e[0].Method != "PANIC" || e[0].Protocol != "snmp" {
		t.Errorf("request log = %+v, want one snmp PANIC entry", e)
	}
}
