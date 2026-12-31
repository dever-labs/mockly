package pack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"github.com/Masterminds/semver/v3"
)

// maxSearchBytes caps a GET /v1/search response. A registry returns at most
// 200 results a page (see the registry's search endpoint), each a small
// summary.
const maxSearchBytes = 4 << 20

// ErrNoSearch means the registry has no GET /v1/search endpoint (a static
// file host serving only the index+tarball protocol).
var ErrNoSearch = errors.New("registry does not support search")

// SearchResult is the body of a registry's GET /v1/search: one page of
// matching packs (each described by its latest version) and the total number
// of matches.
type SearchResult struct {
	Results []IndexSummary `json:"results"`
	Total   int            `json:"total"`
}

// Search asks host's GET /v1/search for the packs matching query (every
// whitespace-separated term must match; empty lists everything). limit <= 0
// leaves the page size to the registry; offset skips that many results.
func (c *Client) Search(ctx context.Context, host, query string, limit, offset int) (*SearchResult, error) {
	q := url.Values{}
	q.Set("q", query)
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	u := c.BaseURL(host) + "/v1/search?" + q.Encode()
	body, status, err := c.do(ctx, request{method: http.MethodGet, url: u, host: host, limit: maxSearchBytes})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("pack: %s: %w", host, ErrNoSearch)
	default:
		return nil, statusError(u, host, status, body)
	}
	var res SearchResult
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("pack: parsing the search results from %s: %w", host, err)
	}
	if res.Results == nil {
		res.Results = []IndexSummary{}
	}
	return &res, nil
}

// Matches reports whether version (a concrete pack version) satisfies the
// reference's tag: any version for no tag or "latest", that version for an
// exact tag, and the versions in the range for ^ and ~.
func (r Reference) Matches(version string) bool {
	if !isSemver(version) {
		return false
	}
	v, err := semver.NewVersion(version)
	if err != nil {
		return false
	}
	switch {
	case r.IsLatest():
		return true
	case r.IsExact():
		want, err := semver.NewVersion(r.Tag)
		return err == nil && v.Equal(want)
	default:
		c, err := semver.NewConstraint(r.Tag)
		return err == nil && c.Check(v)
	}
}

// SortVersionsDesc sorts tags highest version first; tags that are not
// versions go last, in their original order.
func SortVersionsDesc(tags []string) {
	sort.SliceStable(tags, func(i, j int) bool {
		a, errA := semver.NewVersion(tags[i])
		b, errB := semver.NewVersion(tags[j])
		switch {
		case errA != nil || errB != nil:
			return errA == nil
		default:
			return a.GreaterThan(b)
		}
	})
}
