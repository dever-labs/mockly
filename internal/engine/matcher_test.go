package engine_test

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/state"
)

// helper to call HTTPMatch with nil query/headers for brevity in existing tests.
func match(mocks []config.HTTPMock, method, path string, store *state.Store) (engine.MatchResult, bool) {
	return engine.HTTPMatch(mocks, method, path, nil, nil, "", store)
}

func TestHTTPMatch_ExactPath(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/users"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`[]`)},
	}}

	result, ok := match(mocks, "GET", "/api/users", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Status != 200 {
		t.Fatalf("want status 200, got %d", result.Status)
	}
	if result.Body != `[]` {
		t.Fatalf("unexpected body %q", result.Body)
	}
}

func TestHTTPMatch_NoMatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/users"},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := match(mocks, "POST", "/api/users", nil)
	if ok {
		t.Fatal("expected no match for wrong method")
	}
}

func TestHTTPMatch_WildcardPath(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/*"},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := match(mocks, "GET", "/api/users/123", nil)
	if !ok {
		t.Fatal("expected match for wildcard path")
	}
}

func TestHTTPMatch_MidSegmentWildcard(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/regions/*/emails"},
		Response: config.HTTPResponse{Status: 200},
	}}

	// Should match: wildcard replaces exactly one segment.
	if _, ok := match(mocks, "GET", "/regions/fr-par/emails", nil); !ok {
		t.Error("expected match for /regions/fr-par/emails")
	}
	if _, ok := match(mocks, "GET", "/regions/us-east/emails", nil); !ok {
		t.Error("expected match for /regions/us-east/emails")
	}

	// Should not match: different segment count.
	if _, ok := match(mocks, "GET", "/regions/fr-par/other/emails", nil); ok {
		t.Error("expected no match for /regions/fr-par/other/emails (extra segment)")
	}
	if _, ok := match(mocks, "GET", "/regions/emails", nil); ok {
		t.Error("expected no match for /regions/emails (missing segment)")
	}
}

func TestHTTPMatch_DeepMidSegmentWildcard(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/*/users/*/profile"},
		Response: config.HTTPResponse{Status: 200},
	}}

	if _, ok := match(mocks, "GET", "/api/v1/users/42/profile", nil); !ok {
		t.Error("expected match for /api/v1/users/42/profile")
	}
	if _, ok := match(mocks, "GET", "/api/v2/users/99/profile", nil); !ok {
		t.Error("expected match for /api/v2/users/99/profile")
	}
	if _, ok := match(mocks, "GET", "/api/v1/users/profile", nil); ok {
		t.Error("expected no match: segment count mismatch")
	}
}

func TestHTTPMatch_NamedWildcard(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/regions/{region}/emails"},
		Response: config.HTTPResponse{Status: 200},
	}}

	result, ok := match(mocks, "GET", "/regions/fr-par/emails", nil)
	if !ok {
		t.Fatal("expected match for named wildcard path")
	}
	if result.PathParams["region"] != "fr-par" {
		t.Errorf("expected PathParams[region]=fr-par, got %q", result.PathParams["region"])
	}

	result2, ok2 := match(mocks, "GET", "/regions/nl-ams/emails", nil)
	if !ok2 {
		t.Fatal("expected match for nl-ams")
	}
	if result2.PathParams["region"] != "nl-ams" {
		t.Errorf("expected PathParams[region]=nl-ams, got %q", result2.PathParams["region"])
	}

	// Segment count mismatch should not match.
	if _, ok3 := match(mocks, "GET", "/regions/fr-par/other/emails", nil); ok3 {
		t.Error("expected no match for extra segment")
	}
}

func TestHTTPMatch_MultipleNamedWildcards(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/{version}/users/{id}/profile"},
		Response: config.HTTPResponse{Status: 200},
	}}

	result, ok := match(mocks, "GET", "/api/v2/users/42/profile", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.PathParams["version"] != "v2" {
		t.Errorf("expected version=v2, got %q", result.PathParams["version"])
	}
	if result.PathParams["id"] != "42" {
		t.Errorf("expected id=42, got %q", result.PathParams["id"])
	}
}

func TestHTTPMatch_RegexPath(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: `re:^/api/users/\d+$`},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := match(mocks, "GET", "/api/users/42", nil)
	if !ok {
		t.Fatal("expected regex match")
	}
	_, no := match(mocks, "GET", "/api/users/abc", nil)
	if no {
		t.Fatal("expected no regex match for non-numeric id")
	}
}

func TestHTTPMatch_StateCondition(t *testing.T) {
	store := state.New()
	mocks := []config.HTTPMock{{
		ID:       "m-auth",
		Request:  config.HTTPRequest{Method: "GET", Path: "/me"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"user":"alice"}`)},
		State:    &config.StateCondition{Key: "authenticated", Value: "true"},
	}}

	_, ok := match(mocks, "GET", "/me", store)
	if ok {
		t.Fatal("expected no match when state condition not met")
	}

	store.Set("authenticated", "true")

	result, ok := match(mocks, "GET", "/me", store)
	if !ok {
		t.Fatal("expected match after state set")
	}
	if result.MockID != "m-auth" {
		t.Fatalf("unexpected mock ID %q", result.MockID)
	}
}

func TestHTTPMatch_Template(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/time"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"time":"{{now}}"}`)},
	}}
	result, ok := match(mocks, "GET", "/time", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Body == `{"time":"{{now}}"}` {
		t.Fatal("template was not rendered")
	}
}

func TestHTTPMatch_Template_SkipsBinaryLiteralWithContentTypeHeader(t *testing.T) {
	// A literal body (e.g. one produced by "mockly add page --file/--dir"
	// for a binary asset) has no file extension to infer a Content-Type
	// from, so config.IsBinaryContentType can't short-circuit templating
	// via HTTPBody.Resolve() alone. RenderHTTPBody must also honor an
	// explicit binary Content-Type header on the mock itself.
	raw := "\x89PNG\r\n{{now}}" // {{now}} is valid, executable template syntax, so without the
	// Content-Type-header fallback this would get silently rendered into a timestamp instead
	// of being served byte-for-byte as the binary asset it actually is.
	mocks := []config.HTTPMock{{
		ID:      "m1",
		Request: config.HTTPRequest{Method: "GET", Path: "/logo.png"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "image/png"},
			Body:    config.NewHTTPBodyLiteral(raw),
		},
	}}
	result, ok := match(mocks, "GET", "/logo.png", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Body != raw {
		t.Fatalf("expected raw binary literal untouched, got %q", result.Body)
	}
}

