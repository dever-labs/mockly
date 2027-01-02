// Package openapi generates a starter set of HTTP mocks from an OpenAPI 3.x
// document, so a consumer can point `mockly generate` at a real spec and
// get a runnable config instead of hand-writing every mock.
//
// For every operation (path + method) it picks a representative response
// (preferring 2xx status codes) and derives a response body: it uses the
// response's example/examples when present, falling back to a plausible
// value synthesised from the JSON schema (strings, numbers, booleans,
// objects and arrays, including resolved $ref, allOf/oneOf/anyOf, enum and
// format hints). Operations with no usable response are skipped with a
// warning rather than failing the whole generation.
package openapi

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/schemaexample"
)

// httpMethods are the operations recognised on a PathItem, in the order
// they're emitted for a given path (for deterministic output).
var httpMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE"}

// Result is the outcome of generating mocks from an OpenAPI document.
type Result struct {
	Mocks    []config.HTTPMock
	Warnings []string
}

// Generate parses the OpenAPI 3.x document at specPath (YAML or JSON, local
// file) and returns one HTTP mock per operation it could derive a response
// for.
//
// External $refs (to other files or URLs) are deliberately left disabled
// (the kin-openapi loader default): a spec is often downloaded from an
// untrusted source, and resolving external refs would let it make mockly
// read arbitrary local files or issue SSRF-style requests to internal/cloud
// metadata endpoints on the user's behalf. Only refs within the document
// itself (#/components/...) are resolved.
func Generate(specPath string) (*Result, error) {
	loader := openapi3.NewLoader()

	doc, err := loader.LoadFromFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("parsing OpenAPI spec %q: %w", specPath, err)
	}

	res := &Result{}
	if doc.Paths == nil {
		return res, nil
	}

	paths := doc.Paths.Map()
	sortedPaths := make([]string, 0, len(paths))
	for p := range paths {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)

	usedIDs := map[string]int{}

	for _, p := range sortedPaths {
		item := paths[p]
		if item == nil {
			continue
		}
		ops := item.Operations()
		for _, method := range httpMethods {
			op, ok := ops[method]
			if !ok || op == nil {
				continue
			}
			mock, warn := generateMock(method, p, op)
			if warn != "" {
				res.Warnings = append(res.Warnings, warn)
			}
			if mock == nil {
				continue
			}
			mock.ID = uniqueID(usedIDs, mock.ID)
			res.Mocks = append(res.Mocks, *mock)
		}
	}

	return res, nil
}

// uniqueID appends a numeric suffix to id if it was already used, so
// generated mocks never collide (e.g. two operations with the same
// sanitised operationId).
func uniqueID(used map[string]int, id string) string {
	n := used[id]
	used[id]++
	if n == 0 {
		return id
	}
	return fmt.Sprintf("%s-%d", id, n+1)
}

func generateMock(method, path string, op *openapi3.Operation) (*config.HTTPMock, string) {
	id := mockID(method, path, op)

	status, resp := pickResponse(op.Responses)
	if resp == nil {
		return nil, fmt.Sprintf("%s %s: no response defined, skipped", method, path)
	}

	headers := map[string]string{}
	var body string
	var warning string

	if ct, mt := pickMediaType(resp.Content); mt != nil {
		headers["Content-Type"] = ct
		var err error
		body, err = exampleBody(ct, mt)
		if err != nil {
			warning = fmt.Sprintf("%s %s: %v", method, path, err)
		}
	}

	return &config.HTTPMock{
		ID:      id,
		Request: config.HTTPRequest{Method: method, Path: path},
		Response: config.HTTPResponse{
			Status:  status,
			Headers: headers,
			Body:    config.NewHTTPBodyLiteral(body),
		},
	}, warning
}

// mockID derives a stable, readable mock ID from the operation's
// operationId when present, otherwise from the method and path.
func mockID(method, path string, op *openapi3.Operation) string {
	base := op.OperationID
	if base == "" {
		base = method + " " + path
	}
	return slugify(base)
}

func slugify(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "mock"
	}
	return out
}

