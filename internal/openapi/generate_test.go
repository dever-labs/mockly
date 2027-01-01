package openapi

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerate_Petstore(t *testing.T) {
	res, err := Generate("testdata/petstore.yaml")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", res.Warnings)
	}

	byID := map[string]int{}
	for i, m := range res.Mocks {
		byID[m.ID] = i
	}

	wantIDs := []string{"listpets", "createpet", "getpet", "deletepet"}
	for _, id := range wantIDs {
		if _, ok := byID[id]; !ok {
			t.Errorf("missing mock for operation %q; got mocks: %+v", id, res.Mocks)
		}
	}

	list := res.Mocks[byID["listpets"]]
	if list.Request.Method != "GET" || list.Request.Path != "/pets" {
		t.Errorf("listpets request = %+v", list.Request)
	}
	if list.Response.Status != 200 {
		t.Errorf("listpets status = %d, want 200", list.Response.Status)
	}
	var arr []map[string]any
	if err := json.Unmarshal([]byte(list.Response.Body.Literal), &arr); err != nil {
		t.Fatalf("listpets body not valid JSON array: %v (body=%s)", err, list.Response.Body.Literal)
	}
	if len(arr) != 1 {
		t.Fatalf("listpets body = %d items, want 1", len(arr))
	}
	pet := arr[0]
	if pet["id"] != float64(42) {
		t.Errorf("pet.id = %v, want 42 (from schema example)", pet["id"])
	}
	if pet["name"] != "string" {
		t.Errorf("pet.name = %v, want placeholder \"string\"", pet["name"])
	}
	if pet["status"] != "available" {
		t.Errorf("pet.status = %v, want first enum value \"available\"", pet["status"])
	}
	if pet["createdAt"] != "2024-01-01T00:00:00Z" {
		t.Errorf("pet.createdAt = %v, want date-time placeholder", pet["createdAt"])
	}

	get := res.Mocks[byID["getpet"]]
	if get.Request.Method != "GET" || get.Request.Path != "/pets/{petId}" {
		t.Errorf("getpet request = %+v, want GET /pets/{petId}", get.Request)
	}

	del := res.Mocks[byID["deletepet"]]
	if del.Response.Status != 204 {
		t.Errorf("deletepet status = %d, want 204", del.Response.Status)
	}
	if del.Response.Body.Literal != "" {
		t.Errorf("deletepet body = %q, want empty (no content)", del.Response.Body.Literal)
	}
}

func TestGenerate_MissingFile(t *testing.T) {
	if _, err := Generate("testdata/does-not-exist.yaml"); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

// TestGenerate_DefaultOnlyResponseIsSkipped ensures an operation whose only
// documented response is "default" (conventionally an error/fallback
// schema) is skipped with a warning rather than being turned into a mock
// that fabricates a 200 success response.
func TestGenerate_DefaultOnlyResponseIsSkipped(t *testing.T) {
	res, err := Generate("testdata/default-only.yaml")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(res.Mocks) != 0 {
		t.Errorf("mocks = %+v, want none (default-only response should be skipped)", res.Mocks)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly 1", res.Warnings)
	}
}

// TestGenerate_RejectsExternalRefs ensures a spec that tries to resolve a
// $ref outside the document (e.g. a URL pointing at a cloud metadata
// endpoint) fails loudly instead of mockly silently following it, which
// would expose the caller to SSRF or local file disclosure when generating
// mocks from an untrusted/downloaded spec.
func TestGenerate_RejectsExternalRefs(t *testing.T) {
	_, err := Generate("testdata/external-ref.yaml")
	if err == nil {
		t.Fatal("expected an error for a spec with an external $ref, got nil")
	}
}

func TestUniqueID_AppendsSuffixOnCollision(t *testing.T) {
	used := map[string]int{}
	ids := []string{uniqueID(used, "x"), uniqueID(used, "x"), uniqueID(used, "x")}
	want := []string{"x", "x-2", "x-3"}
	for i := range ids {
		if ids[i] != want[i] {
			t.Errorf("uniqueID call %d = %q, want %q", i, ids[i], want[i])
		}
	}
}

// TestGenerate_Examples covers where a response body comes from: the media
// type's example, its named examples (the first by name with an inline
// value, also through a $ref), and, for non-JSON types, a string example
// served verbatim rather than JSON-encoded.
func TestGenerate_Examples(t *testing.T) {
	res, err := Generate("testdata/examples.yaml")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	byID := map[string]int{}
	for i, m := range res.Mocks {
		byID[m.ID] = i
	}
	body := func(id string) string {
		t.Helper()
		i, ok := byID[id]
		if !ok {
			t.Fatalf("no mock %q; got %+v", id, res.Mocks)
		}
		return res.Mocks[i].Response.Body.Literal
	}
	jsonBody := func(id string) map[string]any {
		t.Helper()
		var v map[string]any
		if err := json.Unmarshal([]byte(body(id)), &v); err != nil {
			t.Fatalf("%s: body %q is not a JSON object: %v", id, body(id), err)
		}
		return v
	}

	if v := jsonBody("mediaexample"); v["name"] != "from-media-example" || v["id"] != float64(7) {
		t.Errorf("mediaexample body = %v, want the media type's example", v)
	}
	if v := jsonBody("namedexamples"); v["name"] != "from-named-example" {
		t.Errorf("namedexamples body = %v, want the first named example with an inline value", v)
	}
	if v := jsonBody("refexample"); v["name"] != "from-components" {
		t.Errorf("refexample body = %v, want the $ref'd example", v)
	}
	if got := body("jsonstringexample"); got != `{"type":"about:blank","status":200}` {
		t.Errorf("jsonstringexample body = %q, want the JSON string example as-is (not encoded again)", got)
	}
	for id, want := range map[string]string{
		"xmlexample":    "<pet><id>1</id></pet>",
		"textexamples":  "hello, world",
		"textschema":    "id,name\n1,rex",
		"binaryexample": "raw-bytes",
	} {
		if got := body(id); got != want {
			t.Errorf("%s body = %q, want %q verbatim", id, got, want)
		}
	}
	for id, ct := range map[string]string{"xmlexample": "application/xml", "textexamples": "text/plain", "binaryschema": "image/png"} {
		if got := res.Mocks[byID[id]].Response.Headers["Content-Type"]; got != ct {
			t.Errorf("%s Content-Type = %q, want %q", id, got, ct)
		}
	}

	// A structured value for an XML type keeps being JSON-encoded, as
	// before: closer to the intended payload than no body.
	if v := jsonBody("xmlobjectschema"); v["id"] != float64(0) {
		t.Errorf("xmlobjectschema body = %v, want the schema's value JSON-encoded", v)
	}

	// A binary type without a string example: empty, with a warning.
	if got := body("binaryschema"); got != "" {
		t.Errorf("binaryschema body = %q, want empty", got)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "GET /binary-schema:") {
		t.Errorf("warnings = %q, want exactly one, for GET /binary-schema", res.Warnings)
	}
}