func TestHTTPMatch_Template_HTMLContentType_EscapesReflectedQuery(t *testing.T) {
	// A text/html response that reflects a query param must contextually
	// escape it (html/template), not inject it byte-for-byte, so a
	// malicious query value can't inject markup/script into the page.
	mocks := []config.HTTPMock{{
		ID:      "m1",
		Request: config.HTTPRequest{Method: "GET", Path: "/checkout"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/html"},
			Body:    config.NewHTTPBodyLiteral(`<p>Hello {{.query.name}}</p>`),
		},
	}}
	query := map[string][]string{"name": {`<script>alert(1)</script>`}}
	result, ok := engine.HTTPMatch(mocks, "GET", "/checkout", query, nil, "", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if strings.Contains(result.Body, "<script>") {
		t.Fatalf("expected query value to be HTML-escaped, got raw markup: %q", result.Body)
	}
	if !strings.Contains(result.Body, "&lt;script&gt;") {
		t.Fatalf("expected escaped script tag in body, got %q", result.Body)
	}
}

func TestHTTPMatch_Template_NonHTMLContentType_DoesNotEscape(t *testing.T) {
	// A JSON (or any non-HTML) response must keep reflecting request data
	// unescaped, exactly as before — HTML-escaping would corrupt it (e.g.
	// a quote inside a JSON string value wrongly becoming &#34;).
	mocks := []config.HTTPMock{{
		ID:      "m1",
		Request: config.HTTPRequest{Method: "GET", Path: "/echo"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    config.NewHTTPBodyLiteral(`{"name":"{{.query.name}}"}`),
		},
	}}
	query := map[string][]string{"name": {`O'Brien & <co>`}}
	result, ok := engine.HTTPMatch(mocks, "GET", "/echo", query, nil, "", nil)
	if !ok {
		t.Fatal("expected match")
	}
	want := `{"name":"O'Brien & <co>"}`
	if result.Body != want {
		t.Fatalf("expected unescaped reflection for non-HTML content type, got %q, want %q", result.Body, want)
	}
}

func TestHTTPMatch_QueryParams(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "admin",
			Request:  config.HTTPRequest{Method: "GET", Path: "/users", Query: map[string]string{"role": "admin"}},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"role":"admin"}`)},
		},
		{
			ID:       "any",
			Request:  config.HTTPRequest{Method: "GET", Path: "/users"},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"role":"any"}`)},
		},
	}

	// Should match the admin mock specifically
	q := map[string][]string{"role": {"admin"}}
	res, ok := engine.HTTPMatch(mocks, "GET", "/users", q, nil, "", nil)
	if !ok || res.MockID != "admin" {
		t.Fatalf("expected admin mock, got %q ok=%v", res.MockID, ok)
	}

	// No role → falls through to the wildcard mock
	res2, ok2 := engine.HTTPMatch(mocks, "GET", "/users", nil, nil, "", nil)
	if !ok2 || res2.MockID != "any" {
		t.Fatalf("expected any mock, got %q ok=%v", res2.MockID, ok2)
	}

	// Wildcard value
	mocks2 := []config.HTTPMock{{
		ID:       "page",
		Request:  config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"page": "*"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok3 := engine.HTTPMatch(mocks2, "GET", "/items", map[string][]string{"page": {"3"}}, nil, "", nil)
	if !ok3 {
		t.Fatal("expected wildcard query match")
	}
}

func TestHTTPMatch_BodyJSON(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "pay-gbp",
		Request:  config.HTTPRequest{Method: "POST", Path: "/pay", BodyJSON: map[string]string{"currency": "GBP", "user.role": "admin"}},
		Response: config.HTTPResponse{Status: 200},
	}}

	// Matching body
	body := `{"currency":"GBP","user":{"role":"admin"}}`
	res, ok := engine.HTTPMatch(mocks, "POST", "/pay", nil, nil, body, nil)
	if !ok || res.MockID != "pay-gbp" {
		t.Fatalf("expected pay-gbp match, got %q ok=%v", res.MockID, ok)
	}

	// Wrong currency
	body2 := `{"currency":"USD","user":{"role":"admin"}}`
	_, ok2 := engine.HTTPMatch(mocks, "POST", "/pay", nil, nil, body2, nil)
	if ok2 {
		t.Fatal("expected no match for wrong currency")
	}

	// Wildcard JSON value
	mocks2 := []config.HTTPMock{{
		ID:       "any-user",
		Request:  config.HTTPRequest{Method: "POST", Path: "/users", BodyJSON: map[string]string{"id": "*"}},
		Response: config.HTTPResponse{Status: 201},
	}}
	_, ok3 := engine.HTTPMatch(mocks2, "POST", "/users", nil, nil, `{"id":42}`, nil)
	if !ok3 {
		t.Fatal("expected wildcard body_json match")
	}
}

