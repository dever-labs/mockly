// Package engine provides the core request matching logic and response rendering
// used by all protocol servers.
package engine

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	htmltemplate "html/template"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/state"
)

// regexCache caches compiled regexes by pattern to avoid recompiling per request.
var regexCache sync.Map // map[string]*regexp.Regexp

// templateCache caches parsed templates by template string.
var templateCache sync.Map // map[nsKey]*template.Template

// CachedRegex returns a cached *regexp.Regexp for pattern, compiling on first use.
// Exported so protocol servers can share the same cache without reimporting regexp.
func CachedRegex(pattern string) (*regexp.Regexp, error) {
	return compiledRegex(pattern)
}

// compiledRegex returns a cached *regexp.Regexp for pattern, compiling it on first use.
func compiledRegex(pattern string) (*regexp.Regexp, error) {
	if v, ok := regexCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	regexCache.Store(pattern, re)
	return re, nil
}

// cachedTemplate returns a cached *template.Template for tmpl, parsing it on first use.
// Templates are cached per namespace: the functions a template calls are
// bound to the namespace of its source (see BuildFuncMapFor).
func cachedTemplate(ns, tmpl string) (*template.Template, error) {
	key := nsKey{ns, tmpl}
	if v, ok := templateCache.Load(key); ok {
		return v.(*template.Template), nil
	}
	t, err := template.New("response").Funcs(BuildFuncMapFor(ns)).Parse(tmpl)
	if err != nil {
		return nil, err
	}
	templateCache.Store(key, t)
	return t, nil
}

// htmlTemplateCache caches parsed html/template.Templates by template
// string, mirroring templateCache. Kept separate because html/template and
// text/template are distinct types.
var htmlTemplateCache sync.Map // map[nsKey]*htmltemplate.Template

// cachedHTMLTemplate returns a cached *htmltemplate.Template for tmpl,
// parsing it on first use. html/template shares text/template's {{ }}
// syntax and FuncMap type, but contextually HTML/JS/CSS/URL-escapes every
// interpolated value based on where it appears in the markup — used for
// text/html responses so request-derived data (query/headers/body/path
// params) reflected into a templated HTML body can't inject markup or
// script into the page.
func cachedHTMLTemplate(ns, tmpl string) (*htmltemplate.Template, error) {
	key := nsKey{ns, tmpl}
	if v, ok := htmlTemplateCache.Load(key); ok {
		return v.(*htmltemplate.Template), nil
	}
	t, err := htmltemplate.New("response").Funcs(BuildFuncMapFor(ns)).Parse(tmpl)
	if err != nil {
		return nil, err
	}
	htmlTemplateCache.Store(key, t)
	return t, nil
}

// MatchResult is the result of matching a request against a set of mocks.
type MatchResult struct {
	Matched bool
	MockID  string
	// Index is the matched mock's position in the list HTTPMatch was given,
	// and Source its source ("" for the local config, else a pack). Ids are
	// only unique within a source, so the mock is found by Index, and
	// anything kept per mock is keyed by Source and MockID.
	Index      int
	Source     string
	Body       string
	Headers    map[string]string
	Status     int
	Delay      time.Duration
	Fault      *config.MockFault
	Stream     *config.HTTPStream
	PathParams map[string]string // named path parameter captures (e.g. {region} → "fr-par")
	// BodyErr is set when the mock's body.file could not be read; Body is
	// then empty and the caller answers an error instead (see
	// RenderHTTPBody).
	BodyErr error
}

// HTTPMatch attempts to find the first HTTPMock matching the given request fields.
// It respects state conditions when a Store is provided.
func HTTPMatch(
	mocks []config.HTTPMock,
	method, path string,
	query map[string][]string,
	headers map[string]string,
	body string,
	store *state.Store,
) (MatchResult, bool) {
	// querySingle carries the first value per query key, used for templating
	// and auth checks (which have always been single-value; repeated-value
	// matching is opt-in via matchQuery below and doesn't affect these).
	querySingle := firstQueryValues(query)
	for i, m := range mocks {
		if !matchMethod(m.Request.Method, method) {
			continue
		}
		pathMatched, pathParams := MatchRequestPath(m.Request.PathPrefix, m.Request.Path, m.Request.PathRegex, path)
		if !pathMatched {
			continue
		}
		if !matchHeaders(m.Request.Headers, headers) {
			continue
		}
		if !matchQuery(m.Request.Query, query) {
			continue
		}
		if m.Request.Body != "" && !matchBody(m.Request.Body, body) {
			continue
		}
		if len(m.Request.BodyJSON) > 0 && !matchBodyJSON(m.Request.BodyJSON, body) {
			continue
		}
		if len(m.Request.BodyForm) > 0 && !matchBodyForm(m.Request.BodyForm, body, headers) {
			continue
		}
		if len(m.Request.BodyMultipart) > 0 && !matchBodyMultipart(m.Request.BodyMultipart, body, headers) {
			continue
		}
		if len(m.Request.BodyXML) > 0 && !matchBodyXML(m.Request.BodyXML, body) {
			continue
		}
		if !MatchState(m.State, store, m.Source) {
			continue
		}
		if m.Request.Auth != nil && !matchAuth(m.Request.Auth, headers, querySingle) {
			continue
		}

		req := RequestContext{
			Method:     method,
			Path:       path,
			Query:      querySingle,
			Headers:    headers,
			Body:       body,
			PathParams: pathParams,
			Namespace:  m.Source,
		}

		rendered, bodyContentType, bodyErr := RenderHTTPBody(m.Response.Body, req, getHeader(m.Response.Headers, "Content-Type"))

		renderedHeaders := make(map[string]string, len(m.Response.Headers))
		for k, v := range m.Response.Headers {
			rv, herr := renderTemplate(v, req)
			if herr != nil {
				rv = v
			}
			renderedHeaders[k] = rv
		}
		if bodyContentType != "" && !hasHeader(renderedHeaders, "Content-Type") {
			renderedHeaders["Content-Type"] = bodyContentType
		}

		status := m.Response.Status
		if status == 0 {
			status = 200
		}

		return MatchResult{
			Matched:    true,
			MockID:     m.ID,
			Index:      i,
			Source:     m.Source,
			Body:       rendered,
			Headers:    renderedHeaders,
			Status:     status,
			Delay:      m.Response.Delay.Duration,
			Fault:      m.Fault,
			Stream:     m.Response.Stream,
			PathParams: pathParams,
			BodyErr:    bodyErr,
		}, true
	}
	return MatchResult{}, false
}

