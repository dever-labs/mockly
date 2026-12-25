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

// DisplayPath renders where an HTTP mock answers, for listings and messages:
// its path pattern (or "re:<path_regex>"), under its PathPrefix if it has
// one. A pattern that is a regex or match-all is shown next to the prefix
// rather than glued to it, since it is matched against what follows the
// prefix: "/pay + re:^/status$", "/pay/*".
func (r HTTPRequest) DisplayPath() string {
	return displayPath(r.PathPrefix, r.Path, r.PathRegex)
}

// DisplayPath is HTTPRequest.DisplayPath for a CoAP mock.
func (m CoAPMock) DisplayPath() string {
	return displayPath(m.PathPrefix, m.Path, m.PathRegex)
}

func displayPath(prefix, pattern, regex string) string {
	if regex != "" {
		pattern = "re:" + regex
	}
	switch {
	case prefix == "":
		return pattern
	case pattern == "" || pattern == "*":
		return prefix + "/*"
	case strings.HasPrefix(pattern, "re:"):
		return prefix + " + " + pattern
	case pattern == "/":
		return prefix
	}
	return prefix + pattern
}
