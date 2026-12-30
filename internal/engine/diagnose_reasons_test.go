package engine

import (
	"encoding/base64"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/state"
)

// TestHTTPDiagnose_BodyStateAuthReasons: each body/state/auth check names
// itself as the reason a mock that passed every earlier check missed.
func TestHTTPDiagnose_BodyStateAuthReasons(t *testing.T) {
	base := config.HTTPRequest{Method: "POST", Path: "/x"}
	with := func(f func(r *config.HTTPRequest)) config.HTTPRequest {
		r := base
		f(&r)
		return r
	}
	basic := func(s string) map[string]string {
		return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(s))}
	}
	basicAuth := &config.HTTPAuth{Type: "basic", Username: "alice", Password: "pw"}

	cases := []struct {
		name    string
		mock    config.HTTPMock
		headers map[string]string
		body    string
		want    string
	}{
		{
			name: "body",
			mock: config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Body = "hello" })},
			body: "nope",
			want: `body did not match pattern "hello"`,
		},
		{
			name: "body_json",
			mock: config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.BodyJSON = map[string]string{"a": "1"} })},
			body: `{"a":"2"}`,
			want: "body_json field(s) did not match",
		},
		{
			name:    "body_form",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.BodyForm = map[string]string{"a": "1"} })},
			headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			body:    "a=2",
			want:    "body_form field(s) did not match",
		},
		{
			name:    "body_multipart",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.BodyMultipart = map[string]string{"a": "1"} })},
			headers: map[string]string{"Content-Type": "text/plain"},
			body:    "a=1",
			want:    "body_multipart field(s) did not match",
		},
		{
			name: "body_xml",
			mock: config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.BodyXML = map[string]string{"a": "1"} })},
			body: "<a>2</a>",
			want: "body_xml field(s) did not match",
		},
		{
			name: "state",
			mock: config.HTTPMock{Request: base, State: &config.StateCondition{Key: "mode", Value: "on"}},
			want: "state condition not satisfied",
		},
		{
			name: "auth missing",
			mock: config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			want: "authentication failed",
		},
		{
			name:    "basic wrong user",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			headers: basic("bob:pw"),
			want:    "authentication failed",
		},
		{
			name:    "basic wrong password",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			headers: basic("alice:nope"),
			want:    "authentication failed",
		},
		{
			name:    "basic no colon",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			headers: basic("alicepw"),
			want:    "authentication failed",
		},
		{
			name:    "basic bad base64",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			headers: map[string]string{"Authorization": "Basic !!!not-base64"},
			want:    "authentication failed",
		},
		{
			name:    "basic correct",
			mock:    config.HTTPMock{Request: with(func(r *config.HTTPRequest) { r.Auth = basicAuth })},
			headers: basic("alice:pw"),
			want:    "matches all checks (unexpected — check mock ordering/state)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.mock.ID = "m"
			misses := HTTPDiagnose([]config.HTTPMock{tc.mock}, "POST", "/x", nil, tc.headers, tc.body, state.New())
			if len(misses) != 1 {
				t.Fatalf("near misses = %+v, want one", misses)
			}
			if misses[0].Reason != tc.want {
				t.Errorf("reason = %q, want %q", misses[0].Reason, tc.want)
			}
		})
	}
}

// TestHTTPDiagnose_RanksDeeperMissFirst: a mock that failed only on auth
// passed more checks than one that failed on the method, so it ranks first.
func TestHTTPDiagnose_RanksDeeperMissFirst(t *testing.T) {
	mocks := []config.HTTPMock{
		{ID: "method", Request: config.HTTPRequest{Method: "GET", Path: "/x"}},
		{ID: "state", Request: config.HTTPRequest{Method: "POST", Path: "/x"}, State: &config.StateCondition{Key: "k", Value: "v"}},
		{ID: "auth", Request: config.HTTPRequest{Method: "POST", Path: "/x", Auth: &config.HTTPAuth{Type: "basic", Username: "alice"}}},
	}
	misses := HTTPDiagnose(mocks, "POST", "/x", nil, nil, "", state.New())
	var got []string
	for _, m := range misses {
		got = append(got, m.MockID)
	}
	if len(got) != 3 || got[0] != "auth" || got[1] != "state" || got[2] != "method" {
		t.Fatalf("order = %v, want [auth state method]", got)
	}
}

func TestMatchBasicAuth_Malformed(t *testing.T) {
	enc := func(s string) map[string]string {
		return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(s))}
	}
	cases := []struct {
		name    string
		user    string
		pass    string
		headers map[string]string
		want    bool
	}{
		{"wrong user", "alice", "", enc("bob:pw"), false},
		{"wildcard user", "*", "pw", enc("bob:pw"), true},
		{"no colon", "", "", enc("alicepw"), false},
		{"bad base64", "", "", map[string]string{"Authorization": "Basic %%%"}, false},
		{"not basic", "", "", map[string]string{"Authorization": "Bearer x"}, false},
		{"lowercase header key", "alice", "pw", map[string]string{"authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:pw"))}, true},
		{"password with colon", "alice", "a:b", enc("alice:a:b"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchBasicAuth(tc.user, tc.pass, tc.headers); got != tc.want {
				t.Errorf("matchBasicAuth = %v, want %v", got, tc.want)
			}
		})
	}
}
