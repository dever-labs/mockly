package config

import (
	"fmt"
	"strconv"
	"strings"
)

// enum is the set of values a string setting accepts. The servers read most
// of these case-insensitively and fall back to a default for anything they
// don't recognise, so a typo ("notfound", "AAA", "gauge64") used to behave
// as the default or match nothing at all, without a word.
type enum struct {
	// values are the accepted spellings as documented, first the canonical
	// ones listed in the error message.
	values []string
	// aliases are further accepted spellings, not listed.
	aliases []string
	// foldCase accepts any case, as the server compares case-insensitively.
	foldCase bool
	// optional accepts "" (the server's default).
	optional bool
	// number, if set, accepts a number it returns true for; numbers says
	// which, in the error message.
	number  func(n int) bool
	numbers string
}

func (e enum) accepts(v string) bool {
	if v == "" {
		return e.optional
	}
	if n, err := strconv.Atoi(v); err == nil && e.number != nil {
		return e.number(n)
	}
	for _, list := range [][]string{e.values, e.aliases} {
		for _, ok := range list {
			if v == ok || e.foldCase && strings.EqualFold(v, ok) {
				return true
			}
		}
	}
	return false
}

// check returns an error naming field and the valid values when v is not
// accepted, nil otherwise.
func (e enum) check(field, setting, v string) error {
	if e.accepts(v) {
		return nil
	}
	valid := strings.Join(e.values, ", ")
	if e.numbers != "" {
		valid += ", or a number " + e.numbers
	}
	if v == "" {
		return fmt.Errorf("%s: %s must be set; valid values: %s", field, setting, valid)
	}
	return fmt.Errorf("%s: %s %q is not supported; valid values: %s", field, setting, v, valid)
}

var (
	// engine.matchAuth; a missing type never matches.
	httpAuthTypes = enum{values: []string{"bearer", "basic", "api_key", "ntlm", "digest"}, aliases: []string{"apikey"}, foldCase: true}
	// httpserver compares against the SequenceExhausted* constants exactly.
	sequenceExhaustedValues = enum{values: []string{SequenceExhaustedHoldLast, SequenceExhaustedLoop, SequenceExhaustedNotFound}, optional: true}
	// dnsserver.buildRRs answers these types; any other never matches a
	// query it can answer. validate_enums_server_test.go checks these
	// lists against the servers' switch statements.
	dnsRecordTypes = enum{values: []string{"A", "AAAA", "CNAME", "MX", "TXT", "NS", "PTR", "SRV"}, foldCase: true}
	// redisserver.writeRedisResponse; "" is a bulk string.
	redisResponseTypes = enum{values: []string{"string", "bulk", "integer", "array", "error", "nil"}, aliases: []string{"int", "err", "null"}, foldCase: true, optional: true}
	// redisserver: anything but "stateful" is the static mocks alone.
	redisModes = enum{values: []string{"static", "stateful"}, foldCase: true, optional: true}
	// snmpserver.snmpType; "" is an octet string.
	snmpValueTypes = enum{values: []string{"string", "integer", "gauge32", "counter32", "counter64", "timeticks", "ipaddress", "objectidentifier"}, aliases: []string{"octetstring", "int", "gauge", "ip", "oid"}, foldCase: true, optional: true}
	snmpAuthProtos = enum{values: []string{"md5", "sha", "sha224", "sha256", "sha384", "sha512"}, foldCase: true, optional: true}
	snmpPrivProtos = enum{values: []string{"des", "aes", "aes192", "aes256"}, foldCase: true, optional: true}
	// snmpserver trap sending: "1" and "3", anything else sends v2c — so
	// the spellings of v2c are fine, and "v1"/"v3" (sent as v2c) are not.
	snmpTrapVersions = enum{values: []string{"1", "2c", "3"}, aliases: []string{"2", "v2c"}, foldCase: true, optional: true}
	// graphqlserver compares case-insensitively; "" matches any operation.
	graphqlOperationTypes = enum{values: []string{"query", "mutation", "subscription"}, foldCase: true, optional: true}
	// Fault settings: dnsserver and grpcserver take a name or a number and
	// fall back to their default for anything else; imapserver and
	// memcachedserver write the value to the wire as is (IMAP status
	// keywords are case-insensitive, memcached error lines are not).
	dnsFaultRcodes     = enum{values: []string{"NXDOMAIN", "SERVFAIL", "REFUSED", "NOTIMP", "FORMERR"}, foldCase: true, optional: true, number: func(n int) bool { return n >= 1 && n <= 15 }, numbers: "1-15"}
	grpcFaultCodes     = enum{values: []string{"UNAVAILABLE", "NOT_FOUND", "DEADLINE_EXCEEDED", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "INTERNAL"}, foldCase: true, optional: true, number: func(n int) bool { return n >= 1 && n <= 16 }, numbers: "1-16"}
	imapFaultResponses = enum{values: []string{"NO", "BAD", "BYE"}, foldCase: true, optional: true}
	memcachedErrTypes  = enum{values: []string{"SERVER_ERROR", "CLIENT_ERROR", "ERROR"}, optional: true}
)

