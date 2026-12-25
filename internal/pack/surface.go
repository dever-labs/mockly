package pack

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
)

// A surface is the set of requests one mock answers on a port, as far as
// routing goes: the paths of an HTTP, WebSocket or CoAP mock, the method of
// a gRPC mock, the operations of a GraphQL mock. The merge uses surfaces for
// one question only — can two mocks from different sources answer the same
// request? — so every representation here errs on the side of "yes": it may
// report an overlap that cannot happen, never miss one that can.

// pathShape describes a set of request paths by their "/"-separated
// segments (the first is always "", since paths start with "/"): one entry
// per segment — a literal, or any single segment when wild — and, when open,
// any number of further segments after them.
type pathShape struct {
	segs []string
	wild []bool
	open bool
}

func literalShape(segs []string, open bool) pathShape {
	return pathShape{segs: segs, wild: make([]bool, len(segs)), open: open}
}

// overlaps reports whether some path fits both shapes.
func (a pathShape) overlaps(b pathShape) bool {
	n := min(len(a.segs), len(b.segs))
	switch {
	case !a.open && !b.open && len(a.segs) != len(b.segs),
		!a.open && len(a.segs) < len(b.segs),
		!b.open && len(b.segs) < len(a.segs):
		return false
	}
	for i := 0; i < n; i++ {
		if !a.wild[i] && !b.wild[i] && a.segs[i] != b.segs[i] {
			return false
		}
	}
	return true
}

// example returns a path that fits the shape, for error messages.
func (a pathShape) example() string {
	return a.witness(a)
}

// witness returns a path that fits both shapes, which must overlap.
func (a pathShape) witness(b pathShape) string {
	if len(b.segs) > len(a.segs) {
		a, b = b, a
	}
	parts := make([]string, len(a.segs))
	for i := range a.segs {
		switch {
		case !a.wild[i]:
			parts[i] = a.segs[i]
		case i < len(b.segs) && !b.wild[i]:
			parts[i] = b.segs[i]
		default:
			parts[i] = "x"
		}
	}
	if len(parts) == 1 {
		return "/"
	}
	return strings.Join(parts, "/")
}

// underPrefix moves shapes (of the path that follows a prefix) under the
// prefix, the way engine.StripPathPrefix reads a request: prefix + rest, or
// the prefix alone where the rest may be "/".
func underPrefix(prefix string, shapes []pathShape) []pathShape {
	if prefix == "" {
		return shapes
	}
	pre := strings.Split(prefix, "/")
	root := pathShape{segs: []string{"", ""}, wild: []bool{false, false}} // "/"
	var out []pathShape
	alone := false
	for _, s := range shapes {
		out = append(out, pathShape{
			segs: append(append([]string{}, pre...), s.segs[1:]...),
			wild: append(make([]bool, len(pre)), s.wild[1:]...),
			open: s.open,
		})
		alone = alone || s.overlaps(root)
	}
	if alone {
		out = append(out, literalShape(pre, false))
	}
	return out
}

// patternShapes returns the shapes of an HTTP/CoAP path pattern as
// engine.MatchPath reads it (not counting a path prefix), and whether the
// pattern is a plain literal.
func patternShapes(pattern string) (shapes []pathShape, literal bool) {
	var s pathShape
	switch {
	case pattern == "" || pattern == "*":
		s = literalShape([]string{""}, true)
	case strings.HasPrefix(pattern, "re:"):
		return regexShapes(strings.TrimPrefix(pattern, "re:")), false
	case strings.HasSuffix(pattern, "/*"):
		// Everything before "/*" is compared literally, then anything.
		s = literalShape(strings.Split(strings.TrimSuffix(pattern, "/*"), "/"), true)
	case strings.Contains(pattern, "*") || (strings.Contains(pattern, "{") && strings.Contains(pattern, "}")):
		s = literalShape(strings.Split(pattern, "/"), false)
		for i, seg := range s.segs {
			s.wild[i] = seg == "*" || (strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}"))
		}
	default:
		s, literal = literalShape(strings.Split(pattern, "/"), false), true
	}
	// A request path starts with "/": its first segment is "".
	if !s.wild[0] && s.segs[0] != "" {
		return nil, literal
	}
	s.segs[0], s.wild[0] = "", false
	return []pathShape{s}, literal
}

// regexShapes bounds the paths a path regex can match. A regex is searched
// for anywhere in the path, so in general that is every path; only for the
// common "^/literal/..." form is it narrowed to the paths under the whole
// segments of that literal.
func regexShapes(expr string) []pathShape {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil // never matches; config.Validate reports it
	}
	lit := ""
	if re.Op == syntax.OpConcat && len(re.Sub) > 1 && re.Sub[0].Op == syntax.OpBeginText {
		for _, sub := range re.Sub[1:] {
			if sub.Op != syntax.OpLiteral || sub.Flags&syntax.FoldCase != 0 {
				break
			}
			lit += string(sub.Rune)
		}
	}
	if lit == "" {
		return []pathShape{literalShape([]string{""}, true)}
	}
	if !strings.HasPrefix(lit, "/") {
		return nil // anchored to something no path starts with
	}
	segs := strings.Split(lit, "/")
	return []pathShape{literalShape(segs[:len(segs)-1], true)} // the last one may go on
}

