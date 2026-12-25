package pack

import (
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

// registryTokenEnvPrefix + the encoded host names the env var holding a
// bearer token for that registry (see TokenEnvVar). It lets ephemeral CI
// runners authenticate without any stored session.
const registryTokenEnvPrefix = "MOCKLY_REGISTRY_TOKEN_"

// TokenEnvVar returns the name of the env var checked for host's bearer
// token: MOCKLY_REGISTRY_TOKEN_ followed by the host, upper-cased, with
//
//	"."  →  "_"
//	"-"  →  "__"
//	":"  →  "___"   (before a port)
//
// so for example
//
//	mockly-packs.dever.dk               MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK
//	mockly-registry.acme.internal:5000  MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000
//	localhost:5000                      MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000
//
// A bracketed IPv6 literal becomes "_" followed by the address's 32 hex
// digits ("[::1]:5000" is ..._00000000000000000000000000000001___5000).
//
// The encoding is injective: two different registry hosts never share a
// variable, so a token set for one registry can't be sent to a lookalike
// ("packs.acme.com" and "packs-acme.com" used to map to the same name).
// That holds because of what a valid host looks like (see validateHost): in
// a hostname "." and "-" are never adjacent to each other or to the ":" of a
// port, and a hostname never starts with either — so between two
// alphanumerics a run of one underscore can only be a dot, three only the
// port colon, and an even run only hyphens; and only an IPv6 literal starts
// with an underscore. HostFromTokenEnvVar is the inverse.
//
// Hosts are compared the way DNS compares them: letter case, a trailing dot,
// leading zeros of a port and the spelling of an IPv6 address don't make a
// different registry, and don't make a different variable either.
//
// For a string that is not a valid registry host the result is still a
// usable variable name but carries no such guarantee; TokenFromEnv never
// reads a token for one.
func TokenEnvVar(host string) string {
	if c, err := canonicalHost(host); err == nil {
		host = c
	}
	var b strings.Builder
	b.WriteString(registryTokenEnvPrefix)
	name, port := host, ""
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if addr, err := netip.ParseAddr(host[1:max(end, 1)]); err == nil && end > 0 {
			b.WriteByte('_')
			fmt.Fprintf(&b, "%X", addr.As16())
			name, port = "", strings.TrimPrefix(host[end+1:], ":")
		}
	} else if i := strings.LastIndex(host, ":"); i >= 0 {
		name, port = host[:i], host[i+1:]
	}
	for _, r := range strings.ToUpper(name) {
		switch {
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '.':
			b.WriteString("_")
		case r == '-':
			b.WriteString("__")
		default: // not part of any valid host
			fmt.Fprintf(&b, "_____%X_", r)
		}
	}
	if port != "" {
		b.WriteString("___")
		b.WriteString(port)
	}
	return b.String()
}

// HostFromTokenEnvVar is the inverse of TokenEnvVar: the (canonical) registry
// host a MOCKLY_REGISTRY_TOKEN_* variable name stands for. It fails for a
// name TokenEnvVar would not produce for any valid host.
func HostFromTokenEnvVar(name string) (string, error) {
	host, ok := decodeTokenEnvVar(name)
	// Only names that are exactly what TokenEnvVar produces count: that is
	// what makes the two functions inverses of each other.
	if c, err := canonicalHost(host); !ok || err != nil || c != host || TokenEnvVar(host) != name {
		return "", fmt.Errorf("pack: %q is not a registry token variable name", name)
	}
	return host, nil
}

// GuessTokenEnvHost guesses the registry host meant by a
// MOCKLY_REGISTRY_TOKEN_* name that HostFromTokenEnvVar refuses, for the
// usual mistake: a port written with one "_" (as a dot) instead of "___"
// ("..._LOCALHOST_5000" for localhost:5000). It returns the host and its
// actual variable name, or ok false when there is no plausible guess.
func GuessTokenEnvHost(name string) (host, envVar string, ok bool) {
	decoded, ok := decodeTokenEnvVar(name)
	if !ok || strings.ContainsAny(decoded, ":[") {
		return "", "", false
	}
	i := strings.LastIndex(decoded, ".")
	if i <= 0 || strings.Trim(decoded[i+1:], "0123456789") != "" {
		return "", "", false
	}
	guess, err := canonicalHost(decoded[:i] + ":" + decoded[i+1:])
	if err != nil || TokenEnvVar(guess) == name {
		return "", "", false
	}
	return guess, TokenEnvVar(guess), true
}

// decodeTokenEnvVar decodes a MOCKLY_REGISTRY_TOKEN_* name character by
// character, without checking the result is a valid host.
func decodeTokenEnvVar(name string) (string, bool) {
	enc, ok := strings.CutPrefix(name, registryTokenEnvPrefix)
	if !ok || enc == "" {
		return "", false
	}
	var b strings.Builder
	if strings.HasPrefix(enc, "_") { // an IPv6 literal
		if len(enc) < 33 {
			return "", false
		}
		var raw [16]byte
		if _, err := hex.Decode(raw[:], []byte(enc[1:33])); err != nil {
			return "", false
		}
		b.WriteString("[" + netip.AddrFrom16(raw).String() + "]")
		enc = enc[33:]
	}
	for i := 0; i < len(enc); {
		c := enc[i]
		if c != '_' {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
			i++
			continue
		}
		run := 0
		for i < len(enc) && enc[i] == '_' {
			run++
			i++
		}
		switch {
		case run == 1:
			b.WriteByte('.')
		case run == 3:
			b.WriteByte(':')
		case run%2 == 0:
			b.WriteString(strings.Repeat("-", run/2))
		default:
			return "", false
		}
	}
	return b.String(), true
}

// canonicalHost validates a registry host and returns the one spelling used
// to key credentials by: lower-case, no trailing dot on the hostname, no
// leading zeros on the port, and an IPv6 literal in its canonical (RFC 5952)
// text form.
func canonicalHost(host string) (string, error) {
	host = strings.TrimSpace(host)
	name, port := host, ""
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end < 0 {
			return "", fmt.Errorf("pack: invalid registry host %q", host)
		}
		name, port = host[:end+1], host[end+1:]
	} else if i := strings.LastIndex(host, ":"); i >= 0 {
		name, port = host[:i], host[i:]
	}
	if !strings.HasPrefix(name, "[") {
		name = strings.TrimSuffix(name, ".")
	}
	if err := validateHost(name + port); err != nil {
		return "", err
	}
	if strings.HasPrefix(name, "[") {
		addr, err := netip.ParseAddr(name[1 : len(name)-1])
		if err != nil {
			return "", fmt.Errorf("pack: invalid registry host %q", host)
		}
		name = "[" + addr.String() + "]"
	} else {
		name = strings.ToLower(name)
	}
	if port != "" {
		p := strings.TrimLeft(port[1:], "0")
		port = ":" + p
	}
	return name + port, nil
}

// TokenFromEnv returns the token in TokenEnvVar(host), or "" if there is
// none or host is not a valid registry host.
func TokenFromEnv(host string) string {
	if _, err := canonicalHost(host); err != nil {
		return ""
	}
	return strings.TrimSpace(os.Getenv(TokenEnvVar(host)))
}
