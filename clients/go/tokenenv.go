package mocklydriver

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// RegistryTokenEnvVar returns the name of the environment variable mockly
// reads a registry's bearer token from: MOCKLY_REGISTRY_TOKEN_ followed by
// the host upper-cased, with "." written as "_", "-" as "__" and the ":"
// before a port as "___" (a bracketed IPv6 address becomes "_" and its 32
// hex digits). A trailing dot and leading zeros of the port are dropped
// first, as mockly does, so
//
//	mockly-packs.dever.dk  MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK
//	localhost:5000         MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000
func RegistryTokenEnvVar(host string) (string, error) {
	h := strings.TrimSpace(host)
	invalid := fmt.Errorf("mocklydriver: invalid registry host %q (want host[:port])", host)
	var b strings.Builder
	b.WriteString("MOCKLY_REGISTRY_TOKEN_")
	var port string
	if strings.HasPrefix(h, "[") {
		end := strings.Index(h, "]")
		if end < 0 {
			return "", invalid
		}
		addr, err := netip.ParseAddr(h[1:end])
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", invalid
		}
		rest := h[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", invalid
			}
			port = rest[1:]
		}
		a := addr.As16()
		fmt.Fprintf(&b, "_%X", a[:])
	} else {
		name := h
		if i := strings.LastIndex(h, ":"); i >= 0 {
			name, port = h[:i], h[i+1:]
			if port == "" {
				return "", invalid
			}
		}
		name = strings.TrimSuffix(name, ".")
		if len(name) > 253 || !hostnameRe.MatchString(name) {
			return "", invalid
		}
		r := strings.NewReplacer("-", "__", ".", "_")
		b.WriteString(r.Replace(strings.ToUpper(name)))
	}
	if port != "" || strings.HasSuffix(h, ":") {
		n, err := strconv.Atoi(port)
		if err != nil || len(port) > 5 || strings.Trim(port, "0123456789") != "" || n < 1 || n > 65535 {
			return "", invalid
		}
		fmt.Fprintf(&b, "___%d", n)
	}
	return b.String(), nil
}

// RegistryTokens maps a registry host ("host[:port]") to a bearer token.
// It is a plain map, so a map[string]string literal or variable can be
// used where it is expected; fmt, encoding/json and log/slog print its
// hosts with every token replaced by REDACTED.
type RegistryTokens map[string]string

// Format prints the hosts and "REDACTED" in place of each token, for every
// verb, so logging Options (%v, %+v, %#v) does not leak the tokens.
func (t RegistryTokens) Format(f fmt.State, verb rune) {
	goSyntax := verb == 'v' && f.Flag('#')
	if goSyntax && t == nil {
		fmt.Fprint(f, "mocklydriver.RegistryTokens(nil)")
		return
	}
	hosts := make([]string, 0, len(t))
	for host := range t {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	if goSyntax {
		fmt.Fprint(f, "mocklydriver.RegistryTokens{")
		for i, host := range hosts {
			if i > 0 {
				fmt.Fprint(f, ", ")
			}
			fmt.Fprintf(f, "%q:\"REDACTED\"", host)
		}
		fmt.Fprint(f, "}")
		return
	}
	fmt.Fprint(f, "map[")
	for i, host := range hosts {
		if i > 0 {
			fmt.Fprint(f, " ")
		}
		fmt.Fprintf(f, "%s:REDACTED", host)
	}
	fmt.Fprint(f, "]")
}

// String is the %v form of t: its hosts, with the tokens redacted.
func (t RegistryTokens) String() string { return fmt.Sprintf("%v", t) }

// redacted is t with every token replaced by "REDACTED".
func (t RegistryTokens) redacted() map[string]string {
	if t == nil {
		return nil
	}
	out := make(map[string]string, len(t))
	for host := range t {
		out[host] = "REDACTED"
	}
	return out
}

// MarshalJSON encodes the hosts with every token replaced by "REDACTED", so
// json-encoding Options (for a log line, say) does not leak the tokens.
func (t RegistryTokens) MarshalJSON() ([]byte, error) { return json.Marshal(t.redacted()) }

// LogValue makes log/slog log the hosts with every token replaced by
// "REDACTED".
func (t RegistryTokens) LogValue() slog.Value {
	hosts := make([]string, 0, len(t))
	for host := range t {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	attrs := make([]slog.Attr, 0, len(hosts))
	for _, host := range hosts {
		attrs = append(attrs, slog.String(host, "REDACTED"))
	}
	return slog.GroupValue(attrs...)
}

// RegistryTokenEnvVars maps each token's environment variable name (see
// [RegistryTokenEnvVar]) to the token. It fails on an invalid host, or on
// two hosts that are the same registry (such as "localhost:5000" and
// "LocalHost:05000"), which would otherwise overwrite one another. Errors
// name the hosts, never the tokens.
func RegistryTokenEnvVars(tokens map[string]string) (map[string]string, error) {
	env := make(map[string]string, len(tokens))
	seen := map[string]string{}
	hosts := make([]string, 0, len(tokens))
	for host := range tokens {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts) // a stable error for duplicates
	for _, host := range hosts {
		name, err := RegistryTokenEnvVar(host)
		if err != nil {
			return nil, err
		}
		if other, dup := seen[name]; dup {
			return nil, fmt.Errorf("mocklydriver: registry hosts %q and %q are the same registry", other, host)
		}
		seen[name] = host
		env[name] = tokens[host]
	}
	return env, nil
}

// registryTokenEnv turns Options.RegistryTokens into "NAME=token" entries,
// sorted by name. Errors name the host, never the token.
func registryTokenEnv(tokens map[string]string) ([]string, error) {
	vars, err := RegistryTokenEnvVars(tokens)
	if err != nil {
		return nil, err
	}
	env := make([]string, 0, len(vars))
	for name, token := range vars {
		env = append(env, name+"="+token)
	}
	sort.Strings(env)
	return env, nil
}
