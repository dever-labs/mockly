package config

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// A WebSocket mock's path is a routing pattern of the chi router the
// WebSocket server is built on. chi panics on a pattern it cannot register,
// and what its richer patterns match ("{name:regex}" parameters, a "*" that
// is not a segment of its own) depends on the rest of the pattern in ways
// that are easy to get wrong. So there are two levels:
//
//   - any config: the path must be registrable — CheckWebSocketPath, which
//     asks chi itself;
//   - a pack (third-party content, checked for overlap with every other
//     source): the path must be a *simple* one — SimpleWebSocketPath — whose
//     matches can be stated exactly.

// CheckWebSocketPath reports why the WebSocket server could not serve a mock
// at path: it does not start with "/", or the router rejects it as a
// pattern ("/a*b", "/x/*/y", "/{id", "/{id}/{id}", "/ws/{id:[}").
func CheckWebSocketPath(path string) error {
	return registerWebSocketPaths(chi.NewRouter(), path)
}

// registerWebSocketPaths registers paths on r the way the WebSocket server
// does, turning the router's panic into an error naming the path.
func registerWebSocketPaths(r chi.Router, paths ...string) (err error) {
	current := ""
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("path %q is not a valid routing pattern: %v", current, p)
		}
	}()
	for _, current = range paths {
		if !strings.HasPrefix(current, "/") {
			return fmt.Errorf("path %q must start with \"/\"", current)
		}
		r.HandleFunc(current, func(http.ResponseWriter, *http.Request) {})
	}
	return nil
}

// NewWebSocketRouter returns a router with handler(i) registered for
// paths[i], in order, exactly as the WebSocket server routes its mocks. A
// path that cannot be registered is skipped and reported in errs (by
// index); config.Validate rejects such a config, so this only matters for
// mocks set at runtime.
func NewWebSocketRouter(paths []string, handler func(i int) http.HandlerFunc) (router chi.Router, errs map[int]error) {
	r := chi.NewRouter()
	for i, p := range paths {
		if err := registerOne(r, p, handler(i)); err != nil {
			if errs == nil {
				errs = map[int]error{}
			}
			errs[i] = err
		}
	}
	return r, errs
}

func registerOne(r chi.Router, path string, h http.HandlerFunc) (err error) {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path %q must start with \"/\"", path)
	}
	// Try the pattern on a router of its own first: a panic half way
	// through an insert must not leave the real routing tree damaged.
	if err := CheckWebSocketPath(path); err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("path %q can't be routed next to the other paths: %v", path, p)
		}
	}()
	r.HandleFunc(path, h)
	return nil
}

// WebSocketPathSegment is one "/"-separated segment of a WebSocket path, as
// SplitWebSocketPath classifies it.
type WebSocketPathSegment struct {
	Text string
	// Param: the segment is a bare "{name}", matching exactly one non-empty
	// path segment. Rest: it is a final "*", matching everything that
	// follows. Neither: when Simple, a literal.
	Param, Rest bool
	// Simple is false for anything whose matches are not modelled: a regex
	// parameter, braces or "*" inside a segment, a "*" that is not last.
	Simple bool
}

// SplitWebSocketPath classifies the segments of a path that starts with "/".
func SplitWebSocketPath(path string) []WebSocketPathSegment {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	out := make([]WebSocketPathSegment, len(parts))
	for i, p := range parts {
		seg := WebSocketPathSegment{Text: p}
		switch {
		case p == "*":
			seg.Rest = true
			seg.Simple = i == len(parts)-1
		case !strings.ContainsAny(p, "{}*"):
			seg.Simple = true
		case len(p) > 2 && p[0] == '{' && p[len(p)-1] == '}' && isParamName(p[1:len(p)-1]):
			seg.Param, seg.Simple = true, true
		}
		out[i] = seg
	}
	return out
}

// isParamName: a plain name — no ":" (which would start a regex), braces,
// "*" or "/".
func isParamName(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return s != ""
}

// SimpleWebSocketPath reports why path is not a simple WebSocket path — the
// only kind a pack may use. A simple path starts with "/" and consists of
// plain literal segments and bare "{name}" parameters (each name used
// once), optionally ending in "/*":
//
//	/chat   /rooms/{room}/events   /feeds/*
//
// Not simple: "{name:regex}" parameters, "*" or braces inside a segment
// ("/a*", "/{x}*", "/v{n}"), a "*" that is not the last segment.
func SimpleWebSocketPath(path string) error {
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path %q must start with \"/\"", path)
	}
	names := map[string]bool{}
	for _, seg := range SplitWebSocketPath(path) {
		switch {
		case !seg.Simple:
			return fmt.Errorf("path %q: segment %q is not supported in a pack — use plain segments and \"{name}\" parameters, optionally ending in \"/*\" (no \"{name:regex}\", no \"*\" or braces inside a segment)", path, seg.Text)
		case seg.Param && names[seg.Text]:
			return fmt.Errorf("path %q uses the parameter %s twice", path, seg.Text)
		case seg.Param:
			names[seg.Text] = true
		}
	}
	return CheckWebSocketPath(path)
}