func TestHTTPMatch_BodyForm(t *testing.T) {
	formHeaders := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	mocks := []config.HTTPMock{{
		ID: "nets-checkout-declined",
		Request: config.HTTPRequest{
			Method:   "POST",
			Path:     "/checkout/123",
			BodyForm: map[string]string{"card_number": "re:.*0000$"},
		},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("declined")},
	}, {
		ID:       "nets-checkout-approved",
		Request:  config.HTTPRequest{Method: "POST", Path: "/checkout/123"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("approved")},
	}}

	// Card number ending in 0000 matches the regex-gated declined mock.
	res, ok := engine.HTTPMatch(mocks, "POST", "/checkout/123", nil, formHeaders, "card_number=4111000000000000&cvv=123", nil)
	if !ok || res.MockID != "nets-checkout-declined" {
		t.Fatalf("expected nets-checkout-declined match, got %q ok=%v", res.MockID, ok)
	}

	// A different card number falls through to the catch-all approved mock.
	res2, ok2 := engine.HTTPMatch(mocks, "POST", "/checkout/123", nil, formHeaders, "card_number=4111111111111111&cvv=123", nil)
	if !ok2 || res2.MockID != "nets-checkout-approved" {
		t.Fatalf("expected nets-checkout-approved match, got %q ok=%v", res2.MockID, ok2)
	}

	// Without the form Content-Type header, body_form must not match even
	// though the raw body is otherwise identical — avoids spurious matches
	// on non-form bodies that happen to contain "=" and "&".
	declinedOnly := []config.HTTPMock{mocks[0]}
	_, ok3 := engine.HTTPMatch(declinedOnly, "POST", "/checkout/123", nil, nil, "card_number=4111000000000000&cvv=123", nil)
	if ok3 {
		t.Fatal("expected no body_form match without a form Content-Type header")
	}

	// Wildcard and exact-match conventions.
	mocks2 := []config.HTTPMock{{
		ID:       "any-promo",
		Request:  config.HTTPRequest{Method: "POST", Path: "/checkout", BodyForm: map[string]string{"promo_code": "*", "terms": "accepted"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok4 := engine.HTTPMatch(mocks2, "POST", "/checkout", nil, formHeaders, "promo_code=SAVE10&terms=accepted", nil)
	if !ok4 {
		t.Fatal("expected wildcard+exact body_form match")
	}
	_, ok5 := engine.HTTPMatch(mocks2, "POST", "/checkout", nil, formHeaders, "promo_code=SAVE10&terms=declined", nil)
	if ok5 {
		t.Fatal("expected no match when a non-wildcard field value differs")
	}
	_, ok6 := engine.HTTPMatch(mocks2, "POST", "/checkout", nil, formHeaders, "terms=accepted", nil)
	if ok6 {
		t.Fatal("expected no match when a required field is absent entirely")
	}

	// Content-Type with a charset parameter (common for real browser-submitted
	// forms) must still be recognized as form-urlencoded.
	charsetHeaders := map[string]string{"Content-Type": "application/x-www-form-urlencoded; charset=UTF-8"}
	_, ok7 := engine.HTTPMatch(mocks2, "POST", "/checkout", nil, charsetHeaders, "promo_code=SAVE10&terms=accepted", nil)
	if !ok7 {
		t.Fatal("expected body_form match with a charset parameter on Content-Type")
	}
}

func TestHTTPMatch_BodyForm_TemplatesIntoResponse(t *testing.T) {
	// A payment-page receipt echoing back the submitted (masked) card number
	// — the use case from issue #203 — requires no new templating syntax,
	// just {{.request.body.FIELD}} against a form-urlencoded body.
	mocks := []config.HTTPMock{{
		ID:       "receipt",
		Request:  config.HTTPRequest{Method: "POST", Path: "/checkout"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`last4={{.request.body.card_number}}`)},
	}}
	headers := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	res, ok := engine.HTTPMatch(mocks, "POST", "/checkout", nil, headers, "card_number=0000", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if res.Body != "last4=0000" {
		t.Errorf("expected form field templated into body, got %q", res.Body)
	}
}

func TestHTTPMatch_QueryParamInBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "echo-param",
		Request:  config.HTTPRequest{Method: "GET", Path: "/echo"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"param":"{{.query.foo}}"}`)},
	}}
	query := map[string][]string{"foo": {"bar"}}
	result, ok := engine.HTTPMatch(mocks, "GET", "/echo", query, nil, "", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Body != `{"param":"bar"}` {
		t.Errorf("unexpected body: %q", result.Body)
	}
}

func TestHTTPMatch_QueryParamInResponseHeader(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "oauth-authorize",
		Request: config.HTTPRequest{Method: "GET", Path: "/authorize"},
		Response: config.HTTPResponse{
			Status: 302,
			Headers: map[string]string{
				"Location": "{{.query.redirect_uri}}?code=abc&state={{.query.state}}",
			},
		},
	}}
	query := map[string][]string{"redirect_uri": {"http://app.example.com/cb"}, "state": {"xyz123"}}
	result, ok := engine.HTTPMatch(mocks, "GET", "/authorize", query, nil, "", nil)
	if !ok {
		t.Fatal("expected match")
	}
	want := "http://app.example.com/cb?code=abc&state=xyz123"
	if result.Headers["Location"] != want {
		t.Errorf("want Location %q, got %q", want, result.Headers["Location"])
	}
}

func TestWSMatch(t *testing.T) {
	rules := []config.WebSocketRule{
		{Match: "ping", Respond: "pong"},
		{Match: "re:^bye", Close: true},
	}

	r, ok := engine.WSMatch(rules, "ping")
	if !ok || r.Respond != "pong" {
		t.Fatalf("expected pong rule, got %+v ok=%v", r, ok)
	}

	r2, ok2 := engine.WSMatch(rules, "bye now")
	if !ok2 || !r2.Close {
		t.Fatalf("expected close rule, got %+v ok=%v", r2, ok2)
	}

	_, ok3 := engine.WSMatch(rules, "hello")
	if ok3 {
		t.Fatal("expected no match")
	}
}

func TestWSMatchFrame_TextRuleMatchesTextFrame(t *testing.T) {
	rules := []config.WebSocketRule{
		{Match: "ping", Respond: "pong"},
	}
	r, ok := engine.WSMatchFrame(rules, false, []byte("ping"))
	if !ok || r.Respond != "pong" {
		t.Fatalf("expected pong rule, got %+v ok=%v", r, ok)
	}
}

func TestWSMatchFrame_TextRuleAlsoMatchesBinaryFrame(t *testing.T) {
	// Preserves pre-existing WSMatch behavior: a text-only rule is
	// opcode-agnostic, matching binary frame payloads as text too.
	rules := []config.WebSocketRule{
		{Match: "ping", Respond: "pong"},
	}
	r, ok := engine.WSMatchFrame(rules, true, []byte("ping"))
	if !ok || r.Respond != "pong" {
		t.Fatalf("expected pong rule, got %+v ok=%v", r, ok)
	}
}

func TestWSMatchFrame_BinaryRuleMatchesExactBytes(t *testing.T) {
	payload := []byte{0x01, 0x02, 0x03, 0xFF}
	rules := []config.WebSocketRule{
		{MatchBinary: base64.StdEncoding.EncodeToString(payload), RespondBinary: base64.StdEncoding.EncodeToString([]byte{0xAA})},
	}

	r, ok := engine.WSMatchFrame(rules, true, payload)
	if !ok || r.RespondBinary == "" {
		t.Fatalf("expected binary rule match, got %+v ok=%v", r, ok)
	}
}

func TestWSMatchFrame_BinaryRuleDoesNotMatchTextFrame(t *testing.T) {
	payload := []byte("hello")
	rules := []config.WebSocketRule{
		{MatchBinary: base64.StdEncoding.EncodeToString(payload)},
	}

	_, ok := engine.WSMatchFrame(rules, false, payload)
	if ok {
		t.Fatal("expected binary-only rule not to match a text frame even with identical bytes")
	}
}

func TestWSMatchFrame_BinaryRuleMismatchedBytes(t *testing.T) {
	rules := []config.WebSocketRule{
		{MatchBinary: base64.StdEncoding.EncodeToString([]byte{0x01, 0x02})},
	}

	_, ok := engine.WSMatchFrame(rules, true, []byte{0x01, 0x03})
	if ok {
		t.Fatal("expected no match for differing binary payload")
	}
}

func TestWSMatchFrame_InvalidBase64RuleSkipped(t *testing.T) {
	rules := []config.WebSocketRule{
		{MatchBinary: "not-valid-base64!!!"},
		{Match: "fallback", Respond: "ok"},
	}

	r, ok := engine.WSMatchFrame(rules, true, []byte("fallback"))
	if !ok || r.Respond != "ok" {
		t.Fatalf("expected fallback rule after skipping invalid base64 rule, got %+v ok=%v", r, ok)
	}
}

func TestHTTPMatch_QueryParams_MissingRequired(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "filtered",
		Request:  config.HTTPRequest{Method: "GET", Path: "/search", Query: map[string]string{"q": "*"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	// Request without the required query param should not match
	_, ok := engine.HTTPMatch(mocks, "GET", "/search", nil, nil, "", nil)
	if ok {
		t.Fatal("expected no match when required query param is absent")
	}
}

func TestHTTPMatch_QueryParams_ExtraParamsIgnored(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"type": "book"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	// Extra params in request beyond what mock requires should still match
	q := map[string][]string{"type": {"book"}, "page": {"2"}, "limit": {"10"}}
	_, ok := engine.HTTPMatch(mocks, "GET", "/items", q, nil, "", nil)
	if !ok {
		t.Fatal("expected match when request has extra query params beyond required ones")
	}
}

// TestHTTPMatch_OAuthAuthorize covers a realistic OAuth 2.0 authorization endpoint:
// the mock requires specific query params and reflects them in the redirect Location header.
func TestHTTPMatch_OAuthAuthorize(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "oauth-code-flow",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/oauth/authorize",
				Query: map[string]string{
					"response_type": "code",
					"client_id":     "my-client",
					"redirect_uri":  "*",
					"state":         "*",
				},
			},
			Response: config.HTTPResponse{
				Status: 302,
				Headers: map[string]string{
					"Location": "{{.query.redirect_uri}}?code=testcode&state={{.query.state}}",
				},
			},
		},
	}

	q := map[string][]string{
		"response_type": {"code"},
		"client_id":     {"my-client"},
		"redirect_uri":  {"https://app.example.com/callback"},
		"state":         {"random-state-42"},
	}

	result, ok := engine.HTTPMatch(mocks, "GET", "/oauth/authorize", q, nil, "", nil)
	if !ok {
		t.Fatal("expected OAuth mock to match")
	}
	if result.Status != 302 {
		t.Errorf("want status 302, got %d", result.Status)
	}
	wantLocation := "https://app.example.com/callback?code=testcode&state=random-state-42"
	if result.Headers["Location"] != wantLocation {
		t.Errorf("want Location %q, got %q", wantLocation, result.Headers["Location"])
	}

	// Wrong client_id should not match
	qWrong := map[string][]string{
		"response_type": {"code"},
		"client_id":     {"other-client"},
		"redirect_uri":  {"https://app.example.com/callback"},
		"state":         {"s"},
	}
	_, ok2 := engine.HTTPMatch(mocks, "GET", "/oauth/authorize", qWrong, nil, "", nil)
	if ok2 {
		t.Fatal("expected no match for wrong client_id")
	}
}

// ---------------------------------------------------------------------------
// Header matching
// ---------------------------------------------------------------------------

func TestHTTPMatch_HeaderMatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "auth",
		Request:  config.HTTPRequest{Method: "GET", Path: "/secure", Headers: map[string]string{"X-Auth": "secret"}},
		Response: config.HTTPResponse{Status: 200},
	}}

	// Matching header value → should match.
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, map[string]string{"X-Auth": "secret"}, "", nil)
	if !ok {
		t.Fatal("expected match with correct header")
	}

	// Wrong header value → should not match.
	_, ok2 := engine.HTTPMatch(mocks, "GET", "/secure", nil, map[string]string{"X-Auth": "wrong"}, "", nil)
	if ok2 {
		t.Fatal("expected no match with wrong header value")
	}

	// Missing header → should not match.
	_, ok3 := engine.HTTPMatch(mocks, "GET", "/secure", nil, nil, "", nil)
	if ok3 {
		t.Fatal("expected no match when required header is absent")
	}
}

// ---------------------------------------------------------------------------
// Body pattern matching
// ---------------------------------------------------------------------------

func TestHTTPMatch_BodyPattern(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "subscribe",
		Request:  config.HTTPRequest{Method: "POST", Path: "/events", Body: "subscribe"},
		Response: config.HTTPResponse{Status: 200},
	}}

	// Body contains the pattern → match.
	_, ok := engine.HTTPMatch(mocks, "POST", "/events", nil, nil, "please subscribe now", nil)
	if !ok {
		t.Fatal("expected match when body contains pattern")
	}

	// Body does not contain the pattern → no match.
	_, ok2 := engine.HTTPMatch(mocks, "POST", "/events", nil, nil, "cancel registration", nil)
	if ok2 {
		t.Fatal("expected no match when body does not contain pattern")
	}
}

func TestHTTPMatch_BodyPattern_Regex(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/data", Body: `re:\d{4}`},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, ok := engine.HTTPMatch(mocks, "POST", "/data", nil, nil, "code 1234 issued", nil)
	if !ok {
		t.Fatal("expected regex body match")
	}

	_, ok2 := engine.HTTPMatch(mocks, "POST", "/data", nil, nil, "no digits here", nil)
	if ok2 {
		t.Fatal("expected no regex body match")
	}
}

// ---------------------------------------------------------------------------
// matchBodyJSON edge cases
// ---------------------------------------------------------------------------

func TestHTTPMatch_BodyJSON_EmptyBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/x", BodyJSON: map[string]string{"key": "val"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := engine.HTTPMatch(mocks, "POST", "/x", nil, nil, "", nil)
	if ok {
		t.Fatal("expected no match for empty body with body_json requirement")
	}
}

func TestHTTPMatch_BodyJSON_InvalidJSON(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/x", BodyJSON: map[string]string{"key": "val"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := engine.HTTPMatch(mocks, "POST", "/x", nil, nil, "not json at all", nil)
	if ok {
		t.Fatal("expected no match for invalid JSON body")
	}
}

func TestHTTPMatch_BodyJSON_MissingNestedKey(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/x", BodyJSON: map[string]string{"user.role": "admin"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	// Flat body without nested structure.
	_, ok := engine.HTTPMatch(mocks, "POST", "/x", nil, nil, `{"user":"alice"}`, nil)
	if ok {
		t.Fatal("expected no match when nested key path does not exist")
	}
}

func TestHTTPMatch_BodyJSON_NumericValue(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/x", BodyJSON: map[string]string{"count": "42"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := engine.HTTPMatch(mocks, "POST", "/x", nil, nil, `{"count":42}`, nil)
	if !ok {
		t.Fatal("expected match for numeric JSON value compared as string")
	}
}

func TestHTTPMatch_BodyJSON_BoolValue(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "POST", Path: "/x", BodyJSON: map[string]string{"active": "true"}},
		Response: config.HTTPResponse{Status: 200},
	}}
	_, ok := engine.HTTPMatch(mocks, "POST", "/x", nil, nil, `{"active":true}`, nil)
	if !ok {
		t.Fatal("expected match for bool JSON value compared as string")
	}
}

// ---------------------------------------------------------------------------
// Default status 200 when response.status is 0
// ---------------------------------------------------------------------------

func TestHTTPMatch_DefaultStatus200(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/no-status"},
		Response: config.HTTPResponse{}, // status is 0 → should default to 200
	}}
	result, ok := engine.HTTPMatch(mocks, "GET", "/no-status", nil, nil, "", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Status != 200 {
		t.Errorf("expected default status 200, got %d", result.Status)
	}
}

// ---------------------------------------------------------------------------
// Render
// ---------------------------------------------------------------------------

func TestRender_WithTemplate(t *testing.T) {
	out := engine.Render(`{"id":"{{uuid}}"}`, engine.RequestContext{})
	if out == `{"id":"{{uuid}}"}` {
		t.Error("Render: template was not rendered")
	}
	if len(out) < 10 {
		t.Errorf("Render: output looks too short: %q", out)
	}
}

func TestRender_NoTemplate(t *testing.T) {
	in := `{"static":"value"}`
	out := engine.Render(in, engine.RequestContext{})
	if out != in {
		t.Errorf("Render: plain string modified unexpectedly, got %q", out)
	}
}

func TestRender_InvalidTemplate_ReturnsOriginal(t *testing.T) {
	in := `{{invalid template syntax`
	out := engine.Render(in, engine.RequestContext{})
	// On template error Render returns the original string unchanged.
	if out != in {
		t.Errorf("Render: expected original on error, got %q", out)
	}
}

func TestRender_QueryParam(t *testing.T) {
	out := engine.Render(`hello {{.query.name}}`, engine.RequestContext{Query: map[string]string{"name": "world"}})
	if out != "hello world" {
		t.Errorf("Render: unexpected output %q", out)
	}
}

// ---------------------------------------------------------------------------
// {name} brace syntax for named path params
// ---------------------------------------------------------------------------

func TestHTTPMatch_BraceNamedParam(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/regions/{region}/emails"},
		Response: config.HTTPResponse{Status: 200},
	}}

	result, ok := match(mocks, "GET", "/regions/fr-par/emails", nil)
	if !ok {
		t.Fatal("expected match for brace-style named param")
	}
	if result.PathParams["region"] != "fr-par" {
		t.Errorf("expected region=fr-par, got %q", result.PathParams["region"])
	}
}

func TestHTTPMatch_MultipleBraceParams(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/{version}/users/{id}"},
		Response: config.HTTPResponse{Status: 200},
	}}

	result, ok := match(mocks, "GET", "/api/v2/users/42", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.PathParams["version"] != "v2" {
		t.Errorf("expected version=v2, got %q", result.PathParams["version"])
	}
	if result.PathParams["id"] != "42" {
		t.Errorf("expected id=42, got %q", result.PathParams["id"])
	}
}

// ---------------------------------------------------------------------------
// path_regex field
// ---------------------------------------------------------------------------

func TestHTTPMatch_PathRegex(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", PathRegex: `^/regions/[a-z-]+/emails$`},
		Response: config.HTTPResponse{Status: 200},
	}}

	if _, ok := match(mocks, "GET", "/regions/fr-par/emails", nil); !ok {
		t.Error("expected match for path_regex")
	}
	if _, ok := match(mocks, "GET", "/regions/UPPER/emails", nil); ok {
		t.Error("expected no match: uppercase region")
	}
	if _, ok := match(mocks, "GET", "/regions/fr-par/other", nil); ok {
		t.Error("expected no match: wrong suffix")
	}
}

func TestHTTPMatch_PathRegex_NoMatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", PathRegex: `^/users/\d+$`},
		Response: config.HTTPResponse{Status: 200},
	}}

	if _, ok := match(mocks, "GET", "/users/alice", nil); ok {
		t.Fatal("expected no match for non-numeric path")
	}
}

// ---------------------------------------------------------------------------
// Request context templating: {{.request.*}}
// ---------------------------------------------------------------------------

func TestRender_RequestMethod(t *testing.T) {
	out := engine.Render(`{{.request.method}}`, engine.RequestContext{Method: "POST"})
	if out != "POST" {
		t.Errorf("expected POST, got %q", out)
	}
}

func TestRender_RequestPath(t *testing.T) {
	out := engine.Render(`{{.request.path}}`, engine.RequestContext{Path: "/users/42"})
	if out != "/users/42" {
		t.Errorf("expected /users/42, got %q", out)
	}
}

func TestRender_RequestPathParam(t *testing.T) {
	out := engine.Render(`{{.request.params.region}}`, engine.RequestContext{
		PathParams: map[string]string{"region": "fr-par"},
	})
	if out != "fr-par" {
		t.Errorf("expected fr-par, got %q", out)
	}
}

func TestRender_RequestQuery(t *testing.T) {
	ctx := engine.RequestContext{
		Query: map[string]string{"page": "3"},
	}
	got := engine.Render("page={{.request.query.page}}", ctx)
	if got != "page=3" {
		t.Errorf("want page=3, got %q", got)
	}
}

func TestRender_RequestHeader(t *testing.T) {
	ctx := engine.RequestContext{
		Headers: map[string]string{"X-Token": "secret-123"},
	}
	got := engine.Render(`token={{index .request.headers "X-Token"}}`, ctx)
	if got != "token=secret-123" {
		t.Errorf("want token=secret-123, got %q", got)
	}
}

func TestRender_RequestBodyField(t *testing.T) {
	out := engine.Render(`{{.request.body.project_id}}`, engine.RequestContext{
		Body: `{"project_id":"proj-abc"}`,
	})
	if out != "proj-abc" {
		t.Errorf("expected proj-abc, got %q", out)
	}
}

func TestRender_RequestBodyField_NonJSON(t *testing.T) {
	// Non-JSON body falls back to empty map; missing key renders as "<no value>".
	out := engine.Render(`{{.request.body.x}}`, engine.RequestContext{Body: "not-json"})
	if out != "<no value>" {
		t.Errorf("expected <no value> for non-JSON body missing key, got %q", out)
	}
}

func TestHTTPMatch_ResponseTemplateWithRequestBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "create",
		Request:  config.HTTPRequest{Method: "POST", Path: "/emails"},
		Response: config.HTTPResponse{Status: 201, Body: config.NewHTTPBodyLiteral(`{"id":"{{.request.body.project_id}}"}`)},
	}}

	result, ok := engine.HTTPMatch(mocks, "POST", "/emails", nil, nil, `{"project_id":"proj-xyz"}`, nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.Body != `{"id":"proj-xyz"}` {
		t.Errorf("unexpected body: %q", result.Body)
	}
}

// ---------------------------------------------------------------------------
// Header pattern matching
// ---------------------------------------------------------------------------

func TestHTTPMatch_HeaderPatternRegex(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method:  "GET",
			Path:    "/api",
			Headers: map[string]string{"Authorization": "re:^Bearer .+"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Bearer mytoken"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/api", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected match when Authorization header matches regex")
	}

	noToken := map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	_, ok = engine.HTTPMatch(mocks, "GET", "/api", nil, noToken, "", nil)
	if ok {
		t.Fatal("expected no match for non-Bearer Authorization")
	}
}

func TestHTTPMatch_HeaderWildcard(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method:  "GET",
			Path:    "/api",
			Headers: map[string]string{"X-Custom": "*"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, ok := engine.HTTPMatch(mocks, "GET", "/api", nil, map[string]string{"X-Custom": "anything"}, "", nil)
	if !ok {
		t.Fatal("expected wildcard header to match any value")
	}
}

func TestHTTPMatch_HeaderCaseInsensitiveKey(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method:  "GET",
			Path:    "/api",
			Headers: map[string]string{"content-type": "application/json"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	// Incoming headers use canonical form (as net/http does).
	hdrs := map[string]string{"Content-Type": "application/json"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/api", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected case-insensitive header key match")
	}
}

// ---------------------------------------------------------------------------
// Auth matching — bearer
// ---------------------------------------------------------------------------

func TestHTTPMatch_BearerAuth_ValidToken(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "secret"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Bearer secret"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected match with valid bearer token")
	}
}

func TestHTTPMatch_BearerAuth_WrongToken(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "secret"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Bearer wrong"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, hdrs, "", nil)
	if ok {
		t.Fatal("expected no match with wrong bearer token")
	}
}

func TestHTTPMatch_BearerAuth_MissingHeader(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "secret"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, nil, "", nil)
	if ok {
		t.Fatal("expected no match when Authorization header is absent")
	}
}

func TestHTTPMatch_BearerAuth_WildcardToken(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "*"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Bearer anyvalue"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected wildcard token to match any bearer value")
	}
}

func TestHTTPMatch_BearerAuth_RegexToken(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "re:^ey[A-Za-z0-9]"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Bearer eyJWT"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected regex token match")
	}

	hdrs2 := map[string]string{"Authorization": "Bearer notajwt"}
	_, ok = engine.HTTPMatch(mocks, "GET", "/secure", nil, hdrs2, "", nil)
	if ok {
		t.Fatal("expected no match for non-matching token regex")
	}
}

// ---------------------------------------------------------------------------
// Auth matching — basic
// ---------------------------------------------------------------------------

func TestHTTPMatch_BasicAuth_Valid(t *testing.T) {
	// "user:pass" in base64 = "dXNlcjpwYXNz"
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/admin",
			Auth:   &config.HTTPAuth{Type: "basic", Username: "user", Password: "pass"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/admin", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected match with valid basic credentials")
	}
}

func TestHTTPMatch_BasicAuth_WrongPassword(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/admin",
			Auth:   &config.HTTPAuth{Type: "basic", Username: "user", Password: "pass"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	// "user:wrong" in base64 = "dXNlcjp3cm9uZw=="
	hdrs := map[string]string{"Authorization": "Basic dXNlcjp3cm9uZw=="}
	_, ok := engine.HTTPMatch(mocks, "GET", "/admin", nil, hdrs, "", nil)
	if ok {
		t.Fatal("expected no match with wrong password")
	}
}

// ---------------------------------------------------------------------------
// Auth matching — api_key
// ---------------------------------------------------------------------------

func TestHTTPMatch_APIKey_Header(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/weather",
			Auth:   &config.HTTPAuth{Type: "api_key", Header: "X-API-Key", Value: "key-abc"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"X-API-Key": "key-abc"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/weather", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected match with valid API key header")
	}

	hdrs2 := map[string]string{"X-API-Key": "wrong"}
	_, ok = engine.HTTPMatch(mocks, "GET", "/weather", nil, hdrs2, "", nil)
	if ok {
		t.Fatal("expected no match with wrong API key")
	}
}

func TestHTTPMatch_APIKey_Query(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/data",
			Auth:   &config.HTTPAuth{Type: "api_key", Query: "apikey", Value: "key-xyz"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	query := map[string][]string{"apikey": {"key-xyz"}}
	_, ok := engine.HTTPMatch(mocks, "GET", "/data", query, nil, "", nil)
	if !ok {
		t.Fatal("expected match with valid API key query param")
	}
}

// ---------------------------------------------------------------------------
// Auth matching — digest
// ---------------------------------------------------------------------------

func TestHTTPMatch_DigestAuth_Present(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/digest",
			Auth:   &config.HTTPAuth{Type: "digest"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	hdrs := map[string]string{"Authorization": `Digest username="alice", realm="mockly", nonce="abc"`}
	_, ok := engine.HTTPMatch(mocks, "GET", "/digest", nil, hdrs, "", nil)
	if !ok {
		t.Fatal("expected match when Digest Authorization header is present")
	}
}

func TestHTTPMatch_DigestAuth_Missing(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/digest",
			Auth:   &config.HTTPAuth{Type: "digest"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, ok := engine.HTTPMatch(mocks, "GET", "/digest", nil, nil, "", nil)
	if ok {
		t.Fatal("expected no match when Digest Authorization header is absent")
	}
}

// ---------------------------------------------------------------------------
// Auth is optional — mock without auth still matches normally
// ---------------------------------------------------------------------------

func TestHTTPMatch_NoAuth_StillMatches(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m",
		Request:  config.HTTPRequest{Method: "GET", Path: "/open"},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, ok := engine.HTTPMatch(mocks, "GET", "/open", nil, nil, "", nil)
	if !ok {
		t.Fatal("expected match for mock without auth config")
	}
}

// ---------------------------------------------------------------------------
// Fallback pattern: auth mock + open fallback mock
// ---------------------------------------------------------------------------

func TestHTTPMatch_AuthFallback(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "authenticated",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/api/users",
				Auth:   &config.HTTPAuth{Type: "bearer", Token: "valid"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"users":[]}`)},
		},
		{
			ID:       "unauthenticated",
			Request:  config.HTTPRequest{Method: "GET", Path: "/api/users"},
			Response: config.HTTPResponse{Status: 401, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized"}`)},
		},
	}

	// With valid token → first mock matches.
	result, ok := engine.HTTPMatch(mocks, "GET", "/api/users", nil,
		map[string]string{"Authorization": "Bearer valid"}, "", nil)
	if !ok || result.Status != 200 {
		t.Fatalf("expected 200 with valid token, got ok=%v status=%d", ok, result.Status)
	}

	// Without token → first mock skipped, fallback matches.
	result, ok = engine.HTTPMatch(mocks, "GET", "/api/users", nil, nil, "", nil)
	if !ok || result.Status != 401 {
		t.Fatalf("expected 401 fallback, got ok=%v status=%d", ok, result.Status)
	}
}

func TestHTTPMatch_BearerAuth_ExactNotSubstring(t *testing.T) {
	// "secret" must NOT match a token that merely contains "secret" as a substring.
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/secure",
			Auth:   &config.HTTPAuth{Type: "bearer", Token: "secret"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	superstring := map[string]string{"Authorization": "Bearer notsecrettoken"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/secure", nil, superstring, "", nil)
	if ok {
		t.Fatal("bearer match must be exact, not substring")
	}

	exact := map[string]string{"Authorization": "Bearer secret"}
	_, ok = engine.HTTPMatch(mocks, "GET", "/secure", nil, exact, "", nil)
	if !ok {
		t.Fatal("exact bearer token should match")
	}
}

func TestHTTPMatch_APIKey_ExactNotSubstring(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "m",
		Request: config.HTTPRequest{
			Method: "GET",
			Path:   "/data",
			Auth:   &config.HTTPAuth{Type: "api_key", Header: "X-API-Key", Value: "key-abc"},
		},
		Response: config.HTTPResponse{Status: 200},
	}}

	superstring := map[string]string{"X-API-Key": "bad-key-abc-extra"}
	_, ok := engine.HTTPMatch(mocks, "GET", "/data", nil, superstring, "", nil)
	if ok {
		t.Fatal("api_key match must be exact, not substring")
	}

	exact := map[string]string{"X-API-Key": "key-abc"}
	_, ok = engine.HTTPMatch(mocks, "GET", "/data", nil, exact, "", nil)
	if !ok {
		t.Fatal("exact api key should match")
	}
}

// ---------------------------------------------------------------------------
// Query param matching — regex, absence, repeated values (#206)
// ---------------------------------------------------------------------------

func TestHTTPMatch_QueryRegex(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "order",
		Request:  config.HTTPRequest{Method: "GET", Path: "/orders", Query: map[string]string{"order_id": `re:^ORD-\d+$`}},
		Response: config.HTTPResponse{Status: 200},
	}}

	ok1 := map[string][]string{"order_id": {"ORD-42"}}
	_, matched := engine.HTTPMatch(mocks, "GET", "/orders", ok1, nil, "", nil)
	if !matched {
		t.Fatal("expected query regex to match ORD-42")
	}

	bad := map[string][]string{"order_id": {"invalid"}}
	_, matched2 := engine.HTTPMatch(mocks, "GET", "/orders", bad, nil, "", nil)
	if matched2 {
		t.Fatal("expected query regex not to match a non-conforming value")
	}
}

