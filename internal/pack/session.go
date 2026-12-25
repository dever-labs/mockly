package pack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// sessionsFileEnv overrides where registry sessions are stored (tests, CI).
const sessionsFileEnv = "MOCKLY_SESSIONS_FILE"

// credentialHelperTimeout bounds one credential-helper invocation (on top of
// whatever deadline the caller's context carries).
const credentialHelperTimeout = 30 * time.Second

// sessionsLockTimeout bounds the wait for another mockly process that is
// updating the session store.
const sessionsLockTimeout = 10 * time.Second

// SessionsVersion is the session store format this build reads and writes.
const SessionsVersion = 1

// Session is one host's stored credential: a static token, or an external
// credential helper run on demand (never both). Sessions live on the
// machine, keyed by host — never in mockly.yaml or mockly.lock.
type Session struct {
	Token            string    `json:"token,omitempty"`
	CredentialHelper string    `json:"credential_helper,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// Sessions is the on-disk session store. Its keys are normalised hosts (see
// NormalizeHost); use Get, Set and Delete rather than indexing with a host
// as the user typed it.
type Sessions struct {
	Version  int                 `json:"version"`
	Sessions map[string]*Session `json:"sessions"`
}

// ErrSessionsCorrupt is returned (wrapped) by LoadSessions when the store
// exists but can't be used: it isn't valid JSON, or isn't a version this
// build understands.
var ErrSessionsCorrupt = errors.New("session store is unusable")

// SessionWarning receives the one-time warning about an unusable session
// store that is being treated as empty. It prints to stderr by default.
var SessionWarning = func(msg string) { fmt.Fprintln(os.Stderr, "warning: "+msg) }

// sessionWarned remembers which warnings were already issued, so a command
// making many registry requests says it once.
var sessionWarned sync.Map

func warnSessionsOnce(msg string) {
	if _, dup := sessionWarned.LoadOrStore(msg, true); !dup {
		SessionWarning(msg)
	}
}

// NormalizeHost returns host as the session store and the token env var key
// it: lower-cased and without a trailing dot on the hostname, so
// "Registry.Acme.Internal." and "registry.acme.internal" are one host.
func NormalizeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	name, port := host, ""
	// A bracketed IPv6 literal contains colons of its own.
	if i := strings.LastIndex(host, ":"); i >= 0 && !strings.HasSuffix(host, "]") {
		name, port = host[:i], host[i:]
	}
	return strings.TrimSuffix(name, ".") + port
}

// ValidateHost reports whether host is a well-formed registry host[:port],
// the form a pack reference's host segment takes.
func ValidateHost(host string) error { return validateHost(host) }

// SessionsPath returns the session store location: $MOCKLY_SESSIONS_FILE, or
// ~/.mockly/sessions.json.
func SessionsPath() (string, error) {
	if v := os.Getenv(sessionsFileEnv); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("pack: locating home dir: %w", err)
	}
	return filepath.Join(home, ".mockly", "sessions.json"), nil
}

func emptySessions() *Sessions {
	return &Sessions{Version: SessionsVersion, Sessions: map[string]*Session{}}
}

// LoadSessions reads the session store; a missing file is an empty store. A
// file that can't be parsed, or whose version this build doesn't know,
// returns an error wrapping ErrSessionsCorrupt that names the file.
func LoadSessions() (*Sessions, error) {
	path, err := SessionsPath()
	if err != nil {
		return nil, err
	}
	return loadSessionsFrom(path)
}

func loadSessionsFrom(path string) (*Sessions, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the user's own session store
	if errors.Is(err, os.ErrNotExist) {
		return emptySessions(), nil
	}
	if err != nil {
		return nil, err
	}
	var s Sessions
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("pack: %w: parsing %s: %w", ErrSessionsCorrupt, path, err)
	}
	if s.Version != SessionsVersion {
		return nil, fmt.Errorf("pack: %w: %s has version %d, this mockly reads version %d",
			ErrSessionsCorrupt, path, s.Version, SessionsVersion)
	}
	// Stores written before hosts were normalised may hold mixed-case keys.
	normalised := make(map[string]*Session, len(s.Sessions))
	for host, sess := range s.Sessions {
		if sess != nil {
			normalised[NormalizeHost(host)] = sess
		}
	}
	s.Sessions = normalised
	return &s, nil
}

// UpdateSessions applies fn to the session store and saves the result, all
// under an exclusive lock on the store, so concurrent `mockly auth` commands
// can't lose each other's changes. A store that can't be parsed is replaced
// (after a warning naming it): that is how `auth login` and `auth logout`
// recover from a corrupt file. If fn returns an error nothing is written.
func UpdateSessions(fn func(*Sessions) error) error {
	path, err := SessionsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionsLockTimeout)
	defer cancel()
	lock, err := AcquireFileLock(ctx, path+".lock")
	if err != nil {
		return fmt.Errorf("pack: locking the session store: %w", err)
	}
	defer lock.Unlock() //nolint:errcheck // nothing to do about a failed unlock

	s, err := loadSessionsFrom(path)
	if errors.Is(err, ErrSessionsCorrupt) {
		SessionWarning(fmt.Sprintf("%v; replacing it", err))
		s, err = emptySessions(), nil
	}
	if err != nil {
		return err
	}
	if err := fn(s); err != nil {
		return err
	}
	return s.saveTo(path)
}

// Save writes the store with owner-only permissions (0600 file, 0700 dir),
// since it holds bearer tokens. It does not lock the store: use
// UpdateSessions for a read-modify-write.
func (s *Sessions) Save() error {
	path, err := SessionsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return s.saveTo(path)
}

func (s *Sessions) saveTo(path string) error {
	s.Version = SessionsVersion
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sessions-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Get returns host's session, or nil.
func (s *Sessions) Get(host string) *Session { return s.Sessions[NormalizeHost(host)] }

// Set stores host's session, replacing any previous one.
func (s *Sessions) Set(host string, sess *Session) {
	if s.Sessions == nil {
		s.Sessions = map[string]*Session{}
	}
	s.Sessions[NormalizeHost(host)] = sess
}

// Delete removes host's session and reports whether there was one.
func (s *Sessions) Delete(host string) bool {
	host = NormalizeHost(host)
	_, ok := s.Sessions[host]
	delete(s.Sessions, host)
	return ok
}

// Hosts returns the hosts with a stored session, sorted.
func (s *Sessions) Hosts() []string {
	out := make([]string, 0, len(s.Sessions))
	for h := range s.Sessions {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// ResolveToken returns the bearer token for host: the
// MOCKLY_REGISTRY_TOKEN_<HOST> env var first (so CI never touches disk), then
// the stored session — its static token, or its credential helper's output.
// "" means anonymous.
//
// Only a credential the user asked for can fail a request: a session store
// that can't be located (no HOME) is no session, and one that can't be read
// is treated as empty after a one-time warning naming the file. A public
// registry therefore keeps working whatever state the store is in, and an
// env-var token needs no HOME at all.
func ResolveToken(ctx context.Context, host string) (string, error) {
	if tok := TokenFromEnv(host); tok != "" {
		return tok, nil
	}
	path, err := SessionsPath()
	if err != nil {
		return "", nil //nolint:nilerr // nowhere to keep a session means there is none
	}
	s, err := loadSessionsFrom(path)
	if err != nil {
		warnSessionsOnce(fmt.Sprintf("ignoring the registry session store: %v (fix or remove it, or run `mockly auth login <host>` to replace it)", err))
		return "", nil
	}
	sess := s.Get(host)
	switch {
	case sess == nil:
		return "", nil
	case sess.CredentialHelper != "":
		return RunCredentialHelper(ctx, sess.CredentialHelper, host)
	default:
		return sess.Token, nil
	}
}

// RunCredentialHelper asks an external program for host's token. The host is
// written to its stdin and it is run with the single argument "get" — the
// Docker credential-helper protocol, so existing docker-credential-* helpers
// work. Its stdout is either Docker's JSON ({"Secret": "..."}) or the bare
// token. The helper is killed when ctx ends, or after 30s.
func RunCredentialHelper(ctx context.Context, helper, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, credentialHelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, "get") //nolint:gosec // the user registered this helper for this host
	cmd.Stdin = strings.NewReader(host + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("pack: credential helper %s for %s failed: %w: %s", helper, host, err, msg)
		}
		return "", fmt.Errorf("pack: credential helper %s for %s failed: %w", helper, host, err)
	}
	out = bytes.TrimSpace(out)
	if bytes.HasPrefix(out, []byte("{")) {
		var docker struct{ Secret string }
		if err := json.Unmarshal(out, &docker); err != nil {
			return "", fmt.Errorf("pack: credential helper %s returned invalid JSON: %w", helper, err)
		}
		out = []byte(docker.Secret)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("pack: credential helper %s returned no token for %s", helper, host)
	}
	return string(out), nil
}

// TokenEnvConflict reports an error if a set MOCKLY_REGISTRY_TOKEN_<HOST>
// variable is the env var of more than one of hosts. The variable name maps
// every non-alphanumeric character of the host to "_", so "packs.acme.com"
// and "packs-acme.com" share one; without this check a config naming the
// lookalike would be sent the real registry's token. Callers pass every host
// a command is about to talk to (the project's pack hosts and the default
// registry host) before any request is made.
func TokenEnvConflict(hosts []string) error {
	byVar := map[string][]string{}
	seen := map[string]bool{}
	for _, h := range hosts {
		h = NormalizeHost(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		byVar[TokenEnvVar(h)] = append(byVar[TokenEnvVar(h)], h)
	}
	var conflicts []string
	for name, hs := range byVar {
		if len(hs) > 1 && strings.TrimSpace(os.Getenv(name)) != "" {
			sort.Strings(hs)
			conflicts = append(conflicts, fmt.Sprintf("%s is set but stands for %s", name, strings.Join(hs, " and ")))
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	sort.Strings(conflicts)
	return fmt.Errorf("pack: refusing to send a registry token: %s — unset it and use `mockly auth login <host>` for the registry it is meant for",
		strings.Join(conflicts, "; "))
}

// DefaultHost is the registry host an unqualified reference resolves to in
// this process (DefaultRegistryHost unless MOCKLY_DEFAULT_REGISTRY_HOST is
// set).
func DefaultHost() string { return defaultHost() }