// NearMiss describes why a candidate mock did not match a request, for
// opt-in debugging when no mock matches at all (see HTTPDiagnose).
type NearMiss struct {
	MockID string `json:"mock_id"`
	Reason string `json:"reason"`
}

// httpDiagnoseTopN caps the number of near-miss candidates HTTPDiagnose
// reports, keeping output readable even with many configured mocks.
const httpDiagnoseTopN = 3

// HTTPDiagnose re-evaluates every mock against a request that failed to
// match anything, and reports the first check that rejected each one
// (method → path → headers → query → body → body_json → body_multipart →
// body_xml → state → auth),
// ranked by how many checks each mock passed before failing (closest
// candidates first). It is intended for opt-in debugging only (e.g. behind
// a "?debug=true" request flag) and is not used on the normal hot path, so
// it's fine for it to be less optimized than HTTPMatch.
func HTTPDiagnose(
	mocks []config.HTTPMock,
	method, path string,
	query map[string][]string,
	headers map[string]string,
	body string,
	store *state.Store,
) []NearMiss {
	querySingle := firstQueryValues(query)

	type candidate struct {
		NearMiss
		depth int
	}
	candidates := make([]candidate, 0, len(mocks))

	for _, m := range mocks {
		depth := 0
		reason := "matches all checks (unexpected — check mock ordering/state)"

	evaluate:
		for {
			if !matchMethod(m.Request.Method, method) {
				want := m.Request.Method
				if want == "" {
					want = "*"
				}
				reason = fmt.Sprintf("method mismatch: mock requires %q, got %q", want, method)
				break evaluate
			}
			depth++

			if pathMatched, _ := MatchRequestPath(m.Request.PathPrefix, m.Request.Path, m.Request.PathRegex, path); !pathMatched {
				under := ""
				if m.Request.PathPrefix != "" {
					under = fmt.Sprintf(" (under path prefix %q)", m.Request.PathPrefix)
				}
				if m.Request.PathRegex != "" {
					reason = fmt.Sprintf("path_regex %q%s did not match %q", m.Request.PathRegex, under, path)
				} else {
					reason = fmt.Sprintf("path %q%s did not match %q", m.Request.Path, under, path)
				}
				break evaluate
			}
			depth++

			if !matchHeaders(m.Request.Headers, headers) {
				reason = firstFailingHeader(m.Request.Headers, headers)
				break evaluate
			}
			depth++

			if !matchQuery(m.Request.Query, query) {
				reason = firstFailingQuery(m.Request.Query, query)
				break evaluate
			}
			depth++

			if m.Request.Body != "" && !matchBody(m.Request.Body, body) {
				reason = fmt.Sprintf("body did not match pattern %q", m.Request.Body)
				break evaluate
			}
			depth++

			if len(m.Request.BodyJSON) > 0 && !matchBodyJSON(m.Request.BodyJSON, body) {
				reason = "body_json field(s) did not match"
				break evaluate
			}
			depth++

			if len(m.Request.BodyForm) > 0 && !matchBodyForm(m.Request.BodyForm, body, headers) {
				reason = "body_form field(s) did not match"
				break evaluate
			}
			depth++

			if len(m.Request.BodyMultipart) > 0 && !matchBodyMultipart(m.Request.BodyMultipart, body, headers) {
				reason = "body_multipart field(s) did not match"
				break evaluate
			}
			depth++

			if len(m.Request.BodyXML) > 0 && !matchBodyXML(m.Request.BodyXML, body) {
				reason = "body_xml field(s) did not match"
				break evaluate
			}
			depth++

			if !MatchState(m.State, store, m.Source) {
				reason = "state condition not satisfied"
				break evaluate
			}
			depth++

			if m.Request.Auth != nil && !matchAuth(m.Request.Auth, headers, querySingle) {
				reason = "authentication failed"
				break evaluate
			}
			depth++
			break evaluate
		}

		candidates = append(candidates, candidate{NearMiss{MockID: m.ID, Reason: reason}, depth})
	}

	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].depth > candidates[j].depth })

	if len(candidates) > httpDiagnoseTopN {
		candidates = candidates[:httpDiagnoseTopN]
	}
	out := make([]NearMiss, len(candidates))
	for i, c := range candidates {
		out[i] = c.NearMiss
	}
	return out
}

