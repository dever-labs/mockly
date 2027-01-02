package snmpserver

import (
	"testing"

	"github.com/gosnmp/gosnmp"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/state"
)

// TestSNMPServer_StateCondition: a GET of an OID whose mock has an unmet
// state condition answers with the "ERROR: ..." marker value, and with the
// mock's value once the state key is set.
func TestSNMPServer_StateCondition(t *testing.T) {
	port := freeUDPPort()
	store := state.New()
	srv := New(&config.SNMPConfig{Enabled: true, Port: port, Community: "public", Mocks: []config.SNMPMock{{
		ID: "link", OID: "1.3.6.1.2.1.2.2.1.8.1", Type: "integer", Value: 1,
		State: &config.StateCondition{Key: "link", Value: "up"},
	}}}, store, nil, logger.New(10))
	defer startSNMP(t, srv)()

	g := snmpClient(port)
	if err := g.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer g.Conn.Close() //nolint:errcheck

	get := func() gosnmp.SnmpPDU {
		t.Helper()
		res, err := g.Get([]string{"1.3.6.1.2.1.2.2.1.8.1"})
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		if len(res.Variables) != 1 {
			t.Fatalf("variables = %d, want 1", len(res.Variables))
		}
		return res.Variables[0]
	}

	if v := get(); v.Type != gosnmp.OctetString || string(v.Value.([]byte)) != "ERROR: state condition not met" {
		t.Fatalf("state unset: got %v %v, want the ERROR marker", v.Type, v.Value)
	}
	store.Set("link", "up")
	if v := get(); v.Type != gosnmp.Integer || gosnmp.ToBigInt(v.Value).Int64() != 1 {
		t.Fatalf("link=up: got %v %v, want integer 1", v.Type, v.Value)
	}
}