func TestHTTPMatch_QueryAbsent(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "no-debug",
		Request:  config.HTTPRequest{Method: "GET", Path: "/status", Query: map[string]string{"debug": "!present"}},
		Response: config.HTTPResponse{Status: 200},
	}}

	_, matched := engine.HTTPMatch(mocks, "GET", "/status", nil, nil, "", nil)
	if !matched {
		t.Fatal("expected match when the disallowed query param is absent")
	}

	withDebug := map[string][]string{"debug": {"1"}}
	_, matched2 := engine.HTTPMatch(mocks, "GET", "/status", withDebug, nil, "", nil)
	if matched2 {
		t.Fatal("expected no match when the disallowed query param is present")
	}
}

func TestHTTPMatch_QueryRepeatedValueMatchesAny(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "tagged",
		Request:  config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"tag": "b"}},
		Response: config.HTTPResponse{Status: 200},
	}}

	repeated := map[string][]string{"tag": {"a", "b", "c"}}
	_, matched := engine.HTTPMatch(mocks, "GET", "/items", repeated, nil, "", nil)
	if !matched {
		t.Fatal("expected match when any repeated query value satisfies the configured value")
	}

	none := map[string][]string{"tag": {"a", "c"}}
	_, matched2 := engine.HTTPMatch(mocks, "GET", "/items", none, nil, "", nil)
	if matched2 {
		t.Fatal("expected no match when no repeated query value satisfies the configured value")
	}
}

