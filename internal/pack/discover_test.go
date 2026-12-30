package pack_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestClientSearch(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if r.URL.Path != "/v1/search" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"results":[{"name":"team/api","latest":"1.2.0","published_at":"2026-12-25T01:33:13Z","versions":3}],"total":7}`)) //nolint:errcheck
	}))
	defer srv.Close()

	res, err := clientFor(srv).Search(context.Background(), "reg.example", "pay  api", 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 7 || len(res.Results) != 1 || res.Results[0].Name != "team/api" || res.Results[0].Versions != 3 {
		t.Fatalf("Search = %+v", res)
	}
	q := got.URL.Query()
	if q.Get("q") != "pay  api" || q.Get("limit") != "2" || q.Get("offset") != "4" {
		t.Fatalf("query = %v", q)
	}
	if got.Header.Get("Authorization") != "Bearer s3cret" {
		t.Fatalf("Authorization = %q: a private registry must be searchable", got.Header.Get("Authorization"))
	}

	// Defaults are left to the registry.
	if _, err := clientFor(srv).Search(context.Background(), "reg.example", "", 0, 0); err != nil {
		t.Fatal(err)
	}
	if q := got.URL.Query(); q.Has("limit") || q.Has("offset") || !q.Has("q") {
		t.Fatalf("query = %v", q)
	}
}

func TestClientSearchWithoutTheEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := clientFor(srv).Search(context.Background(), "reg.example", "x", 0, 0); !errors.Is(err, pack.ErrNoSearch) {
		t.Fatalf("err = %v, want ErrNoSearch", err)
	}

	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
	}))
	defer denied.Close()
	var status *pack.StatusError
	if _, err := clientFor(denied).Search(context.Background(), "reg.example", "x", 0, 0); !errors.As(err, &status) {
		t.Fatalf("err = %v, want a StatusError", err)
	}
}

func TestReferenceMatches(t *testing.T) {
	for _, tc := range []struct {
		ref     string
		version string
		want    bool
	}{
		{"team/api", "1.0.0", true},
		{"team/api:latest", "0.1.0-rc.1", true},
		{"team/api:1.2.0", "1.2.0", true},
		{"team/api:1.2.0", "1.2.1", false},
		{"team/api:^1.2.0", "1.9.0", true},
		{"team/api:^1.2.0", "2.0.0", false},
		{"team/api:~1.2.0", "1.2.5", true},
		{"team/api:~1.2.0", "1.3.0", false},
		{"team/api", "not-a-version", false},
	} {
		if got := mustRef(t, tc.ref).Matches(tc.version); got != tc.want {
			t.Errorf("%s matches %s = %v, want %v", tc.ref, tc.version, got, tc.want)
		}
	}
}

func TestSortVersionsDesc(t *testing.T) {
	tags := []string{"1.0.0", "x", "2.0.0", "1.10.0", "1.2.0"}
	pack.SortVersionsDesc(tags)
	if want := []string{"2.0.0", "1.10.0", "1.2.0", "1.0.0", "x"}; !slices.Equal(tags, want) {
		t.Fatalf("got %v, want %v", tags, want)
	}
}
