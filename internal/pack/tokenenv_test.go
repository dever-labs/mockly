package pack_test

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestTokenEnvVarExamples(t *testing.T) {
	for host, want := range map[string]string{
		"mockly-packs.dever.dk":              "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK",
		"mockly-registry.acme.internal:5000": "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000",
		"localhost:5000":                     "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000",
		"127.0.0.1:8080":                     "MOCKLY_REGISTRY_TOKEN_127_0_0_1___8080",
		"xn--bcher-kva.example":              "MOCKLY_REGISTRY_TOKEN_XN____BCHER__KVA_EXAMPLE",
		"[::1]:5000":                         "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000",
		// One registry, one variable, however the host is spelled.
		"Mockly-Packs.Dever.DK.": "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK",
		"localhost:05000":        "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000",
		"[0:0:0:0:0:0:0:1]:5000": "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000",
	} {
		if got := pack.TokenEnvVar(host); got != want {
			t.Errorf("TokenEnvVar(%q) = %s, want %s", host, got, want)
		}
	}
}

// TestTokenEnvVarLookalikeHostsDoNotShareAToken is the regression test for
// every non-alphanumeric host character mapping to "_": a config naming
// packs-acme.com was sent the token set for packs.acme.com.
func TestTokenEnvVarLookalikeHostsDoNotShareAToken(t *testing.T) {
	pairs := [][2]string{
		{"packs.acme.com", "packs-acme.com"},
		{"a.b.example", "a-b.example"},
		{"reg.example:5000", "reg.example.5000"},
		{"reg.example:5000", "reg.example-5000"},
		{"a--b.example", "a.b.example"},
		{"a-b.example", "a--b.example"},
		{"[::1]", "0.0.0.1"},
	}
	for _, p := range pairs {
		real, lookalike := p[0], p[1]
		t.Run(real+" vs "+lookalike, func(t *testing.T) {
			if pack.TokenEnvVar(real) == pack.TokenEnvVar(lookalike) {
				t.Errorf("%s and %s share %s", real, lookalike, pack.TokenEnvVar(real))
			}
			t.Setenv(pack.TokenEnvVar(real), "REAL-SECRET")
			if got := pack.TokenFromEnv(lookalike); got != "" {
				t.Errorf("lookalike host %s would be sent the token of %s", lookalike, real)
			}
			if got := pack.TokenFromEnv(real); got != "REAL-SECRET" {
				t.Errorf("TokenFromEnv(%s) = %q", real, got)
			}
		})
	}
}

func TestTokenFromEnvIgnoresInvalidHosts(t *testing.T) {
	for _, host := range []string{"", "a..b", "-a.example", "a.example:", "a/b", "a_b.example", "[::1", "a.example:99999"} {
		t.Setenv(pack.TokenEnvVar(host), "s3cret")
		if got := pack.TokenFromEnv(host); got != "" {
			t.Errorf("TokenFromEnv(%q) = %q, want nothing for an invalid host", host, got)
		}
	}
}

// TestTokenEnvVarIsInjectiveExhaustive enumerates every string up to 8
// characters over an alphabet that covers each structural character of a
// host, keeps the valid hosts, and requires distinct (canonical) hosts to get
// distinct variable names that decode back to the host.
func TestTokenEnvVarIsInjectiveExhaustive(t *testing.T) {
	const alphabet = "a1-.:"
	maxLen := 8
	if testing.Short() {
		maxLen = 6
	}
	seen := map[string]string{} // variable name -> canonical host
	valid := 0
	var walk func(prefix []byte)
	walk = func(prefix []byte) {
		if len(prefix) > 0 {
			host := string(prefix)
			if canon, err := pack.CanonicalHost(host); err == nil {
				valid++
				name := pack.TokenEnvVar(host)
				if prev, dup := seen[name]; dup && prev != canon {
					t.Fatalf("%s and %s share %s", prev, canon, name)
				}
				seen[name] = canon
				back, err := pack.HostFromTokenEnvVar(name)
				if err != nil || back != canon {
					t.Fatalf("HostFromTokenEnvVar(TokenEnvVar(%q)) = %q, %v; want %q", host, back, err, canon)
				}
			}
		}
		if len(prefix) == maxLen {
			return
		}
		for i := 0; i < len(alphabet); i++ {
			walk(append(prefix, alphabet[i]))
		}
	}
	walk(nil)
	if valid < 1000 {
		t.Fatalf("only %d valid hosts enumerated; the test is not exercising the grammar", valid)
	}
}