func TestHTTPMatch_QueryRepeatedValueWithRegex(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "tagged-regex",
		Request:  config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"tag": `re:^b\d$`}},
		Response: config.HTTPResponse{Status: 200},
	}}

	repeated := map[string][]string{"tag": {"a1", "b2", "c3"}}
	_, matched := engine.HTTPMatch(mocks, "GET", "/items", repeated, nil, "", nil)
	if !matched {
		t.Fatal("expected regex to match against any repeated query value")
	}
}

// ---------------------------------------------------------------------------
// Near-miss diagnostics (#205)
// ---------------------------------------------------------------------------

func TestHTTPDiagnose_MethodMismatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "create-user",
		Request: config.HTTPRequest{Method: "POST", Path: "/users"},
	}}
	misses := engine.HTTPDiagnose(mocks, "GET", "/users", nil, nil, "", nil)
	if len(misses) != 1 || misses[0].MockID != "create-user" {
		t.Fatalf("expected one near-miss for create-user, got %+v", misses)
	}
	if !strings.Contains(misses[0].Reason, "method mismatch") {
		t.Errorf("expected a method-mismatch reason, got %q", misses[0].Reason)
	}
}

func TestHTTPDiagnose_PathMismatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "get-user",
		Request: config.HTTPRequest{Method: "GET", Path: "/users/{id}"},
	}}
	misses := engine.HTTPDiagnose(mocks, "GET", "/orders/1", nil, nil, "", nil)
	if len(misses) != 1 {
		t.Fatalf("expected one near-miss, got %+v", misses)
	}
	if !strings.Contains(misses[0].Reason, "path") {
		t.Errorf("expected a path-mismatch reason, got %q", misses[0].Reason)
	}
}

