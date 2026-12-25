package config

import (
	"fmt"
	"strings"
)

// CheckPathPrefix validates a path prefix (a pack's path_prefix, which ends
// up in HTTPRequest.PathPrefix): one or more literal path segments, written
// "/seg" or "/seg/seg". Each segment is made of the URL "unreserved"
// characters only — letters, digits, "-", "_", "." and "~" — so a prefix can
// never be read as a pattern ("*", "{name}", "re:"), carry a query or
// fragment, or need escaping. "." and ".." segments, empty segments ("//")
// and a trailing "/" are refused.
func CheckPathPrefix(prefix string) error {
	const rule = `it must be one or more literal path segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)`
	if !strings.HasPrefix(prefix, "/") {
		return fmt.Errorf("path_prefix %q must start with \"/\": %s", prefix, rule)
	}
	if strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("path_prefix %q must not end with \"/\": %s", prefix, rule)
	}
	for _, seg := range strings.Split(prefix[1:], "/") {
		switch {
		case seg == "":
			return fmt.Errorf("path_prefix %q has an empty segment (\"//\"): %s", prefix, rule)
		case seg == "." || seg == "..":
			return fmt.Errorf("path_prefix %q must not contain a %q segment: %s", prefix, seg, rule)
		}
		for _, c := range seg {
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_.~", c)
			if !ok {
				return fmt.Errorf("path_prefix %q contains %q: %s", prefix, string(c), rule)
			}
		}
	}
	return nil
}

// DisplayPath renders where an HTTP mock answers, for listings and messages.
// It is the one place that does: the management API serves it as a mock's
// "effective_path" and the UI shows that, rather than each of them putting
// prefix and pattern together their own way.
//
// What is shown follows what engine.MatchRequestPath does with the mock's
// path fields, so that it never suggests a path the mock does not answer:
//
//   - without a PathPrefix it is the path pattern as written, "re:<regex>"
//     for a path_regex, and "*" for an empty pattern (which, like "*",
//     matches every path);
//   - under a PathPrefix, the pattern is matched against what follows the
//     prefix, which always starts with "/". A pattern that starts with "/"
//     is therefore shown glued to the prefix ("/pay" + "/users/{id}" is
//     "/pay/users/{id}", "/pay" + "/x/*" is "/pay/x/*"), "/" alone as the
//     prefix itself ("/pay"; the mock answers "/pay" and "/pay/"), and a
//     match-all ("" or "*") as "/pay/*", never "/pay*": "/payments" is
//     outside the prefix;
//   - anything else under a prefix — a regex, or a pattern without a leading
//     "/" — is shown next to the prefix rather than glued to it, since gluing
//     would read as a different path: "/pay + re:^/status$".
func (r HTTPRequest) DisplayPath() string {
	return displayPath(r.PathPrefix, r.Path, r.PathRegex)
}

// DisplayPath is HTTPRequest.DisplayPath for a CoAP mock.
func (m CoAPMock) DisplayPath() string {
	return displayPath(m.PathPrefix, m.Path, m.PathRegex)
}

func displayPath(prefix, pattern, regex string) string {
	if regex != "" {
		// path_regex takes priority over path, as in MatchRequestPath.
		pattern = "re:" + regex
	}
	matchAll := pattern == "" || pattern == "*"
	switch {
	case prefix == "" && matchAll:
		return "*"
	case prefix == "":
		return pattern
	case matchAll:
		return prefix + "/*"
	case pattern == "/":
		return prefix
	case strings.HasPrefix(pattern, "/"):
		return prefix + pattern
	}
	return prefix + " + " + pattern
}
