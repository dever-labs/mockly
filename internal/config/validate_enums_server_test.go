package config

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// serverSwitch names the switch statement a server reads an enum setting
// with: the first switch in function fn of file (relative to the repo root)
// whose tag is tag.
type serverSwitch struct {
	file, fn, tag string
	// trim is cut from the front of a case that is a selector rather than a
	// string literal (dns.TypeA -> "A").
	trim string
}

// cases returns the values of the switch's case clauses.
func (sw serverSwitch) cases(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join("..", "..", sw.file), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	found := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != sw.fn {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			s, ok := n.(*ast.SwitchStmt)
			if found || !ok || s.Tag == nil {
				return !found
			}
			var tag strings.Builder
			_ = printer.Fprint(&tag, fset, s.Tag)
			if tag.String() != sw.tag {
				return true
			}
			found = true
			for _, c := range s.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					switch e := e.(type) {
					case *ast.BasicLit:
						v, err := strconv.Unquote(e.Value)
						if err != nil {
							t.Fatal(err)
						}
						out = append(out, v)
					case *ast.SelectorExpr:
						out = append(out, strings.TrimPrefix(e.Sel.Name, sw.trim))
					default:
						t.Fatalf("%s %s: unexpected case expression %T", sw.file, sw.fn, e)
					}
				}
			}
			return false
		})
	}
	if !found {
		t.Fatalf("%s: no `switch %s` in func %s; update this test to follow the server", sw.file, sw.tag, sw.fn)
	}
	return out
}

// TestEnumsMatchServers checks each enum the config validator enforces
// against the switch statement of the server that reads the setting: every
// value the server handles must validate (a DNS PTR mock used to fail
// `mockly start` although the server answered PTR queries), and every value
// the validator accepts must be one the server handles, or one that reaches
// the server's default branch on purpose.
func TestEnumsMatchServers(t *testing.T) {
	for _, tc := range []struct {
		name string
		enum enum
		sw   serverSwitch
		// viaDefault are accepted values the server reaches through its
		// default branch.
		viaDefault []string
	}{
		{name: "http auth type", enum: httpAuthTypes,
			sw: serverSwitch{file: "internal/engine/matcher.go", fn: "matchAuth", tag: "strings.ToLower(auth.Type)"}},
		{name: "dns record type", enum: dnsRecordTypes,
			sw: serverSwitch{file: "internal/protocols/dnsserver/server.go", fn: "buildRRs", tag: "qtype", trim: "Type"}},
		{name: "redis response type", enum: redisResponseTypes,
			sw: serverSwitch{file: "internal/protocols/redisserver/server.go", fn: "writeRedisResponse", tag: "strings.ToLower(r.Type)"}},
		{name: "snmp value type", enum: snmpValueTypes,
			sw:         serverSwitch{file: "internal/protocols/snmpserver/server.go", fn: "snmpType", tag: "strings.ToLower(t)"},
			viaDefault: []string{"string", "octetstring"}},
		{name: "snmp auth protocol", enum: snmpAuthProtos,
			sw:         serverSwitch{file: "internal/protocols/snmpserver/server.go", fn: "authProtocol", tag: "strings.ToLower(p)"},
			viaDefault: []string{"md5"}},
		{name: "snmp priv protocol", enum: snmpPrivProtos,
			sw:         serverSwitch{file: "internal/protocols/snmpserver/server.go", fn: "privProtocol", tag: "strings.ToLower(p)"},
			viaDefault: []string{"des"}},
		{name: "snmp trap version", enum: snmpTrapVersions,
			sw:         serverSwitch{file: "internal/protocols/snmpserver/server.go", fn: "sendTrap", tag: "trap.Version"},
			viaDefault: []string{"2c", "2", "v2c"}},
		{name: "dns fault rcode", enum: dnsFaultRcodes,
			sw:         serverSwitch{file: "internal/protocols/dnsserver/server.go", fn: "handleQuery", tag: "strings.ToUpper(fault.Rcode)"},
			viaDefault: []string{"SERVFAIL"}},
		{name: "grpc fault code", enum: grpcFaultCodes,
			sw:         serverSwitch{file: "internal/protocols/grpcserver/server.go", fn: "unknownServiceHandler", tag: "strings.ToUpper(fault.Code)"},
			viaDefault: []string{"UNAVAILABLE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled := tc.sw.cases(t)
			for _, v := range handled {
				if !tc.enum.accepts(v) {
					t.Errorf("the server handles %q but the validator rejects it", v)
				}
			}
			reaches := func(v string) bool {
				for _, h := range append(handled, tc.viaDefault...) {
					if v == h || tc.enum.foldCase && strings.EqualFold(v, h) {
						return true
					}
				}
				return false
			}
			for _, v := range append(append([]string{}, tc.enum.values...), tc.enum.aliases...) {
				if !reaches(v) {
					t.Errorf("the validator accepts %q but the server does not handle it", v)
				}
			}
		})
	}
}