func TestHTTPDiagnose_HeaderMismatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID: "secure",
		Request: config.HTTPRequest{
			Method:  "GET",
			Path:    "/secure",
			Headers: map[string]string{"X-Token": "abc"},
		},
	}}
	misses := engine.HTTPDiagnose(mocks, "GET", "/secure", nil, map[string]string{"X-Token": "wrong"}, "", nil)
	if len(misses) != 1 || !strings.Contains(misses[0].Reason, "X-Token") {
		t.Fatalf("expected a header-mismatch reason mentioning X-Token, got %+v", misses)
	}
}

func TestHTTPDiagnose_QueryMismatch(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "filtered",
		Request: config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"tag": "b"}},
	}}
	got := map[string][]string{"tag": {"a"}}
	misses := engine.HTTPDiagnose(mocks, "GET", "/items", got, nil, "", nil)
	if len(misses) != 1 || !strings.Contains(misses[0].Reason, "tag") {
		t.Fatalf("expected a query-mismatch reason mentioning tag, got %+v", misses)
	}
}

func TestHTTPDiagnose_RanksClosestCandidateFirst(t *testing.T) {
	mocks := []config.HTTPMock{
		{ID: "wrong-method", Request: config.HTTPRequest{Method: "POST", Path: "/items"}},
		{ID: "wrong-header", Request: config.HTTPRequest{
			Method:  "GET",
			Path:    "/items",
			Headers: map[string]string{"X-Token": "abc"},
		}},
	}
	misses := engine.HTTPDiagnose(mocks, "GET", "/items", nil, map[string]string{"X-Token": "wrong"}, "", nil)
	if len(misses) != 2 {
		t.Fatalf("expected two near-misses, got %+v", misses)
	}
	// "wrong-header" got further (passed method+path) than "wrong-method"
	// (failed on method), so it should rank first.
	if misses[0].MockID != "wrong-header" {
		t.Errorf("expected wrong-header to rank first as the closer candidate, got %+v", misses)
	}
}