// firstFailingHeader returns a human-readable reason for the first configured
// header that didn't match, for use by HTTPDiagnose.
func firstFailingHeader(want, got map[string]string) string {
	for k, v := range want {
		actual, ok := got[k]
		if !ok {
			canonical := http.CanonicalHeaderKey(k)
			actual, ok = got[canonical]
		}
		if !ok {
			return fmt.Sprintf("header %q was not present", k)
		}
		if !matchPattern(v, actual) {
			return fmt.Sprintf("header %q value %q did not match %q", k, actual, v)
		}
	}
	return "header mismatch"
}

// firstFailingQuery returns a human-readable reason for the first configured
// query param that didn't match, for use by HTTPDiagnose.
func firstFailingQuery(want map[string]string, got map[string][]string) string {
	for k, v := range want {
		values, ok := got[k]
		if v == queryAbsent {
			if ok && len(values) > 0 {
				return fmt.Sprintf("query %q must be absent but was present", k)
			}
			continue
		}
		if !ok || len(values) == 0 {
			return fmt.Sprintf("query %q was not present", k)
		}
		matched := false
		for _, actual := range values {
			if v == "*" || matchQueryValue(v, actual) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Sprintf("query %q value(s) %v did not match %q", k, values, v)
		}
	}
	return "query mismatch"
}

// WSMatch finds the first WebSocketRule matching the given message text.
//
// Deprecated: kept for backward compatibility; prefer WSMatchFrame, which is
// opcode-aware and also supports binary frame matching.
func WSMatch(rules []config.WebSocketRule, message string) (config.WebSocketRule, bool) {
	for _, r := range rules {
		if matchPattern(r.Match, message) {
			return r, true
		}
	}
	return config.WebSocketRule{}, false
}

// WSMatchFrame finds the first WebSocketRule matching the given frame.
// isBinary indicates whether the frame was a binary (opcode 0x2) frame as
// opposed to a text (opcode 0x1) frame.
//
// A rule with MatchBinary set only matches binary frames, comparing the raw
// payload bytes against the base64-decoded MatchBinary value exactly (no
// wildcard/regex support, matching real binary-protocol testing needs); it
// is skipped entirely for text frames or when the bytes don't match. A rule
// without MatchBinary falls back to Match, evaluated against the frame's
// payload as text regardless of opcode — identical to the pre-existing
// WSMatch behavior (including an empty Match acting as a match-any
// wildcard), so existing text-only configs are unaffected.
func WSMatchFrame(rules []config.WebSocketRule, isBinary bool, data []byte) (config.WebSocketRule, bool) {
	for _, r := range rules {
		if r.MatchBinary != "" {
			if !isBinary {
				continue
			}
			want, err := base64.StdEncoding.DecodeString(r.MatchBinary)
			if err != nil {
				continue
			}
			if bytes.Equal(data, want) {
				return r, true
			}
			continue
		}
		if matchPattern(r.Match, string(data)) {
			return r, true
		}
	}
	return config.WebSocketRule{}, false
}

// MatchPath is the exported form of matchPath for use by protocol servers
// that perform their own path/URI matching outside of HTTPMatch.
func MatchPath(pattern, path string) (bool, map[string]string) {
	return matchPath(pattern, path)
}

// StripPathPrefix applies a mock's path prefix (config.HTTPRequest.PathPrefix)
// to a request path. The path is under the prefix when it is the prefix
// itself or continues with "/" right after it — a whole-segment match, so
// "/pay" covers "/pay" and "/pay/x" but neither "/payments" nor "/pay-v2".
// It returns what follows the prefix, always starting with "/" ("/" when
// nothing follows), which is what the mock's own path pattern is matched
// against. An empty prefix leaves the path as it is.
func StripPathPrefix(prefix, path string) (rest string, ok bool) {
	switch {
	case prefix == "":
		return path, true
	case path == prefix:
		return "/", true
	case strings.HasPrefix(path, prefix) && path[len(prefix)] == '/':
		return path[len(prefix):], true
	}
	return "", false
}