// wsShapes returns the shape of a WebSocket mock path, a routing pattern of
// the chi router (see config.SimpleWebSocketPath). Only what can be stated
// exactly is modelled: a plain segment matches itself, a bare "{name}" one
// segment, a final "*" segment everything after it. From the first segment
// that is anything else — a "{name:regex}" parameter, a "*" or braces inside
// a segment — the shape is open: such a segment can match across "/", so
// the pattern is taken to match everything under the segments before it.
// (A pack may only use the exact kind; a local config may use any.)
func wsShapes(pattern string) []pathShape {
	if !strings.HasPrefix(pattern, "/") {
		return nil // never served; config.Validate reports it
	}
	s := pathShape{segs: []string{""}, wild: []bool{false}}
	for _, seg := range config.SplitWebSocketPath(pattern) {
		if !seg.Simple || seg.Rest {
			s.open = true
			break
		}
		s.segs, s.wild = append(s.segs, seg.Text), append(s.wild, seg.Param)
	}
	return []pathShape{s}
}

// surfaceClaim is one mock's claim on a routing surface of a port.
type surfaceClaim struct {
	proto string // "http", "websocket", "grpc", "graphql", "coap"
	port  int
	id    string
	what  string // the surface as the user wrote it, for messages

	// Paths (http, websocket, coap).
	shapes  []pathShape
	literal []string               // the exact request paths, when the mock answers only those
	matches func(path string) bool // the real matcher (http, coap); nil for websocket
	unbound bool                   // a regex or match-all: can answer paths nobody listed
	prefix  string                 // the pack's path_prefix, if any

	// gRPC method, or GraphQL operation type and name pattern.
	method, opType, opName string
}

func pathClaim(proto string, port int, id, prefix, pattern, pathRegex string) surfaceClaim {
	c := surfaceClaim{proto: proto, port: port, id: id, prefix: prefix}
	c.what = config.HTTPRequest{PathPrefix: prefix, Path: pattern, PathRegex: pathRegex}.DisplayPath()
	if prefix == "" && pathRegex == "" && (pattern == "" || pattern == "*") {
		c.what = "* (every path)"
	}
	c.matches = func(path string) bool {
		ok, _ := engine.MatchRequestPath(prefix, pattern, pathRegex, path)
		return ok
	}
	var shapes []pathShape
	literal := false
	if pathRegex != "" {
		shapes = regexShapes(pathRegex)
	} else {
		shapes, literal = patternShapes(pattern)
	}
	c.unbound = pathRegex != "" || pattern == "" || pattern == "*" || strings.HasPrefix(pattern, "re:")
	c.shapes = underPrefix(prefix, shapes)
	if literal {
		c.literal = []string{}
		for _, s := range c.shapes {
			c.literal = append(c.literal, s.example())
		}
	}
	return c
}

// overlap reports whether some request is answered by both claims (same
// protocol and port assumed), with an example of one where it can name it.
func (a surfaceClaim) overlap(b surfaceClaim) (bool, string) {
	switch a.proto {
	case "grpc":
		return a.method == b.method || a.method == "*" || b.method == "*", ""
	case "graphql":
		if a.opType != "" && b.opType != "" && !strings.EqualFold(a.opType, b.opType) {
			return false, ""
		}
		return operationNamesOverlap(a.opName, b.opName), ""
	}
	// A mock that answers a fixed list of paths is tested exactly, against
	// the other side's real matcher.
	for _, pair := range [][2]surfaceClaim{{a, b}, {b, a}} {
		lit, other := pair[0], pair[1]
		if lit.literal == nil || other.matches == nil {
			continue
		}
		for _, p := range lit.literal {
			if other.matches(p) {
				return true, p
			}
		}
		return false, ""
	}
	for _, sa := range a.shapes {
		for _, sb := range b.shapes {
			if sa.overlaps(sb) {
				return true, sa.witness(sb)
			}
		}
	}
	return false, ""
}

// operationNamesOverlap compares two GraphQL operation_name patterns as the
// GraphQL server reads them: "" is any name, "re:" a regex, a trailing "*" a
// prefix match, anything else exact.
func operationNamesOverlap(a, b string) bool {
	matches := func(pattern, name string) bool {
		switch {
		case pattern == "":
			return true
		case strings.HasPrefix(pattern, "re:"):
			re, err := regexp.Compile(pattern[3:])
			return err == nil && re.MatchString(name)
		case strings.HasSuffix(pattern, "*"):
			return strings.HasPrefix(name, pattern[:len(pattern)-1])
		}
		return pattern == name
	}
	exact := func(p string) bool { return p != "" && !strings.HasPrefix(p, "re:") && !strings.HasSuffix(p, "*") }
	switch {
	case exact(a):
		return matches(b, a)
	case exact(b):
		return matches(a, b)
	case a == "" || b == "" || strings.HasPrefix(a, "re:") || strings.HasPrefix(b, "re:"):
		return true // a regex against a pattern: assume they can meet
	}
	// Two prefix patterns.
	pa, pb := strings.TrimSuffix(a, "*"), strings.TrimSuffix(b, "*")
	return strings.HasPrefix(pa, pb) || strings.HasPrefix(pb, pa)
}