// randomHost generates a valid registry host from the grammar validateHost
// accepts: a hostname or IPv4 address, or a bracketed IPv6 literal, with an
// optional port.
func randomHost(r *rand.Rand) string {
	const alnum = "abcdefghijklmnopqrstuvwxyz0123456789ABCXYZ"
	var b strings.Builder
	if r.Intn(6) == 0 {
		b.WriteByte('[')
		groups := 8
		compressAt := -1
		if r.Intn(2) == 0 {
			compressAt = r.Intn(7)
			groups = 7 - r.Intn(3)
		}
		for i := 0; i < groups; i++ {
			if i == compressAt {
				b.WriteString(":")
				if i == 0 {
					b.WriteString(":")
				}
				continue
			}
			b.WriteString(strings.Repeat("0", r.Intn(2)) + string("0123456789abcdefABCDEF"[r.Intn(22)]))
			if i < groups-1 {
				b.WriteByte(':')
			}
		}
		b.WriteByte(']')
	} else {
		labels := 1 + r.Intn(4)
		for i := 0; i < labels; i++ {
			if i > 0 {
				b.WriteByte('.')
			}
			n := 1 + r.Intn(6)
			for j := 0; j < n; j++ {
				if j > 0 && j < n-1 && r.Intn(3) == 0 {
					b.WriteByte('-')
				} else {
					b.WriteByte(alnum[r.Intn(len(alnum))])
				}
			}
		}
		if r.Intn(8) == 0 {
			b.WriteByte('.')
		}
	}
	if r.Intn(2) == 0 {
		b.WriteString(":" + strings.Repeat("0", r.Intn(2)) + []string{"1", "80", "443", "5000", "65535"}[r.Intn(5)])
	}
	return b.String()
}

func TestTokenEnvVarIsInjectiveRandom(t *testing.T) {
	r := rand.New(rand.NewSource(20261225))
	seen := map[string]string{}
	valid, ipv6 := 0, 0
	rounds := 200000
	if raceEnabled || testing.Short() {
		rounds = 40000 // several times slower under the race detector
	}
	for i := 0; i < rounds; i++ {
		host := randomHost(r)
		canon, err := pack.CanonicalHost(host)
		if err != nil {
			continue // e.g. a trailing dot before a port is fine, "::" twice is not
		}
		valid++
		if strings.HasPrefix(canon, "[") {
			ipv6++
		}
		name := pack.TokenEnvVar(host)
		if strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
			t.Fatalf("TokenEnvVar(%q) = %q is not a portable variable name", host, name)
		}
		if prev, dup := seen[name]; dup && prev != canon {
			t.Fatalf("%s and %s share %s", prev, canon, name)
		}
		seen[name] = canon
		if back, err := pack.HostFromTokenEnvVar(name); err != nil || back != canon {
			t.Fatalf("HostFromTokenEnvVar(TokenEnvVar(%q)) = %q, %v; want %q", host, back, err, canon)
		}
	}
	if valid < rounds/2 || ipv6 < rounds/40 {
		t.Fatalf("generator produced %d valid hosts (%d IPv6); not exercising the grammar", valid, ipv6)
	}
}

func TestHostFromTokenEnvVarRejectsNonCanonicalNames(t *testing.T) {
	for _, name := range []string{
		"MOCKLY_REGISTRY_TOKEN_",
		"OTHER_PREFIX_A",
		"MOCKLY_REGISTRY_TOKEN_A_____B",                                   // five underscores: nothing encodes to that
		"MOCKLY_REGISTRY_TOKEN_A_",                                        // trailing dot is never emitted
		"MOCKLY_REGISTRY_TOKEN_a_b",                                       // lower case is never emitted
		"MOCKLY_REGISTRY_TOKEN_A___B",                                     // a port is digits
		"MOCKLY_REGISTRY_TOKEN__0000000000000000000000000000000G",         // not hex
		"MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001_EXAMPLE", // nothing follows an address but a port
	} {
		if host, err := pack.HostFromTokenEnvVar(name); err == nil {
			t.Errorf("HostFromTokenEnvVar(%q) = %q, want an error", name, host)
		}
	}
}

