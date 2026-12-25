package pack

import (
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// applyRemaps shifts every port a pack binds by its port_offset and moves
// every path it serves under its path_prefix: HTTP mocks (literal, wildcard,
// match-all and regex paths alike), WebSocket mocks, and the GraphQL
// endpoint. A path that can't be moved is an error — the alternative is a
// mock that keeps answering outside the prefix on a shared port.
func applyRemaps(cfg *config.Config, spec Spec, label string) error {
	p := &cfg.Protocols
	if off := spec.PortOffset; off != 0 {
		v := reflect.ValueOf(p).Elem()
		for i := 0; i < v.NumField(); i++ {
			if pv := v.Field(i); !pv.IsNil() {
				port := pv.Elem().FieldByName("Port")
				port.SetInt(port.Int() + int64(off))
			}
		}
		if p.HTTP != nil {
			for i := range p.HTTP.Listeners {
				p.HTTP.Listeners[i].Port += off
			}
		}
		if p.FTP != nil && p.FTP.PassivePortStart > 0 {
			p.FTP.PassivePortStart += off
		}
	}
	pre := spec.PathPrefix
	if pre == "" {
		return nil
	}
	if p.HTTP != nil {
		for i := range p.HTTP.Mocks {
			m := &p.HTTP.Mocks[i]
			var err error
			if r := &m.Request; r.PathRegex != "" {
				r.PathRegex, err = prefixRegex(pre, r.PathRegex)
			} else {
				r.Path, err = prefixPath(pre, r.Path)
			}
			if err != nil {
				return fmt.Errorf("pack %s: path_prefix %q can't be applied to http mock %q: %w", label, pre, m.ID, err)
			}
		}
	}
	if p.WebSocket != nil {
		for i := range p.WebSocket.Mocks {
			m := &p.WebSocket.Mocks[i]
			switch {
			case m.Path == "":
			case strings.HasPrefix(m.Path, "/"):
				m.Path = pre + m.Path
			default:
				return fmt.Errorf("pack %s: path_prefix %q can't be applied to websocket mock %q: path %q does not start with \"/\"", label, pre, m.ID, m.Path)
			}
		}
	}
	if p.GraphQL != nil {
		path := p.GraphQL.Path
		if path == "" {
			path = defaultGraphQLPath
		}
		p.GraphQL.Path = pre + path
	}
	return nil
}

// prefixPath moves an HTTP mock's path pattern (as the request matcher reads
// it: see engine's matchPath) under prefix, so that it matches exactly
// prefix + what it matched before:
//
//   - "" and "*" match every path, so they become prefix + "/*": every path
//     under the prefix;
//   - "re:<regex>" is rewritten by prefixRegex;
//   - anything else (literal, "/*" suffix, "*" and "{name}" segments) is a
//     path starting with "/" and simply gets the prefix in front.
func prefixPath(prefix, pattern string) (string, error) {
	switch {
	case pattern == "" || pattern == "*":
		return prefix + "/*", nil
	case strings.HasPrefix(pattern, "re:"):
		re, err := prefixRegex(prefix, strings.TrimPrefix(pattern, "re:"))
		if err != nil {
			return "", err
		}
		return "re:" + re, nil
	case strings.HasPrefix(pattern, "/"):
		return prefix + pattern, nil
	}
	return "", fmt.Errorf("path %q does not start with \"/\"", pattern)
}

// prefixRegex rewrites a path regex so that it matches prefix+s exactly when
// expr matched s. Path regexes are searched for, not anchored, so this is
// not a matter of gluing the prefix on: the result is anchored to the prefix,
// and
//
//   - where expr starts with "^" (the usual case; also at the start of each
//     top-level alternative or group), the "^" moves to just after the prefix;
//   - where it doesn't, expr may still match anywhere in what follows the
//     prefix.
//
// A "^" anywhere else (inside a repetition, after other tokens, or a
// multi-line "(?m)^") has no equivalent once a prefix is in front of it, and
// is an error.
func prefixRegex(prefix, expr string) (string, error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return "", fmt.Errorf("regex %q: %w", expr, err)
	}
	rest, err := afterPrefix(re)
	if err != nil {
		return "", fmt.Errorf("regex %q: %w", expr, err)
	}
	return "^" + regexp.QuoteMeta(prefix) + rest, nil
}

// afterPrefix returns an expression that, matched at the position right
// after the prefix, accepts what an unanchored search for re accepted. The
// result is always safe to concatenate with what precedes and follows it.
func afterPrefix(re *syntax.Regexp) (string, error) {
	if !hasBegin(re) {
		return "(?s:.*)(?:" + re.String() + ")", nil
	}
	switch re.Op {
	case syntax.OpBeginText:
		return "", nil
	case syntax.OpCapture:
		inner, err := afterPrefix(re.Sub[0])
		if err != nil {
			return "", err
		}
		if re.Name != "" {
			return "(?P<" + re.Name + ">" + inner + ")", nil
		}
		return "(" + inner + ")", nil
	case syntax.OpAlternate:
		alts := make([]string, len(re.Sub))
		for i, sub := range re.Sub {
			alt, err := afterPrefix(sub)
			if err != nil {
				return "", err
			}
			alts[i] = alt
		}
		return "(?:" + strings.Join(alts, "|") + ")", nil
	case syntax.OpConcat:
		// "^" is only meaningful in the leading element.
		tail := &syntax.Regexp{Op: syntax.OpConcat, Sub: re.Sub[1:]}
		if hasBegin(tail) {
			break
		}
		head, err := afterPrefix(re.Sub[0])
		if err != nil {
			return "", err
		}
		return head + tail.String(), nil
	}
	return "", fmt.Errorf("\"^\" is only supported at the start of the expression (or of a top-level alternative)")
}

// hasBegin reports whether re contains a start-of-text or start-of-line
// assertion anywhere.
func hasBegin(re *syntax.Regexp) bool {
	if re.Op == syntax.OpBeginText || re.Op == syntax.OpBeginLine {
		return true
	}
	for _, sub := range re.Sub {
		if hasBegin(sub) {
			return true
		}
	}
	return false
}