// claims lists the surfaces the mocks of one source claim on the shared
// protocols' servers of the merged config (merged), whose ports and HTTP
// listeners every source has been lined up with. include says which of the
// source's protocols are served there.
func claims(p *config.ProtocolsConfig, merged *config.ProtocolsConfig, include func(proto string) bool) []surfaceClaim {
	var out []surfaceClaim
	if h := p.HTTP; h != nil && h.Enabled && include("http") {
		ports := httpListenerPorts(merged.HTTP)
		for _, mock := range h.Mocks {
			port, ok := ports[mock.Listener]
			if !ok {
				continue // an undeclared listener: config.Validate reports it
			}
			r := mock.Request
			out = append(out, pathClaim("http", port, mock.ID, r.PathPrefix, r.Path, r.PathRegex))
		}
	}
	if c := p.CoAP; c != nil && c.Enabled && include("coap") {
		for _, mock := range c.Mocks {
			out = append(out, pathClaim("coap", merged.CoAP.Port, mock.ID, mock.PathPrefix, mock.Path, mock.PathRegex))
		}
	}
	if ws := p.WebSocket; ws != nil && ws.Enabled && include("websocket") {
		for _, mock := range ws.Mocks {
			out = append(out, surfaceClaim{proto: "websocket", port: merged.WebSocket.Port, id: mock.ID, what: mock.Path, shapes: wsShapes(mock.Path)})
		}
	}
	if g := p.GRPC; g != nil && g.Enabled && include("grpc") {
		for _, svc := range g.Services {
			for _, mock := range svc.Mocks {
				// A mock without a method answers nothing today; it is
				// claimed as "*" all the same, so that it can never come
				// to answer something unchecked. (A pack may not have one.)
				method := mock.Method
				if method == "" {
					method = "*"
				}
				out = append(out, surfaceClaim{proto: "grpc", port: merged.GRPC.Port, id: mock.ID, what: method, method: method})
			}
		}
	}
	if gq := p.GraphQL; gq != nil && gq.Enabled && include("graphql") {
		for _, mock := range gq.Mocks {
			what := strings.TrimSpace(mock.OperationType + " " + mock.OperationName)
			if what == "" {
				what = "* (every operation)"
			}
			out = append(out, surfaceClaim{proto: "graphql", port: merged.GraphQL.Port, id: mock.ID, what: what, opType: mock.OperationType, opName: mock.OperationName})
		}
	}
	return out
}

// surfaceKind names what a protocol routes by, for messages.
func surfaceKind(proto string) string {
	switch proto {
	case "grpc":
		return "method"
	case "graphql":
		return "operation"
	}
	return "path"
}

// conflictError is the error for two served mocks from different sources
// that can answer the same request. It says which, and what would fix it.
func conflictError(a, b surfaceClaim, aSource, bSource, example string) error {
	kind := surfaceKind(a.proto)
	var msg string
	if a.what == b.what {
		msg = fmt.Sprintf("%s %q is claimed by both %s and %s", kind, a.what, describeClaim(aSource, a), describeClaim(bSource, b))
	} else {
		msg = fmt.Sprintf("%s %q of %s overlaps %s %q of %s", kind, a.what, describeClaim(aSource, a), kind, b.what, describeClaim(bSource, b))
		if example != "" {
			msg += fmt.Sprintf(" (both would answer %s)", example)
		}
	}

	// What to tell the user depends on what can actually be remapped.
	packs := "the pack"
	if aSource != originLocal && bSource != originLocal {
		packs = "one of the packs"
	}
	own := fmt.Sprintf("a port_offset (it then gets a %s server of its own)", a.proto)
	if a.proto == "http" {
		own = "a port_offset (it then gets a port of its own)"
	}
	var advice string
	switch a.proto {
	case "http", "websocket", "coap":
		advice = fmt.Sprintf("give %s a path_prefix (its mocks then answer only under that prefix) or %s", packs, own)
		if a.prefix != "" || b.prefix != "" {
			advice = fmt.Sprintf("choose a path_prefix that no other source serves anything under, or give %s %s", packs, own)
		}
	default:
		advice = fmt.Sprintf("give %s %s", packs, own)
	}
	for _, c := range []surfaceClaim{a, b} {
		if c.unbound {
			advice = fmt.Sprintf("%q is a regex or match-all, which answers paths the other source may rely on; ", c.what) + advice
			break
		}
	}
	advice += ", or give the two mocks the same id so that one replaces the other (the local config's wins, else the later pack's)"
	return fmt.Errorf("pack: %s conflict on port %d: %s. Two sources may not answer the same requests: %s",
		a.proto, a.port, msg, advice)
}

func describeClaim(source string, c surfaceClaim) string {
	if c.id == "" {
		return source
	}
	return fmt.Sprintf("%s (mock %q)", source, c.id)
}