// MatchRequestPath is the one place a request path is matched against a
// mock's path fields: prefix (may be empty) is stripped first, see
// StripPathPrefix, and the remainder is matched against pathRegex if set,
// else against pattern (see matchPath) — both exactly as written in the
// mock, never rewritten. A mock with a prefix therefore matches precisely
// prefix + what it matched without one, and nothing outside the prefix.
func MatchRequestPath(prefix, pattern, pathRegex, path string) (bool, map[string]string) {
	rest, ok := StripPathPrefix(prefix, path)
	if !ok {
		return false, nil
	}
	if pathRegex != "" {
		re, err := compiledRegex(pathRegex)
		return err == nil && re.MatchString(rest), nil
	}
	return matchPath(pattern, rest)
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

func matchMethod(want, got string) bool {
	if want == "" || want == "*" {
		return true
	}
	return strings.EqualFold(want, got)
}

// matchPath supports exact matches, prefix wildcards (/*), mid-segment wildcards,
// named parameters, and regex (/re:…).
//
// Wildcard rules:
//   - "/*" suffix  – matches the prefix and any path beneath it (multi-segment).
//   - "*" segment  – each * matches exactly one path segment (no slashes);
//     the total segment count must match.
//   - "{name}"     – like * but also captures the segment value in the params map
//     (e.g. "{region}" on "fr-par" → {"region":"fr-par"}).
func matchPath(pattern, path string) (bool, map[string]string) {
	if pattern == "" || pattern == "*" {
		return true, nil
	}
	if strings.HasPrefix(pattern, "re:") {
		re, err := compiledRegex(strings.TrimPrefix(pattern, "re:"))
		if err != nil {
			return false, nil
		}
		return re.MatchString(path), nil
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "/*")
		matched := path == prefix || strings.HasPrefix(path, prefix+"/")
		return matched, nil
	}
	if strings.Contains(pattern, "*") || (strings.Contains(pattern, "{") && strings.Contains(pattern, "}")) {
		return matchPathSegments(pattern, path)
	}
	return pattern == path, nil
}

// matchPathSegments splits pattern and path on "/" and matches segment by
// segment. A "*" pattern segment matches exactly one path segment (anonymous
// wildcard). A "{name}" segment also matches one segment and captures its value
// under the given name (e.g. "{id}" on "42" → params["id"]="42").
func matchPathSegments(pattern, path string) (bool, map[string]string) {
	pp := strings.Split(pattern, "/")
	sp := strings.Split(path, "/")
	if len(pp) != len(sp) {
		return false, nil
	}
	var params map[string]string
	for i, seg := range pp {
		if seg == "*" {
			continue
		}
		// {name} named parameter
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			if name := seg[1 : len(seg)-1]; name != "" {
				if params == nil {
					params = make(map[string]string)
				}
				params[name] = sp[i]
			}
			continue
		}
		if seg != sp[i] {
			return false, nil
		}
	}
	return true, params
}

func matchPattern(pattern, text string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "re:") {
		re, err := compiledRegex(strings.TrimPrefix(pattern, "re:"))
		if err != nil {
			return false
		}
		return re.MatchString(text)
	}
	return strings.Contains(text, pattern)
}