func TestHTTPDiagnose_CapsToTopN(t *testing.T) {
	var mocks []config.HTTPMock
	for i := 0; i < 10; i++ {
		mocks = append(mocks, config.HTTPMock{
			ID:      fmt.Sprintf("m%d", i),
			Request: config.HTTPRequest{Method: "POST", Path: "/items"},
		})
	}
	misses := engine.HTTPDiagnose(mocks, "GET", "/items", nil, nil, "", nil)
	if len(misses) != 3 {
		t.Fatalf("expected diagnostics capped to 3, got %d", len(misses))
	}
}

func TestIsHTMLContentType(t *testing.T) {
	cases := []struct {
		ct   string
		want bool
	}{
		{"text/html", true},
		{"TEXT/HTML", true},
		{"text/html; charset=utf-8", true},
		{"application/xhtml+xml", true},
		{"APPLICATION/XHTML+XML; charset=utf-8", true},
		{"application/json", false},
		{"text/plain", false},
		{"image/png", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := engine.IsHTMLContentType(tc.ct); got != tc.want {
			t.Errorf("IsHTMLContentType(%q) = %v, want %v", tc.ct, got, tc.want)
		}
	}
}

// A body.file that can't be read is reported as BodyErr, and its path
// never ends up in the body served to the client.
func TestHTTPMatch_BodyFileReadFailure(t *testing.T) {
	missing := "/nonexistent-mockly-test/secret/page.html"
	mocks := []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/page"},
		Response: config.HTTPResponse{Status: 200, Body: config.HTTPBody{File: missing}},
	}}
	result, ok := match(mocks, "GET", "/page", nil)
	if !ok {
		t.Fatal("expected match")
	}
	if result.BodyErr == nil || !strings.Contains(result.BodyErr.Error(), missing) {
		t.Fatalf("BodyErr = %v, want an error naming %s", result.BodyErr, missing)
	}
	if strings.Contains(result.Body, "secret") {
		t.Fatalf("the body leaks the path: %q", result.Body)
	}
}
