package pack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// PackAction is a registry's answer to a yank, unyank, deprecation or
// removal.
type PackAction struct {
	Pack    string `json:"pack"`
	Tag     string `json:"tag,omitempty"`
	Action  string `json:"action"`
	Changed bool   `json:"changed"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Yank marks ref's exact version yanked (PUT .../{tag}/yank): ranges and
// "latest" stop resolving to it; exact pins and lockfiles still get it.
func (c *Client) Yank(ctx context.Context, ref Reference, reason string) (*PackAction, error) {
	return c.packAction(ctx, ref, http.MethodPut, c.packURL(ref, ref.Tag, "yank"), map[string]string{"reason": reason})
}

// Unyank undoes Yank (DELETE .../{tag}/yank).
func (c *Client) Unyank(ctx context.Context, ref Reference) (*PackAction, error) {
	return c.packAction(ctx, ref, http.MethodDelete, c.packURL(ref, ref.Tag, "yank"), nil)
}

// Deprecate marks the whole pack deprecated with message (PUT
// .../_deprecation).
func (c *Client) Deprecate(ctx context.Context, ref Reference, message string) (*PackAction, error) {
	return c.packAction(ctx, ref, http.MethodPut, c.packURL(ref, "_deprecation"), map[string]string{"message": message})
}

// Undeprecate undoes Deprecate (DELETE .../_deprecation).
func (c *Client) Undeprecate(ctx context.Context, ref Reference) (*PackAction, error) {
	return c.packAction(ctx, ref, http.MethodDelete, c.packURL(ref, "_deprecation"), nil)
}

// RemoveVersion deletes ref's exact version's files for good (DELETE
// .../{tag}, an admin token's operation). The index keeps it as a
// tombstone: the tag can never be published again.
func (c *Client) RemoveVersion(ctx context.Context, ref Reference, reason string) (*PackAction, error) {
	return c.packAction(ctx, ref, http.MethodDelete, c.packURL(ref, ref.Tag), map[string]string{"reason": reason})
}

func (c *Client) packAction(ctx context.Context, ref Reference, method, url string, payload map[string]string) (*PackAction, error) {
	rq := request{method: method, url: url, host: ref.Host, limit: 64 << 10}
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		rq.body = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
		rq.size = int64(len(data))
		rq.contentType = "application/json"
	}
	body, status, err := c.do(ctx, rq)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		var out PackAction
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("pack: parsing the answer of %s: %w", url, err)
		}
		return &out, nil
	case http.StatusNotFound:
		return nil, fmt.Errorf("pack: %s: %w (%s)", url, ErrNotFound, errorDetail(status, body))
	case http.StatusConflict:
		return nil, fmt.Errorf("pack: %s refused: %s", ref.Host, errorDetail(status, body))
	case http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("pack: %s does not support this (a static host, or a registry older than yank support)", ref.Host)
	}
	return nil, statusError(url, ref.Host, status, body)
}