// hasHeader reports whether headers already contains a key equal to name,
// ignoring case (HTTP header names are case-insensitive).
func hasHeader(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// getHeader looks up a header by name, case-insensitively, returning "" if
// absent.
func getHeader(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func matchHeaders(want, got map[string]string) bool {
	for k, v := range want {
		// HTTP header names are case-insensitive; normalise to canonical form.
		actual, ok := got[k]
		if !ok {
			// Try canonical form lookup (e.g. "content-type" → "Content-Type").
			canonical := http.CanonicalHeaderKey(k)
			actual, ok = got[canonical]
			if !ok {
				return false
			}
		}
		if !matchPattern(v, actual) {
			return false
		}
	}
	return true
}

// queryAbsent is a reserved query-matcher value asserting that a query
// parameter must NOT be present on the request at all.
const queryAbsent = "!present"

// matchQuery checks that all required query params are present in the request
// and satisfy the configured value/pattern.
//
// A configured value of "*" matches any value for that key. A "re:" prefix
// (mirroring the path/header/body regex convention) matches the value as a
// regular expression. "!present" asserts the key must be absent from the
// request entirely. When a request repeats a query key (e.g. "?tag=a&tag=b"),
// a match succeeds if ANY occurrence satisfies the configured value/pattern.
func matchQuery(want map[string]string, got map[string][]string) bool {
	for k, v := range want {
		values, ok := got[k]
		if v == queryAbsent {
			if ok && len(values) > 0 {
				return false
			}
			continue
		}
		if !ok || len(values) == 0 {
			return false
		}
		matched := false
		for _, actual := range values {
			if v == "*" || matchQueryValue(v, actual) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// matchQueryValue compares a single query value against a configured pattern,
// supporting the "re:" regex prefix in addition to exact equality.
func matchQueryValue(pattern, actual string) bool {
	if strings.HasPrefix(pattern, "re:") {
		re, err := compiledRegex(strings.TrimPrefix(pattern, "re:"))
		if err != nil {
			return false
		}
		return re.MatchString(actual)
	}
	return pattern == actual
}

// firstQueryValues collapses a multi-value query map to its first value per
// key, for use anywhere a single-value view is needed (templating, auth).
func firstQueryValues(query map[string][]string) map[string]string {
	if query == nil {
		return nil
	}
	out := make(map[string]string, len(query))
	for k, v := range query {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

func matchBody(pattern, body string) bool {
	return matchPattern(pattern, body)
}

// matchBodyJSON checks that dot-notation paths in want resolve to the expected
// values in the JSON body. The dot path "user.role" resolves to
// {"user":{"role":"..."}}.  Values are compared as strings; numeric JSON values
// are normalised (e.g. 42 == "42").
func matchBodyJSON(want map[string]string, body string) bool {
	if body == "" {
		return false
	}
	var root interface{}
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		return false
	}
	for dotPath, expected := range want {
		actual, ok := jsonPathGet(root, strings.Split(dotPath, "."))
		if !ok {
			return false
		}
		if expected == "*" {
			continue
		}
		if jsonValueString(actual) != expected {
			return false
		}
	}
	return true
}

// jsonPathGet traverses a decoded JSON value following the given key segments.
func jsonPathGet(v interface{}, path []string) (interface{}, bool) {
	if len(path) == 0 {
		return v, true
	}
	m, ok := v.(map[string]interface{})
	if !ok {
		return nil, false
	}
	next, ok := m[path[0]]
	if !ok {
		return nil, false
	}
	return jsonPathGet(next, path[1:])
}

// jsonValueString converts a decoded JSON value to a comparable string.
func jsonValueString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return "null"
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// formBodyFields parses body as application/x-www-form-urlencoded (per the
// Content-Type header, ignoring any charset parameter) into a flat
// map[string]interface{} of first-value-per-key fields, for use as the
// {{.request.body}} template value when the body isn't JSON. Mirrors how
// {{.request.query}} already collapses repeated values to their first
// occurrence. Returns an error if the Content-Type isn't form-urlencoded or
// the body can't be parsed as such, so callers can fall back appropriately.
func formBodyFields(body string, headers map[string]string) (map[string]interface{}, error) {
	contentType := getHeader(headers, "Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(mediaType, "application/x-www-form-urlencoded") {
		return nil, fmt.Errorf("content-type %q is not form-urlencoded", mediaType)
	}
	values, err := url.ParseQuery(body)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]interface{}, len(values))
	for k, v := range values {
		if len(v) > 0 {
			fields[k] = v[0]
		}
	}
	return fields, nil
}

// matchBodyForm checks that the named fields in want are present (and,
// unless "*" or a "re:" regex, equal) in an application/x-www-form-urlencoded
// request body — the classic encoding of an HTML <form method="post">
// submission (e.g. a payment page's card-details post-back). The
// Content-Type header must declare this encoding (ignoring any charset
// parameter); otherwise arbitrary non-form bodies could spuriously "match"
// since url.ParseQuery is lenient. If a field is repeated in the body
// (e.g. multiple same-named checkboxes), a match succeeds if ANY submitted
// value satisfies the configured value/pattern, mirroring matchQuery.
func matchBodyForm(want map[string]string, body string, headers map[string]string) bool {
	if body == "" {
		return false
	}
	contentType := getHeader(headers, "Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.EqualFold(mediaType, "application/x-www-form-urlencoded") {
		return false
	}
	values, err := url.ParseQuery(body)
	if err != nil {
		return false
	}
	for key, expected := range want {
		actuals, ok := values[key]
		if !ok || len(actuals) == 0 {
			return false
		}
		matched := false
		for _, actual := range actuals {
			if expected == "*" || matchQueryValue(expected, actual) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// matchBodyMultipart checks that the named fields/metadata in want are
// present (and, unless "*", equal) in a multipart/form-data request body.
// Text fields are keyed by their form field name (e.g. "name": "Alice").
// File parts are matched via "<field>.filename" and "<field>.content_type"
// (e.g. "avatar.filename": "*" asserts a file was uploaded under "avatar").
func matchBodyMultipart(want map[string]string, body string, headers map[string]string) bool {
	if body == "" {
		return false
	}
	contentType, ok := headers["Content-Type"]
	if !ok {
		contentType, ok = headers[http.CanonicalHeaderKey("content-type")]
	}
	if !ok {
		return false
	}
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	boundary, ok := params["boundary"]
	if !ok {
		return false
	}

	fields := map[string]string{}
	mr := multipart.NewReader(strings.NewReader(body), boundary)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
		name := part.FormName()
		if name == "" {
			continue
		}
		if filename := part.FileName(); filename != "" {
			fields[name+".filename"] = filename
			fields[name+".content_type"] = part.Header.Get("Content-Type")
		} else {
			data, rerr := io.ReadAll(part)
			if rerr != nil {
				return false
			}
			fields[name] = string(data)
		}
	}

	for key, expected := range want {
		actual, ok := fields[key]
		if !ok {
			return false
		}
		if expected == "*" {
			continue
		}
		if actual != expected {
			return false
		}
	}
	return true
}

// xmlNode is a minimal in-memory representation of a decoded XML element,
// used by matchBodyXML to resolve body_xml dot-notation paths.
type xmlNode struct {
	Attrs    map[string]string
	Text     string
	Children map[string]*xmlNode
}

// parseXMLBody decodes an XML document into a tree of xmlNode. Sibling
// elements that share a name overwrite one another (last one wins); only the
// first match per name is addressable via dot-notation paths, which is
// sufficient for the simple element/attribute assertions body_xml targets.
func parseXMLBody(body string) (*xmlNode, error) {
	dec := xml.NewDecoder(strings.NewReader(body))
	var root *xmlNode
	var stack []*xmlNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			node := &xmlNode{Attrs: map[string]string{}, Children: map[string]*xmlNode{}}
			for _, a := range t.Attr {
				node.Attrs[a.Name.Local] = a.Value
			}
			if len(stack) == 0 {
				root = node
			} else {
				stack[len(stack)-1].Children[t.Name.Local] = node
			}
			stack = append(stack, node)
		case xml.CharData:
			if len(stack) > 0 {
				if text := strings.TrimSpace(string(t)); text != "" {
					stack[len(stack)-1].Text += text
				}
			}
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("no XML root element found")
	}
	return root, nil
}

// xmlPathGet resolves a dot-notation path (mirroring jsonPathGet) against a
// decoded XML tree. A segment prefixed with "@" resolves to an attribute on
// the current element instead of descending into a child element, and must
// be the final segment in the path.
func xmlPathGet(node *xmlNode, path []string) (string, bool) {
	cur := node
	for i, seg := range path {
		if strings.HasPrefix(seg, "@") {
			v, ok := cur.Attrs[strings.TrimPrefix(seg, "@")]
			return v, ok
		}
		child, ok := cur.Children[seg]
		if !ok {
			return "", false
		}
		cur = child
		if i == len(path)-1 {
			return cur.Text, true
		}
	}
	return "", false
}

// matchBodyXML checks that dot-notation paths in want resolve to the
// expected text/attribute values in the XML body, mirroring matchBodyJSON.
func matchBodyXML(want map[string]string, body string) bool {
	if body == "" {
		return false
	}
	root, err := parseXMLBody(body)
	if err != nil {
		return false
	}
	for dotPath, expected := range want {
		actual, ok := xmlPathGet(root, strings.Split(dotPath, "."))
		if !ok {
			return false
		}
		if expected == "*" {
			continue
		}
		if actual != expected {
			return false
		}
	}
	return true
}

// MatchState reports whether a mock's state: condition holds. source is the
// mock's Source: the condition is read from that source's own namespace of
// the store ("" — the local config — is the store itself), so a pack's mocks
// neither see nor depend on state another source wrote. A nil condition or
// store always holds.
func MatchState(cond *config.StateCondition, store *state.Store, source string) bool {
	if cond == nil || store == nil {
		return true
	}
	v, _ := store.Namespace(source).Get(cond.Key)
	return v == cond.Value
}

// matchAuth validates the authentication credentials in the request against the
// configured HTTPAuth policy. Returns true when the credentials satisfy the policy.
// Auth type "ntlm" is handled at the server layer (3-step handshake); at the
// engine level it only checks that a type-3 Authenticate token is present.
func matchAuth(auth *config.HTTPAuth, headers map[string]string, query map[string]string) bool {
	if auth == nil {
		return true
	}
	switch strings.ToLower(auth.Type) {
	case "bearer":
		return matchBearerAuth(auth.Token, headers)
	case "basic":
		return matchBasicAuth(auth.Username, auth.Password, headers)
	case "api_key", "apikey":
		return matchAPIKey(auth.Header, auth.Query, auth.Value, headers, query)
	case "digest":
		// Only verify that a Digest Authorization header is present.
		// Full Digest validation (nonce, hash) is out of scope for a mock server.
		authHdr := authorizationHeader(headers)
		return strings.HasPrefix(strings.TrimSpace(authHdr), "Digest ")
	case "ntlm":
		// The server handles steps 1 and 2 of the handshake automatically.
		// At the engine level we only accept type-3 (Authenticate) tokens.
		authHdr := authorizationHeader(headers)
		return isNTLMType3(authHdr)
	}
	return false
}

// matchBearerAuth checks that the Authorization header carries a Bearer token
// matching the configured token pattern. An empty/missing token means "any".
func matchBearerAuth(wantToken string, headers map[string]string) bool {
	authHdr := authorizationHeader(headers)
	const prefix = "Bearer "
	if !strings.HasPrefix(authHdr, prefix) {
		return false
	}
	token := strings.TrimSpace(authHdr[len(prefix):])
	if wantToken == "" || wantToken == "*" {
		return token != ""
	}
	return matchAuthValue(wantToken, token)
}

// matchBasicAuth decodes the Basic Authorization header and compares the
// credentials. Empty username/password fields act as wildcards.
func matchBasicAuth(wantUser, wantPass string, headers map[string]string) bool {
	authHdr := authorizationHeader(headers)
	const prefix = "Basic "
	if !strings.HasPrefix(authHdr, prefix) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(authHdr[len(prefix):]))
	if err != nil {
		return false
	}
	parts := strings.SplitN(string(decoded), ":", 2)
	if len(parts) != 2 {
		return false
	}
	user, pass := parts[0], parts[1]
	if wantUser != "" && wantUser != "*" && user != wantUser {
		return false
	}
	if wantPass != "" && wantPass != "*" && pass != wantPass {
		return false
	}
	return true
}

// matchAPIKey checks for an API key in either a request header or query parameter.
func matchAPIKey(headerName, queryName, wantValue string, headers map[string]string, query map[string]string) bool {
	var got string
	switch {
	case headerName != "":
		got = headers[headerName]
		if got == "" {
			got = headers[http.CanonicalHeaderKey(headerName)]
		}
	case queryName != "":
		got = query[queryName]
	default:
		return false
	}
	if wantValue == "" || wantValue == "*" {
		return got != ""
	}
	return matchAuthValue(wantValue, got)
}

// matchAuthValue matches a token/key value against a configured pattern.
// Unlike matchPattern, plain strings are compared with exact equality — not as
// substrings — so a configured value of "secret" only matches the literal string
// "secret", not "my-secret-token". Regex ("re:…") patterns are still supported.
func matchAuthValue(pattern, value string) bool {
	if strings.HasPrefix(pattern, "re:") {
		re, err := compiledRegex(strings.TrimPrefix(pattern, "re:"))
		if err != nil {
			return false
		}
		return re.MatchString(value)
	}
	return pattern == value
}

// authorizationHeader returns the Authorization header value from the request
// headers map, trying both the canonical form and lowercase.
func authorizationHeader(headers map[string]string) string {
	if v, ok := headers["Authorization"]; ok {
		return v
	}
	return headers["authorization"]
}

// isNTLMType3 returns true when the Authorization header contains an NTLM
// type-3 (Authenticate) message, identified by the binary signature NTLMSSP\0\x03.
func isNTLMType3(authHdr string) bool {
	const prefix = "NTLM "
	if !strings.HasPrefix(authHdr, prefix) {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(authHdr[len(prefix):]))
	if err != nil || len(b) < 12 {
		return false
	}
	return string(b[:8]) == "NTLMSSP\x00" && b[8] == 0x03
}

// RequestContext carries the inbound request fields that are available inside
// response body / header templates.
type RequestContext struct {
	Method     string
	Path       string
	Query      map[string]string
	Headers    map[string]string
	Body       string
	PathParams map[string]string
	// Namespace is the source of the mock being rendered: "" for the local
	// config, the pack's reference (the mock's Source) for a pack's mock.
	// The template functions with lasting effect — state, state_set,
	// state_set_ttl, seq, jwt_sign, jwks_json — work on that namespace only.
	Namespace string
}

// buildTemplateContext assembles the data map passed to both the
// text/template and html/template renderers, so the two stay in sync.
func buildTemplateContext(req RequestContext) map[string]interface{} {
	// Parse body as JSON for {{.request.body.field}} access. Falls back to
	// form fields (e.g. for a payment page's card-details post-back, so a
	// receipt page can echo back "{{.request.body.card_number}}") and then
	// to an empty map, so templates don't panic on an unparseable body.
	var bodyJSON interface{}
	if err := json.Unmarshal([]byte(req.Body), &bodyJSON); err != nil {
		if form, ferr := formBodyFields(req.Body, req.Headers); ferr == nil {
			bodyJSON = form
		} else {
			bodyJSON = map[string]interface{}{}
		}
	}

	return map[string]interface{}{
		// Backward-compatible top-level keys.
		"query":   req.Query,
		"headers": req.Headers,
		"body":    req.Body,
		// Namespaced request context.
		"request": map[string]interface{}{
			"method":  req.Method,
			"path":    req.Path,
			"query":   req.Query,
			"headers": req.Headers,
			"body":    bodyJSON,
			"params":  req.PathParams,
		},
	}
}

// templateExecutor is the subset of *text/template.Template and
// *html/template.Template shared by the two renderers below — both types
// satisfy it, so executeTemplate can run either without caring which.
type templateExecutor interface {
	Execute(wr io.Writer, data any) error
}

// executeTemplate runs tmpl's already-parsed template t (either a
// text/template or an html/template — see templateExecutor) against req's
// context and returns the rendered string, or an error if execution fails.
// Shared by renderTemplate and renderTemplateHTML so the two only differ in
// which package parsed/cached t.
func executeTemplate(t templateExecutor, req RequestContext) (string, error) {
	var buf bytes.Buffer
	if err := t.Execute(&buf, buildTemplateContext(req)); err != nil {
		return "", fmt.Errorf("executing template: %w", err)
	}
	return buf.String(), nil
}

// renderTemplate executes a Go text/template against a context that includes
// both the legacy top-level keys (query, headers, body) and a nested
// "request" key with method, path, params, and the body parsed as JSON (or,
// for an application/x-www-form-urlencoded body, as form fields — see
// formBodyFields).
func renderTemplate(tmpl string, req RequestContext) (string, error) {
	if !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}
	t, err := cachedTemplate(req.Namespace, tmpl)
	if err != nil {
		return "", fmt.Errorf("parsing template: %w", err)
	}
	return executeTemplate(t, req)
}

// renderTemplateHTML is renderTemplate's HTML-escaping counterpart: it uses
// html/template instead of text/template, so every interpolated value
// (query/header/body/path-param data, which is attacker-controlled in a
// real deployment) is contextually HTML/JS/CSS/URL-escaped based on where
// it appears in the markup, instead of written byte-for-byte. The static
// markup around it is untouched. Used wherever a response's Content-Type
// is text/html, so a mock that reflects request data into an HTML page
// (e.g. a worked checkout-page example) can't be used to inject markup or
// script into that page.
func renderTemplateHTML(tmpl string, req RequestContext) (string, error) {
	if !strings.Contains(tmpl, "{{") {
		return tmpl, nil
	}
	t, err := cachedHTMLTemplate(req.Namespace, tmpl)
	if err != nil {
		return "", fmt.Errorf("parsing template: %w", err)
	}
	return executeTemplate(t, req)
}

// Render is the exported counterpart of renderTemplate for use by protocol
// servers that need to template-render a string outside of HTTPMatch
// (e.g. sequence entry bodies/headers and scenario patch bodies/headers).
// On template error it returns the original string unchanged.
func Render(tmpl string, req RequestContext) string {
	out, err := renderTemplate(tmpl, req)
	if err != nil {
		return tmpl
	}
	return out
}

// RenderHTML is Render's HTML-escaping counterpart (see renderTemplateHTML):
// use it instead of Render wherever tmpl is written into a text/html
// response, so request-derived data reflected into it is contextually
// escaped rather than injected as raw markup/script. On template error it
// returns the original string unchanged, same as Render.
func RenderHTML(tmpl string, req RequestContext) string {
	out, err := renderTemplateHTML(tmpl, req)
	if err != nil {
		return tmpl
	}
	return out
}

// IsHTMLContentType reports whether ct names (ignoring parameters like
// charset and case) a browser-executable HTML media type — text/html or
// application/xhtml+xml (XHTML is parsed and its <script> content executed
// identically to text/html by browsers) — used to decide whether a
// response field should be rendered through the HTML-escaping template
// engine (RenderHTML/renderTemplateHTML) instead of the raw one.
func IsHTMLContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		lc := strings.ToLower(ct)
		return strings.Contains(lc, "text/html") || strings.Contains(lc, "application/xhtml+xml")
	}
	return strings.EqualFold(mt, "text/html") || strings.EqualFold(mt, "application/xhtml+xml")
}

// RenderErr is the error-returning counterpart of Render, for callers that
// need to distinguish "rendered successfully" from "template failed to
// execute" instead of silently falling back to the unrendered literal — for
// example a webhook URL built from an optional, caller-supplied field
// (e.g. "{{ (index .request.body.webhooks 0).url }}") that isn't present on
// every request: callers can use the error to skip the action entirely
// rather than attempting it against a broken literal template string.
func RenderErr(tmpl string, req RequestContext) (string, error) {
	return renderTemplate(tmpl, req)
}

// RenderHTTPBody resolves body (a literal string or a body.file reference
// — see config.HTTPBody) and, unless its content is a binary format (see
// config.IsBinaryContentType), renders it through the same {{ }} template
// engine as every other response field — the HTML-escaping one (see
// renderTemplateHTML) when the resolved or declared Content-Type is
// text/html, so request-derived data reflected into an HTML page is
// contextually escaped rather than injected as raw markup/script;
// otherwise the plain, unescaped one, unchanged from before. It returns
// the rendered content and, for a file reference, its inferred
// Content-Type (empty for a plain literal, since callers already control
// Content-Type via Headers in that case). If the referenced file can't be
// read (e.g. deleted after config load, or a pack's cached file gone), err
// says why — with the file's path, so it is for the operator's log only,
// never for the response: the caller answers a 500 naming just the mock.
//
// declaredContentType is the mock's own (unrendered) "Content-Type" header
// value, if any — used as a fallback binary-format/HTML signal, since a
// body.file/body.dir reference's inferred Content-Type (from Resolve) is
// unavailable for a Literal body (e.g. one built by "mockly add page",
// which transfers binary assets like images/fonts as literal content, not
// a path reference — see config.ExpandDirToLiteralMocks). Without this,
// a literal binary body would be handed to the template engine, which is
// usually harmless (renderTemplate only parses/executes content containing
// a literal "{{" byte sequence, and a parse/execution failure falls back
// to the original, unrendered bytes) but isn't a guarantee for arbitrary
// binary data that happens to both contain "{{" and parse as valid
// (if nonsensical) template syntax.
func RenderHTTPBody(body config.HTTPBody, req RequestContext, declaredContentType string) (rendered string, contentType string, err error) {
	content, ct, err := body.Resolve()
	if err != nil {
		return "", "", err
	}
	if config.IsBinaryContentType(ct) || config.IsBinaryContentType(declaredContentType) {
		return content, ct, nil
	}
	if IsHTMLContentType(ct) || IsHTMLContentType(declaredContentType) {
		out, rerr := renderTemplateHTML(content, req)
		if rerr != nil {
			return content, ct, nil
		}
		return out, ct, nil
	}
	out, rerr := renderTemplate(content, req)
	if rerr != nil {
		return content, ct, nil
	}
	return out, ct, nil
}
