package pack_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// TestParseSpecsRecordsWhetherTheHostWasWritten: what the lock-host check
// goes by.
func TestParseSpecsRecordsWhetherTheHostWasWritten(t *testing.T) {
	specs, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a:1.0.0"}, {Ref: "reg.example/team/b:1.0.0"}, {Ref: "localhost:5000/team/c"}})
	if err != nil {
		t.Fatal(err)
	}
	if !specs[0].HostImplicit || specs[1].HostImplicit || specs[2].HostImplicit {
		t.Fatalf("HostImplicit = %v %v %v, want true false false", specs[0].HostImplicit, specs[1].HostImplicit, specs[2].HostImplicit)
	}
}