// ValidateValues checks every enum-like setting against the values its
// server implements (see the enum vars above), and MQTT QoS levels: values
// a server silently ignores or takes for its default. Entries a pack brought
// in (Source set, or a whole protocol block named in PackProtocols) are
// skipped: a pack's values are checked when the pack is loaded, where they
// are only a warning (see pack.LoadPackConfig) — a published pack can't be
// fixed by the person using it.
func ValidateValues(cfg *Config) []error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	p := cfg.Protocols
	// local is false for a protocol block a pack brought in whole.
	local := func(proto string) bool { return cfg.PackProtocols[proto] == "" }
	if h := p.HTTP; h != nil {
		for i, m := range h.Mocks {
			if m.Source != "" {
				continue
			}
			field := fmt.Sprintf("protocols.http.mocks[%d] (%q)", i, m.ID)
			if m.Request.Auth != nil {
				add(httpAuthTypes.check(field+".request.auth", "type", m.Request.Auth.Type))
			}
			add(sequenceExhaustedValues.check(field, "sequence_exhausted", m.SequenceExhausted))
		}
	}
	if d := p.DNS; d != nil {
		for i, m := range d.Mocks {
			if m.Source != "" {
				continue
			}
			add(dnsRecordTypes.check(fmt.Sprintf("protocols.dns.mocks[%d] (%q)", i, m.ID), "type", m.Type))
		}
	}
	if r := p.Redis; r != nil {
		if local("redis") {
			add(redisModes.check("protocols.redis", "mode", r.Mode))
		}
		for i, m := range r.Mocks {
			if m.Source != "" {
				continue
			}
			add(redisResponseTypes.check(fmt.Sprintf("protocols.redis.mocks[%d] (%q).response", i, m.ID), "type", m.Response.Type))
		}
	}
	if s := p.SNMP; s != nil {
		for i, m := range s.Mocks {
			if m.Source != "" {
				continue
			}
			add(snmpValueTypes.check(fmt.Sprintf("protocols.snmp.mocks[%d] (%q)", i, m.ID), "type", m.Type))
		}
		for i, u := range s.V3Users {
			if !local("snmp") {
				break
			}
			field := fmt.Sprintf("protocols.snmp.v3_users[%d] (%q)", i, u.Username)
			add(snmpAuthProtos.check(field, "auth_protocol", u.AuthProtocol))
			add(snmpPrivProtos.check(field, "priv_protocol", u.PrivProtocol))
		}
		for i, tr := range s.Traps {
			if tr.Source != "" {
				continue
			}
			field := fmt.Sprintf("protocols.snmp.traps[%d] (%q)", i, tr.ID)
			add(snmpTrapVersions.check(field, "version", tr.Version))
			for j, b := range tr.Bindings {
				add(snmpValueTypes.check(fmt.Sprintf("%s.bindings[%d]", field, j), "type", b.Type))
			}
		}
	}
	if g := p.GraphQL; g != nil {
		for i, m := range g.Mocks {
			if m.Source != "" {
				continue
			}
			add(graphqlOperationTypes.check(fmt.Sprintf("protocols.graphql.mocks[%d] (%q)", i, m.ID), "operation_type", m.OperationType))
		}
	}
	if m := p.MQTT; m != nil {
		for i, mock := range m.Mocks {
			if r := mock.Response; r != nil && r.QoS > 2 && mock.Source == "" {
				errs = append(errs, fmt.Errorf("protocols.mqtt.mocks[%d] (%q).response: qos %d is not a QoS level; valid values: 0, 1, 2", i, mock.ID, r.QoS))
			}
		}
	}
	for i, sc := range cfg.Scenarios {
		if f := sc.Faults; f != nil && sc.Source == "" {
			field := fmt.Sprintf("scenarios[%d] (%q).faults", i, sc.ID)
			if f.DNS != nil {
				add(dnsFaultRcodes.check(field+".dns", "rcode", f.DNS.Rcode))
			}
			if f.GRPC != nil {
				add(grpcFaultCodes.check(field+".grpc", "code", f.GRPC.Code))
			}
			if f.IMAP != nil {
				add(imapFaultResponses.check(field+".imap", "response", f.IMAP.Response))
			}
			if f.Memcached != nil {
				add(memcachedErrTypes.check(field+".memcached", "error_type", f.Memcached.ErrorType))
			}
		}
	}
	return errs
}
