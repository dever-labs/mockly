package pack_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

const (
	fullManifestJSON = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","mockly_min_version":"1.2.0",` +
		`"footprint":{"http":[{"port":8080,"paths":["/a","re:^/b/(?P<id>\\d+)$"]}],"grpc":[{"port":9000,"services":["pkg.Svc/Get"]}],"mqtt":[{"port":1883}],"ftp":[{"port":2121,"passive_ports":{"from":50000,"to":50999}}],"coap":[{"port":5683}]},` +
		`"tarball":{"sha256":"` + sixtyFourA + `","size_bytes":123}}`
	fullInfoJSON = `{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"d \u00e9 \ud83d\ude00 \"q\"","license":"MIT","owner":"me",` +
		`"tags":["a","b"],"mocks":[{"id":"m1","protocol":"http","surface":"GET /a"},{"id":"m2","protocol":"grpc"}]}`
	fullIndexJSON = `{"schema_version":1,"name":"team/api","latest":"1.1.0","versions":[` +
		`{"tag":"1.0.0","published_at":"2026-01-02T03:04:05Z","sha256":"` + sixtyFourA + `"},` +
		`{"tag":"1.1.0","published_at":"2026-02-02T03:04:05.123456789+01:00","sha256":"` + sixtyFourA + `"}]}`
	sixtyFourA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// TestStrictDecodersAgreeWithEncodingJSON: for honest documents the strict
// readers produce exactly what encoding/json produced before them — also
// for everything Build and the registry write themselves (round trip).
func TestStrictDecodersAgreeWithEncodingJSON(t *testing.T) {
	var wantM pack.Manifest
	var wantInfo pack.Info
	var wantIx pack.Index
	for doc, into := range map[string]any{fullManifestJSON: &wantM, fullInfoJSON: &wantInfo, fullIndexJSON: &wantIx} {
		if err := json.Unmarshal([]byte(doc), into); err != nil {
			t.Fatal(err)
		}
	}
	m, err := pack.ParseManifest([]byte(fullManifestJSON))
	if err != nil || !reflect.DeepEqual(*m, wantM) {
		t.Errorf("manifest = %+v, %v\nwant %+v", m, err, wantM)
	}
	in, err := pack.ParseInfo([]byte(fullInfoJSON))
	if err != nil || !reflect.DeepEqual(*in, wantInfo) {
		t.Errorf("info = %+v, %v\nwant %+v", in, err, wantInfo)
	}
	ix, err := pack.ParseIndex([]byte(fullIndexJSON))
	if err != nil || len(ix.Versions) != 2 || ix.Latest != "1.1.0" || ix.Name != "team/api" {
		t.Fatalf("index = %+v, %v", ix, err)
	}
	for i, v := range ix.Versions {
		w := wantIx.Versions[i]
		if v.Tag != w.Tag || v.SHA256 != w.SHA256 || !v.PublishedAt.Equal(w.PublishedAt) {
			t.Errorf("version %d = %+v, want %+v", i, v, w)
		}
	}

	// Round trip through the writer every producer uses (indented, HTML
	// characters escaped).
	for _, v := range []any{m, in, ix} {
		out, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		var back any
		switch v.(type) {
		case *pack.Manifest:
			back, err = pack.ParseManifest(out)
		case *pack.Info:
			back, err = pack.ParseInfo(out)
		case *pack.Index:
			back, err = pack.ParseIndex(out)
		}
		if err != nil {
			t.Fatalf("%T does not survive a round trip: %v\n%s", v, err, out)
		}
		again, _ := json.MarshalIndent(back, "", "  ")
		if string(again) != string(out) {
			t.Errorf("%T changed in a round trip:\n%s\nvs\n%s", v, out, again)
		}
	}

	// Absent and null fields are zero values; white space is free.
	m, err = pack.ParseManifest([]byte(" {\n\t\"schema_version\" : 1 , \"footprint\" : null, \"tarball\": null, \"name\": null }\r\n"))
	if err != nil || m.Footprint != nil || m.Tarball != nil || m.Name != "" {
		t.Errorf("nulls: %+v, %v", m, err)
	}
	in, err = pack.ParseInfo([]byte(`{"schema_version":1,"mocks":null,"tags":null}`))
	if err != nil || in.Mocks != nil || in.Tags != nil {
		t.Errorf("nulls: %+v, %v", in, err)
	}
}

// docCase is a document one of the strict readers must refuse, and why.
type docCase struct {
	name, doc, want string
}

func runDocCases(t *testing.T, parse func([]byte) error, cases []docCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := parse([]byte(tc.doc))
			if err == nil {
				t.Fatalf("accepted %.200s", tc.doc)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func parseManifestErr(b []byte) error { _, err := pack.ParseManifest(b); return err }
func parseInfoErr(b []byte) error     { _, err := pack.ParseInfo(b); return err }
func parseIndexErr(b []byte) error    { _, err := pack.ParseIndex(b); return err }

// TestStrictDecodersRejectAmbiguousKeys is the regression test for
// encoding/json's case-insensitive, last-one-wins key matching: a manifest
// with both "name" and "NAME" was one pack to mockly and another to any
// reader matching keys exactly.
func TestStrictDecodersRejectAmbiguousKeys(t *testing.T) {
	runDocCases(t, parseManifestErr, []docCase{
		{"duplicate key", `{"schema_version":1,"name":"a/b","name":"x/y"}`, `the key "name" more than once`},
		{"case variant after", `{"schema_version":1,"name":"a/b","NAME":"x/y"}`, `"name" and "NAME", which differ only in letter case`},
		{"case variant alone", `{"schema_version":1,"Name":"x/y"}`, `the key "Name"; the field is spelled "name"`},
		{"long-s variant", "{\"schema_version\":1,\"\u017fchema_version\":2}", `differ only in letter case`},
		{"long-s variant alone", "{\"\u017fchema_version\":1}", `the field is spelled "schema_version"`},
		{"escaped key", `{"schema_version":1,"n\u0061me":"x/y"}`, `escape sequence`},
		{"duplicate in tarball", `{"schema_version":1,"tarball":{"sha256":"a","sha256":"b"}}`, `tarball has the key "sha256" more than once`},
		{"case variant in tarball", `{"schema_version":1,"tarball":{"SHA256":"b"}}`, `the field is spelled "sha256"`},
		{"duplicate protocol", `{"schema_version":1,"footprint":{"http":[],"http":[{"port":1}]}}`, `footprint has the key "http" more than once`},
		{"protocols differing in case", `{"schema_version":1,"footprint":{"http":[],"HTTP":[{"port":1}]}}`, `"http" and "HTTP", which differ only in letter case`},
		{"duplicate in endpoint", `{"schema_version":1,"footprint":{"http":[{"port":1,"port":2}]}}`, `an endpoint has the key "port" more than once`},
		{"case variant in endpoint", `{"schema_version":1,"footprint":{"http":[{"Paths":["/x"]}]}}`, `the field is spelled "paths"`},
		{"duplicate unknown key", `{"schema_version":1,"future":1,"future":2}`, `the key "future" more than once`},
	})
	runDocCases(t, parseInfoErr, []docCase{
		{"duplicate key", `{"schema_version":1,"tag":"1.0.0","tag":"2.0.0"}`, `the key "tag" more than once`},
		{"case variant", `{"schema_version":1,"Mocks":[]}`, `the field is spelled "mocks"`},
		{"kelvin-sign variant", "{\"schema_version\":1,\"moc\u212as\":[]}", `the field is spelled "mocks"`},
		{"duplicate in mock", `{"schema_version":1,"mocks":[{"id":"a","id":"b"}]}`, `a mock has the key "id" more than once`},
		{"case variant in mock", `{"schema_version":1,"mocks":[{"ID":"a"}]}`, `the field is spelled "id"`},
	})
	runDocCases(t, parseIndexErr, []docCase{
		{"duplicate key", `{"schema_version":1,"versions":[],"versions":[]}`, `the key "versions" more than once`},
		{"case variant", `{"schema_version":1,"Latest":"1.0.0"}`, `the field is spelled "latest"`},
		{"duplicate in version", `{"schema_version":1,"versions":[{"tag":"1.0.0","tag":"2.0.0"}]}`, `a version has the key "tag" more than once`},
		{"case variant in version", `{"schema_version":1,"versions":[{"Tag":"1.0.0"}]}`, `the field is spelled "tag"`},
	})

	// Unknown keys are ignored (forward compatibility), whatever they hold.
	for _, doc := range []string{
		`{"schema_version":1,"future":{"a":[1,2.5e3,-0,true,false,null,"s\n"],"b":{}},"x":[],"name":"a/b"}`,
		`{"schema_version":1,"name":"a/b","footprint":{"http":[{"port":1,"tls":true}]},"tarball":{"sha256":"a","size_bytes":1,"mirror":"m"}}`,
	} {
		if m, err := pack.ParseManifest([]byte(doc)); err != nil || m.Name != "a/b" {
			t.Errorf("unknown keys: %+v, %v", m, err)
		}
	}
}

func TestStrictDecodersRejectMalformedJSON(t *testing.T) {
	bad := []docCase{
		{"empty", ``, "not an object"},
		{"array", `[]`, "not an object"},
		{"null", `null`, "not an object"},
		{"trailing comma", `{"schema_version":1,}`, "expected a key"},
		{"trailing data", `{"schema_version":1} x`, "unexpected data after the document"},
		{"second document", `{"schema_version":1}{}`, "unexpected data after the document"},
		{"nul after", "{\"schema_version\":1}\x00", "unexpected data after the document"},
		{"unterminated", `{"schema_version":1`, "expected , or }"},
		{"missing colon", `{"schema_version" 1}`, "expected :"},
		{"unquoted key", `{schema_version:1}`, "expected a key"},
		{"single quotes", `{'schema_version':1}`, "expected a key"},
		{"comment", "{\"schema_version\":1 // one\n}", "expected , or }"},
		{"leading zero", `{"schema_version":01}`, "leading zero"},
		{"float version", `{"schema_version":1.0}`, "not an integer"},
		{"exponent version", `{"schema_version":1e0}`, "not an integer"},
		{"string version", `{"schema_version":"1"}`, "schema_version is not a number"},
		{"huge version", `{"schema_version":99999999999999999999}`, "not an integer"},
		{"wide version", `{"schema_version":4294967297}`, "out of range"},
		{"bare minus", `{"schema_version":-}`, "invalid number"},
		{"name not a string", `{"schema_version":1,"name":7}`, "name is not a string"},
		{"invalid utf-8", "{\"schema_version\":1,\"name\":\"a\xff\"}", "not valid UTF-8"},
		{"invalid utf-8 key", "{\"schema_version\":1,\"a\xff\":1}", "not valid UTF-8"},
		{"control character", "{\"schema_version\":1,\"name\":\"a\nb\"}", "control character"},
		{"bad escape", `{"schema_version":1,"name":"a\x"}`, "invalid escape"},
		{"bad unicode escape", `{"schema_version":1,"name":"\u12g4"}`, `invalid \u escape`},
		{"signed unicode escape", `{"schema_version":1,"name":"\u+123"}`, `invalid \u escape`},
		{"short unicode escape", `{"schema_version":1,"name":"\u12"}`, `\u escape`},
		{"lone high surrogate", `{"schema_version":1,"name":"\ud83d"}`, "unpaired surrogate"},
		{"lone low surrogate", `{"schema_version":1,"name":"\ude00"}`, "unpaired surrogate"},
		{"high surrogate twice", `{"schema_version":1,"name":"\ud83d\ud83d"}`, "unpaired surrogate"},
		{"unterminated string", `{"schema_version":1,"name":"abc`, "unterminated string"},
		{"bad literal in unknown", `{"schema_version":1,"x":nul}`, "unexpected character"},
		{"bad value in unknown", `{"schema_version":1,"x":[1,]}`, "unexpected character"},
		{"unknown object without colon", `{"schema_version":1,"x":{"a" 1}}`, "expected :"},
		{"unknown array without comma", `{"schema_version":1,"x":[1 2]}`, "expected , or ]"},
		{"unknown object without comma", `{"schema_version":1,"x":{"a":1 "b":2}}`, "expected , or }"},
		{"unknown object bad key", `{"schema_version":1,"x":{1:2}}`, "expected a key"},
		{"unterminated unknown", `{"schema_version":1,"x":`, "unexpected end"},
		{"bad string in unknown", "{\"schema_version\":1,\"x\":\"\x01\"}", "control character"},
		{"number with dot only", `{"schema_version":1,"x":1.}`, "invalid number"},
		{"number with bare exponent", `{"schema_version":1,"x":1e}`, "invalid number"},
	}
	runDocCases(t, parseManifestErr, bad)
	runDocCases(t, parseInfoErr, bad)
	runDocCases(t, parseIndexErr, bad)

	runDocCases(t, parseManifestErr, []docCase{
		{"footprint array", `{"schema_version":1,"footprint":[]}`, "footprint is not an object"},
		{"protocol not array", `{"schema_version":1,"footprint":{"http":{}}}`, "the footprint of http is not an array"},
		{"endpoint not object", `{"schema_version":1,"footprint":{"http":[1]}}`, "an endpoint is not an object"},
		{"port string", `{"schema_version":1,"footprint":{"http":[{"port":"80"}]}}`, "a port is not a number"},
		{"port out of range", `{"schema_version":1,"footprint":{"http":[{"port":4294967376}]}}`, "out of range"},
		{"paths not array", `{"schema_version":1,"footprint":{"http":[{"paths":"/x"}]}}`, "paths is not an array"},
		{"path not string", `{"schema_version":1,"footprint":{"http":[{"paths":[1]}]}}`, "an entry of paths is not a string"},
		{"tarball not object", `{"schema_version":1,"tarball":"x"}`, "tarball is not an object"},
		{"size not number", `{"schema_version":1,"tarball":{"size_bytes":"1"}}`, "size_bytes is not a number"},
		{"passive_ports not object", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":[50000,50999]}]}}`, "passive_ports is not an object"},
		{"passive_ports without to", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":50000}}]}}`, `needs both "from" and "to"`},
		{"passive_ports from twice", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":1,"from":2,"to":3}}]}}`, "more than once"},
		{"passive_ports string", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":"1","to":3}}]}}`, "a passive port is not a number"},
		{"passive_ports zero", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":0,"to":3}}]}}`, "out of range"},
		{"passive_ports wider than an int32", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":4294967297,"to":4294967298}}]}}`, "out of range"},
		{"port below int32", `{"schema_version":1,"footprint":{"http":[{"port":-4294967216}]}}`, "out of range"},
		{"passive_ports past 65535", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":65000,"to":65536}}]}}`, "out of range"},
		{"passive_ports backwards", `{"schema_version":1,"footprint":{"ftp":[{"port":21,"passive_ports":{"from":50999,"to":50000}}]}}`, "from 50999 down to 50000"},
		{"old schema", `{"schema_version":0}`, "unsupported schema_version 0"},
		{"new schema", `{"schema_version":2}`, "unsupported schema_version 2"},
	})
	runDocCases(t, parseInfoErr, []docCase{
		{"mocks not array", `{"schema_version":1,"mocks":{}}`, "mocks is not an array"},
		{"mock not object", `{"schema_version":1,"mocks":["m"]}`, "a mock is not an object"},
		{"tags not array", `{"schema_version":1,"tags":"a"}`, "tags is not an array"},
		{"new schema", `{"schema_version":2}`, "unsupported schema_version 2"},
	})
	runDocCases(t, parseIndexErr, []docCase{
		{"versions not array", `{"schema_version":1,"versions":{}}`, "versions is not an array"},
		{"version not object", `{"schema_version":1,"versions":["1.0.0"]}`, "a version is not an object"},
		{"bad time", `{"schema_version":1,"versions":[{"tag":"1.0.0","published_at":"yesterday"}]}`, "not an RFC 3339 time"},
		{"new schema", `{"schema_version":2}`, "unsupported schema_version 2"},
	})
}

// repeatJSON returns `[e,e,...]` with n elements.
func repeatJSON(element string, n int) string {
	if n == 0 {
		return "[]"
	}
	return "[" + strings.Repeat(element+",", n-1) + element + "]"
}

// TestStrictDecodersEnforceElementLimits pins every decoded-size limit at
// its boundary: exactly the limit is read, one more is refused.
func TestStrictDecodersEnforceElementLimits(t *testing.T) {
	type limit struct {
		name  string
		parse func([]byte) error
		doc   func(n int) string
		max   int
		want  string
	}
	str := func(n int) string { return `"` + strings.Repeat("a", n) + `"` }
	nest := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	keys := func(n int, value string) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, `,"k%d":%s`, i, value)
		}
		return b.String()
	}
	limits := []limit{
		{"info mocks", parseInfoErr, func(n int) string { return `{"schema_version":1,"mocks":` + repeatJSON("{}", n) + `}` }, pack.MaxInfoMocks, "mocks has too many entries (more than 10000)"},
		{"info tags", parseInfoErr, func(n int) string { return `{"schema_version":1,"tags":` + repeatJSON(`""`, n) + `}` }, 64, "tags has too many entries"},
		{"info tag length", parseInfoErr, func(n int) string { return `{"schema_version":1,"tags":[` + str(n) + `]}` }, 128, "an entry of tags is longer than 128 bytes"},
		{"info description", parseInfoErr, func(n int) string { return `{"schema_version":1,"description":` + str(n) + `}` }, 16 << 10, "description is longer than 16384 bytes"},
		{"info license", parseInfoErr, func(n int) string { return `{"schema_version":1,"license":` + str(n) + `}` }, 256, "license is longer than 256 bytes"},
		{"info owner", parseInfoErr, func(n int) string { return `{"schema_version":1,"owner":` + str(n) + `}` }, 256, "owner is longer than 256 bytes"},
		{"info name", parseInfoErr, func(n int) string { return `{"schema_version":1,"name":` + str(n) + `}` }, 257, "name is longer than 257 bytes"},
		{"info tag", parseInfoErr, func(n int) string { return `{"schema_version":1,"tag":` + str(n) + `}` }, 128, "tag is longer than 128 bytes"},
		{"mock id", parseInfoErr, func(n int) string { return `{"schema_version":1,"mocks":[{"id":` + str(n) + `}]}` }, 1024, "a mock's id is longer than 1024 bytes"},
		{"mock protocol", parseInfoErr, func(n int) string { return `{"schema_version":1,"mocks":[{"protocol":` + str(n) + `}]}` }, 64, "a mock's protocol is longer than 64 bytes"},
		{"mock surface", parseInfoErr, func(n int) string { return `{"schema_version":1,"mocks":[{"surface":` + str(n) + `}]}` }, 8192, "a mock's surface is longer than 8192 bytes"},

		{"index versions", parseIndexErr, func(n int) string { return `{"schema_version":1,"versions":` + repeatJSON("{}", n) + `}` }, pack.MaxIndexVersions, "versions has too many entries (more than 10000)"},
		{"index name", parseIndexErr, func(n int) string { return `{"schema_version":1,"name":` + str(n) + `}` }, 257, "name is longer than 257 bytes"},
		{"index latest", parseIndexErr, func(n int) string { return `{"schema_version":1,"latest":` + str(n) + `}` }, 128, "latest is longer than 128 bytes"},
		{"version tag", parseIndexErr, func(n int) string { return `{"schema_version":1,"versions":[{"tag":` + str(n) + `}]}` }, 128, "tag is longer than 128 bytes"},
		{"version sha256", parseIndexErr, func(n int) string { return `{"schema_version":1,"versions":[{"sha256":` + str(n) + `}]}` }, 64, "sha256 is longer than 64 bytes"},

		{"manifest name", parseManifestErr, func(n int) string { return `{"schema_version":1,"name":` + str(n) + `}` }, 257, "name is longer than 257 bytes"},
		{"manifest tag", parseManifestErr, func(n int) string { return `{"schema_version":1,"tag":` + str(n) + `}` }, 128, "tag is longer than 128 bytes"},
		{"manifest entrypoint", parseManifestErr, func(n int) string { return `{"schema_version":1,"entrypoint":` + str(n) + `}` }, 255, "entrypoint is longer than 255 bytes"},
		{"manifest min version", parseManifestErr, func(n int) string { return `{"schema_version":1,"mockly_min_version":` + str(n) + `}` }, 128, "mockly_min_version is longer than 128 bytes"},
		{"manifest sha256", parseManifestErr, func(n int) string { return `{"schema_version":1,"tarball":{"sha256":` + str(n) + `}}` }, 64, "sha256 is longer than 64 bytes"},
		{"endpoints of one protocol", parseManifestErr, func(n int) string {
			return `{"schema_version":1,"footprint":{"http":` + repeatJSON("{}", n) + `}}`
		}, pack.MaxFootprintEndpoints, "the footprint of http has too many entries (more than 4096)"},
		{"endpoints across protocols", parseManifestErr, func(n int) string {
			return `{"schema_version":1,"footprint":{"a":` + repeatJSON("{}", n/2) + `,"b":` + repeatJSON("{}", n-n/2) + `}}`
		}, pack.MaxFootprintEndpoints, "the footprint has more than 4096 endpoints"},
		{"paths of one endpoint", parseManifestErr, func(n int) string {
			return `{"schema_version":1,"footprint":{"http":[{"paths":` + repeatJSON(`""`, n) + `}]}}`
		}, pack.MaxFootprintSurfaces, "more than 16384"},
		{"paths and services across endpoints", parseManifestErr, func(n int) string {
			return `{"schema_version":1,"footprint":{"http":[{"paths":` + repeatJSON(`""`, n/2) + `}],"grpc":[{"services":` + repeatJSON(`""`, n-n/2) + `}]}}`
		}, pack.MaxFootprintSurfaces, "the footprint lists more than 16384 paths and services"},
		{"path length", parseManifestErr, func(n int) string { return `{"schema_version":1,"footprint":{"http":[{"paths":[` + str(n) + `]}]}}` }, 4096, "an entry of paths is longer than 4096 bytes"},
		{"service length", parseManifestErr, func(n int) string { return `{"schema_version":1,"footprint":{"g":[{"services":[` + str(n) + `]}]}}` }, 4096, "an entry of services is longer than 4096 bytes"},
		{"protocol name", parseManifestErr, func(n int) string { return `{"schema_version":1,"footprint":{` + str(n) + `:[]}}` }, 64, "a protocol longer than 64 bytes"},
		{"protocols", parseManifestErr, func(n int) string { return `{"schema_version":1,"footprint":{"p":[]` + keys(n-1, "[]") + `}}` }, pack.MaxJSONObjectKeys, "footprint has more than 64 keys"},
		{"object keys", parseManifestErr, func(n int) string { return `{"schema_version":1` + keys(n-1, "0") + `}` }, pack.MaxJSONObjectKeys, "manifest.json has more than 64 keys"},
		{"key length", parseManifestErr, func(n int) string { return `{"schema_version":1,` + str(n) + `:0}` }, 128, "a key is longer than 128 bytes"},
		// The document object is one level; an unknown value may add 15.
		{"nesting of unknown values", parseManifestErr, func(n int) string { return `{"schema_version":1,"x":` + nest(n) + `}` }, pack.MaxJSONDepth - 1, "nested more than 16 levels deep"},
		{"nesting of unknown objects", parseInfoErr, func(n int) string {
			return `{"schema_version":1,"x":` + strings.Repeat(`{"a":`, n) + "0" + strings.Repeat("}", n) + `}`
		}, pack.MaxJSONDepth - 1, "nested more than 16 levels deep"},
	}
	for _, l := range limits {
		t.Run(l.name, func(t *testing.T) {
			if err := l.parse([]byte(l.doc(l.max))); err != nil {
				t.Fatalf("exactly the limit (%d) is refused: %v", l.max, err)
			}
			err := l.parse([]byte(l.doc(l.max + 1)))
			if err == nil || !strings.Contains(err.Error(), l.want) {
				t.Fatalf("one over the limit (%d): err = %v, want %q", l.max+1, err, l.want)
			}
		})
	}
}

// TestStrictDecoderStopsAtTheLimit: the element over a limit is refused
// before anything after it is looked at — the reader does not first decode
// the whole document. Malformed JSON right behind the limit goes unnoticed.
func TestStrictDecoderStopsAtTheLimit(t *testing.T) {
	doc := `{"schema_version":1,"mocks":` + strings.TrimSuffix(repeatJSON("{}", pack.MaxInfoMocks+1), "]") + `,{"id": this is not JSON`
	err := parseInfoErr([]byte(doc))
	if err == nil || !strings.Contains(err.Error(), "too many entries") {
		t.Fatalf("err = %v, want the element limit (not a syntax error from further on)", err)
	}
	start := time.Now()
	huge := `{"schema_version":1,"description":"` + strings.Repeat("a", 2<<20)
	if err := parseInfoErr([]byte(huge)); err == nil || !strings.Contains(err.Error(), "description is longer than") {
		t.Fatalf("err = %v, want the string limit (not: unterminated string)", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s", took)
	}
}

func TestJSONEscapedLenMatchesEncodingJSON(t *testing.T) {
	for _, s := range []string{"", "plain", `q"b\s`, "<a>&", "tab\tnl\ncr\r", "\b\f", "\x01\x1f", "\u00e9\u6587\U0001f600", "\u2028\u2029", "re:^/b/(?P<id>\\d+)$"} {
		out, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := pack.JSONEscapedLen(s), len(out)-2; got != want {
			t.Errorf("JSONEscapedLen(%q) = %d, encoding/json writes %d (%s)", s, got, want, out)
		}
	}
}