// pickResponse chooses the response to derive a mock from, preferring (in
// order) 200/201/202/204, any other 2xx, and finally whatever the
// lowest-sorted numeric status code is. A spec's "default" response (almost
// always an error/fallback schema, not a success case) is deliberately never
// used: returning it under a fabricated 200 would misrepresent the
// operation's actual behavior to anyone who runs the generated mock.
func pickResponse(responses *openapi3.Responses) (int, *openapi3.Response) {
	if responses == nil {
		return 0, nil
	}
	m := responses.Map()
	if len(m) == 0 {
		return 0, nil
	}

	for _, preferred := range []string{"200", "201", "202", "204"} {
		if ref, ok := m[preferred]; ok && ref != nil && ref.Value != nil {
			code, _ := strconv.Atoi(preferred)
			return code, ref.Value
		}
	}

	var codes []string
	for k := range m {
		if len(k) == 3 && k[0] == '2' {
			codes = append(codes, k)
		}
	}
	sort.Strings(codes)
	if len(codes) > 0 {
		ref := m[codes[0]]
		if ref != nil && ref.Value != nil {
			code, _ := strconv.Atoi(codes[0])
			return code, ref.Value
		}
	}

	// No 2xx response at all: fall back to the lowest-sorted *numeric*
	// status code present (e.g. an operation that only documents 404s).
	// "default" is excluded since it has no concrete status code of its own.
	var numeric []string
	for k := range m {
		if _, err := strconv.Atoi(k); err == nil {
			numeric = append(numeric, k)
		}
	}
	sort.Strings(numeric)
	if len(numeric) == 0 {
		return 0, nil
	}
	ref := m[numeric[0]]
	if ref == nil || ref.Value == nil {
		return 0, nil
	}
	code, _ := strconv.Atoi(numeric[0])
	return code, ref.Value
}

// pickMediaType chooses application/json (or the first +json/json-like
// type), falling back to the first media type in the content map.
func pickMediaType(content openapi3.Content) (string, *openapi3.MediaType) {
	if len(content) == 0 {
		return "", nil
	}
	if mt, ok := content["application/json"]; ok {
		return "application/json", mt
	}
	var keys []string
	for k := range content {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.Contains(k, "json") {
			return k, content[k]
		}
	}
	return keys[0], content[keys[0]]
}

func isTextualContentType(ct string) bool {
	switch {
	case strings.Contains(ct, "json"),
		strings.Contains(ct, "xml"),
		strings.HasPrefix(ct, "text/"),
		strings.Contains(ct, "x-www-form-urlencoded"):
		return true
	default:
		return false
	}
}

// exampleBody returns the response body for media type mt served as ct.
//
//   - A string example of a non-JSON type is the body verbatim: an XML or
//     plain-text document, a CSV, or the content of a binary type.
//   - A JSON type's example written as a string that already holds a JSON
//     object or array is used as-is rather than encoded a second time.
//   - A binary type without a string example gets an empty body and an
//     error saying so, which the caller turns into a warning.
//   - Anything else is JSON-encoded. That includes a structured example (or
//     schema value) of an XML or text type, which has no faithful encoding
//     there: a JSON rendering is still closer to the intended payload than
//     no body at all, and it is what earlier versions served.
func exampleBody(ct string, mt *openapi3.MediaType) (string, error) {
	value, explicit := exampleValue(mt)
	str, isString := value.(string)
	isJSON := isJSONContentType(ct)
	switch {
	case !isJSON && explicit && isString:
		return str, nil
	case !isTextualContentType(ct):
		// A schema's placeholder string is no stand-in for a binary body.
		return "", fmt.Errorf("response content-type %q isn't textual and has no string example, body left empty", ct)
	case isJSON && explicit && isString && isJSONDocument(str):
		return str, nil
	case !isJSON && isString:
		// The schema's value for a text type, e.g. type: string.
		return str, nil
	case value == nil:
		return "", nil
	}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding example body: %w", err)
	}
	return string(encoded), nil
}

// isJSONContentType reports whether ct is JSON (application/json, or a
// +json/json-like type such as application/problem+json).
func isJSONContentType(ct string) bool {
	return strings.Contains(ct, "json")
}

// isJSONDocument reports whether s is a JSON object or array.
func isJSONDocument(s string) bool {
	t := strings.TrimSpace(s)
	return (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Valid([]byte(t))
}

// exampleValue returns the best example for a media type: an explicit
// example, else the first (by name) of its named examples that has an
// inline value, else one synthesised from the schema. explicit reports
// whether the value came from the spec's example/examples rather than the
// schema.
func exampleValue(mt *openapi3.MediaType) (value any, explicit bool) {
	if mt.Example != nil {
		return mt.Example, true
	}
	keys := make([]string, 0, len(mt.Examples))
	for k := range mt.Examples {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// An example with only an externalValue (a URL Mockly doesn't
		// fetch) has no Value.Value; the next one may.
		if ex := mt.Examples[k]; ex != nil && ex.Value != nil && ex.Value.Value != nil {
			return ex.Value.Value, true
		}
	}
	if mt.Schema != nil {
		return schemaexample.Generate(mt.Schema, 0), false
	}
	return nil, false
}
