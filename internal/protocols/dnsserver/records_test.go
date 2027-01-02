package dnsserver_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/dnsserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// TestDNSServer_RecordTypes_OverTheWire queries every record type the DNS docs
// list with a real DNS client, over both UDP and TCP, and checks the decoded answer.
func TestDNSServer_RecordTypes_OverTheWire(t *testing.T) {
	port := freePort(t)
	srv := dnsserver.New(&config.DNSConfig{
		Enabled: true,
		Port:    port,
		Mocks: []config.DNSMock{
			{ID: "a", Name: "api.example.com", Type: "A", Records: []string{"10.0.0.1"}},
			{ID: "aaaa", Name: "api.example.com", Type: "AAAA", Records: []string{"2001:db8::1"}},
			{ID: "cname", Name: "www.example.com", Type: "CNAME", Records: []string{"api.example.com"}},
			{ID: "mx", Name: "example.com", Type: "MX", Records: []string{"10 mail.example.com"}},
			{ID: "txt", Name: "example.com", Type: "TXT", Records: []string{"v=spf1 -all"}},
			{ID: "ptr", Name: "1.0.0.10.in-addr.arpa", Type: "PTR", Records: []string{"api.example.com"}},
			{ID: "srv", Name: "_http._tcp.example.com", Type: "SRV", Records: []string{"1 2 8080 api.example.com"}},
			{ID: "ns", Name: "example.com", Type: "NS", Records: []string{"ns1.example.com"}},
		},
	}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	cases := []struct {
		name  string
		qtype uint16
		check func(t *testing.T, rr dns.RR)
	}{
		{"api.example.com.", dns.TypeA, func(t *testing.T, rr dns.RR) {
			if a, ok := rr.(*dns.A); !ok || a.A.String() != "10.0.0.1" {
				t.Errorf("A answer = %v", rr)
			}
		}},
		{"api.example.com.", dns.TypeAAAA, func(t *testing.T, rr dns.RR) {
			if a, ok := rr.(*dns.AAAA); !ok || a.AAAA.String() != "2001:db8::1" {
				t.Errorf("AAAA answer = %v", rr)
			}
		}},
		{"www.example.com.", dns.TypeCNAME, func(t *testing.T, rr dns.RR) {
			if c, ok := rr.(*dns.CNAME); !ok || c.Target != "api.example.com." {
				t.Errorf("CNAME answer = %v", rr)
			}
		}},
		{"example.com.", dns.TypeMX, func(t *testing.T, rr dns.RR) {
			if m, ok := rr.(*dns.MX); !ok || m.Preference != 10 || m.Mx != "mail.example.com." {
				t.Errorf("MX answer = %v", rr)
			}
		}},
		{"example.com.", dns.TypeTXT, func(t *testing.T, rr dns.RR) {
			if x, ok := rr.(*dns.TXT); !ok || len(x.Txt) != 1 || x.Txt[0] != "v=spf1 -all" {
				t.Errorf("TXT answer = %v", rr)
			}
		}},
		{"1.0.0.10.in-addr.arpa.", dns.TypePTR, func(t *testing.T, rr dns.RR) {
			if p, ok := rr.(*dns.PTR); !ok || p.Ptr != "api.example.com." {
				t.Errorf("PTR answer = %v", rr)
			}
		}},
		{"_http._tcp.example.com.", dns.TypeSRV, func(t *testing.T, rr dns.RR) {
			s, ok := rr.(*dns.SRV)
			if !ok || s.Priority != 1 || s.Weight != 2 || s.Port != 8080 || s.Target != "api.example.com." {
				t.Errorf("SRV answer = %v", rr)
			}
		}},
		{"example.com.", dns.TypeNS, func(t *testing.T, rr dns.RR) {
			if n, ok := rr.(*dns.NS); !ok || n.Ns != "ns1.example.com." {
				t.Errorf("NS answer = %v", rr)
			}
		}},
	}

	for _, network := range []string{"udp", "tcp"} {
		client := &dns.Client{Net: network, Timeout: time.Second}
		for _, tc := range cases {
			t.Run(network+"/"+dns.TypeToString[tc.qtype], func(t *testing.T) {
				m := new(dns.Msg)
				m.SetQuestion(tc.name, tc.qtype)
				r, _, err := client.Exchange(m, addr)
				if err != nil {
					t.Fatalf("exchange: %v", err)
				}
				if r.Rcode != dns.RcodeSuccess {
					t.Fatalf("rcode = %s", dns.RcodeToString[r.Rcode])
				}
				if len(r.Answer) != 1 {
					t.Fatalf("answers = %d, want 1: %v", len(r.Answer), r.Answer)
				}
				if got := r.Answer[0].Header().Rrtype; got != tc.qtype {
					t.Fatalf("rrtype = %s", dns.TypeToString[got])
				}
				tc.check(t, r.Answer[0])
			})
		}
	}
}
