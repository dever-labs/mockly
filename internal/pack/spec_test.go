package pack_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func TestParseSpecs(t *testing.T) {
	specs := []config.PackSpec{
		{Ref: "acme.internal/payments-team/payments-api:^2.3.0", PathPrefix: "/payments", PortOffset: 100},
		{Ref: "partner-co/orders-api:1.4.0"},
	}
	got, err := pack.ParseSpecs(specs)
	if err != nil {
		t.Fatalf("ParseSpecs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d specs, want 2", len(got))
	}
	if got[0].Ref.Host != "acme.internal" || got[0].PathPrefix != "/payments" || got[0].PortOffset != 100 {
		t.Errorf("spec[0] = %+v", got[0])
	}
	if got[1].Ref.Host != "mockly-packs.dever.dk" || got[1].Ref.Tag != "1.4.0" {
		t.Errorf("spec[1] = %+v", got[1])
	}
}

func TestParseSpecsErrors(t *testing.T) {
	cases := map[string][]config.PackSpec{
		"bad ref":         {{Ref: "not a ref"}},
		"inline fragment": {{Ref: "h.io/ns/n:1.0.0#mock"}},
		"duplicate":       {{Ref: "h.io/ns/n:1.0.0"}, {Ref: "h.io/ns/n:2.0.0"}},
		"negative offset": {{Ref: "h.io/ns/n:1.0.0", PortOffset: -5}},
	}
	for name, specs := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := pack.ParseSpecs(specs); err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}