// TestHostFromTokenEnvVarRejectsShortIPv6Names: a name that starts like an
// IPv6 literal's ("_" and 32 hex digits) but is shorter is not a token
// variable — and must not be sliced as if it were long enough.
func TestHostFromTokenEnvVarRejectsShortIPv6Names(t *testing.T) {
	const prefix = "MOCKLY_REGISTRY_TOKEN_"
	full := "_" + strings.Repeat("0", 31) + "1" // ::1
	if host, err := pack.HostFromTokenEnvVar(prefix + full); err != nil || host != "[::1]" {
		t.Fatalf("HostFromTokenEnvVar(%s) = %q, %v", prefix+full, host, err)
	}
	for cut := 0; cut < len(full); cut++ {
		name := prefix + full[:cut]
		if host, err := pack.HostFromTokenEnvVar(name); err == nil {
			t.Errorf("HostFromTokenEnvVar(%q) = %q, want an error", name, host)
		}
	}
	for _, name := range []string{prefix + "_AB", prefix + "_", prefix + "__", prefix + "_" + strings.Repeat("G", 32)} {
		if host, err := pack.HostFromTokenEnvVar(name); err == nil {
			t.Errorf("HostFromTokenEnvVar(%q) = %q, want an error", name, host)
		}
	}
}

// TestTokenAndHostAreTrimmed: white space around a token in the environment
// (a trailing newline from `export X=$(cat token)` or a CI secret) is not
// part of the token, and around a host is not part of the host.
func TestTokenAndHostAreTrimmed(t *testing.T) {
	t.Setenv(pack.TokenEnvVar("reg.example"), "  s3cret\n")
	if got := pack.TokenFromEnv("reg.example"); got != "s3cret" {
		t.Errorf("TokenFromEnv = %q, want the token without the white space around it", got)
	}
	t.Setenv(pack.TokenEnvVar("blank.example"), " \t\n")
	if got := pack.TokenFromEnv("blank.example"); got != "" {
		t.Errorf("a token of white space only = %q, want none", got)
	}
	for _, spelled := range []string{" reg.example", "reg.example\n", "\tReg.Example. "} {
		if got, err := pack.CanonicalHost(spelled); err != nil || got != "reg.example" {
			t.Errorf("CanonicalHost(%q) = %q, %v", spelled, got, err)
		}
		if got := pack.TokenFromEnv(spelled); got != "s3cret" {
			t.Errorf("TokenFromEnv(%q) = %q", spelled, got)
		}
	}
}

// A name whose decoding ends in a numeric label — a port written with one
// "_" — names no host: no hostname ends in a numeric label. It is refused,
// and the host that was meant is guessed.
func TestHostFromTokenEnvVarRejectsNumericLastLabel(t *testing.T) {
	for name, want := range map[string]string{
		"MOCKLY_REGISTRY_TOKEN_127_0_0_1_5077":         "127.0.0.1:5077",
		"MOCKLY_REGISTRY_TOKEN_LOCALHOST_5000":         "localhost:5000",
		"MOCKLY_REGISTRY_TOKEN_PACKS_ACME_COM_0443":    "packs.acme.com:443",
		"MOCKLY_REGISTRY_TOKEN_MY__REG_ACME_LAN_8080":  "my-reg.acme.lan:8080",
		"MOCKLY_REGISTRY_TOKEN_1_2_3":                  "", // "1.2" is no host either
		"MOCKLY_REGISTRY_TOKEN_PACKS_ACME_COM_99999":   "",
		"MOCKLY_REGISTRY_TOKEN_PACKS_ACME_COM___443_1": "",
	} {
		if host, err := pack.HostFromTokenEnvVar(name); err == nil {
			t.Errorf("HostFromTokenEnvVar(%s) = %q, want an error", name, host)
		}
		host, envVar, ok := pack.GuessTokenEnvHost(name)
		if want == "" {
			if ok {
				t.Errorf("GuessTokenEnvHost(%s) = %q, %q, want no guess", name, host, envVar)
			}
			continue
		}
		if !ok || host != want || envVar != pack.TokenEnvVar(want) {
			t.Errorf("GuessTokenEnvHost(%s) = %q, %q, %v; want %q, %q", name, host, envVar, ok, want, pack.TokenEnvVar(want))
		}
	}
	// A well-formed name has nothing to guess.
	if _, _, ok := pack.GuessTokenEnvHost("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000"); ok {
		t.Error("GuessTokenEnvHost guessed for a valid name")
	}
	for _, host := range []string{"127.0.0.1.5077", "localhost.5000", "1.2.3", "a.b.0"} {
		if err := pack.ValidateHost(host); err == nil {
			t.Errorf("ValidateHost(%q) = nil, want an error", host)
		}
	}
	for _, host := range []string{"127.0.0.1", "10.0.0.1:80", "packs.acme9.com", "9.example", "a1"} {
		if err := pack.ValidateHost(host); err != nil {
			t.Errorf("ValidateHost(%q) = %v", host, err)
		}
	}
}
