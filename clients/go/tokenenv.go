package mocklydriver

import (
	"fmt"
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
// used where it is expected; fmt prints its hosts with every token
// replaced by REDACTED.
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

// registryTokenEnv turns Options.RegistryTokens into "NAME=token" entries,
// sorted by name. Errors name the host, never the token.
func registryTokenEnv(tokens map[string]string) ([]string, error) {
	env := make([]string, 0, len(tokens))
	seen := map[string]string{}
	for host, token := range tokens {
		name, err := RegistryTokenEnvVar(host)
		if err != nil {
			return nil, err
		}
		if other, dup := seen[name]; dup {
			return nil, fmt.Errorf("mocklydriver: registry hosts %q and %q are the same registry", other, host)
		}
		seen[name] = host
		env = append(env, name+"="+token)
	}
	sort.Strings(env)
	return env, nil
}
