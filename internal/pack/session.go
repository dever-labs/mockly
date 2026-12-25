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
// whatever deadline the caller's context carries). A variable so tests can
// shorten it.
var credentialHelperTimeout = 30 * time.Second

// credentialHelperWaitDelay is how long, after a helper has been killed (or
// has exited), its output is still waited for: a helper that leaves a child
// process holding its stdout would otherwise keep the wait going for as
// long as that child lives, whatever the timeout said.
const credentialHelperWaitDelay = 2 * time.Second

// maxHelperOutput caps what is read of a helper's stdout (a token, or a
// small JSON document) and stderr.
const maxHelperOutput = 64 << 10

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
// exists but isn't valid JSON.
var ErrSessionsCorrupt = errors.New("session store is unusable")

// ErrSessionsVersion is returned (wrapped) by LoadSessions when the store is
// well-formed but not in the format this build reads and writes — written by
// a newer mockly, most likely. Such a store is never modified: rewriting it
// in this build's format would drop whatever the other version keeps in it,
// for every host.
var ErrSessionsVersion = errors.New("session store has an unsupported version")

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
// it — the canonical spelling TokenEnvVar uses: lower-cased, without a
// trailing dot on the hostname, without leading zeros on the port, and with
// an IPv6 literal in its canonical text form. So "Registry.Acme.Internal.",
// "registry.acme.internal" and (with ports) "127.0.0.1:05600" and
// "127.0.0.1:5600" are each one host. A string that is not a valid registry
// host is only trimmed and lower-cased.
func NormalizeHost(host string) string {
	if c, err := canonicalHost(host); err == nil {
		return c
	}
	return strings.ToLower(strings.TrimSpace(host))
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
// file that can't be parsed returns an error wrapping ErrSessionsCorrupt, one
// whose version this build doesn't know an error wrapping
// ErrSessionsVersion; both name the file.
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
		return nil, fmt.Errorf("pack: %w: %s has version %d, this mockly reads and writes version %d — upgrade mockly, or move the file away to start a new store",
			ErrSessionsVersion, path, s.Version, SessionsVersion)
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
// can't lose each other's changes. If fn returns an error nothing is
// written.
//
// A store that exists but can't be used is handled by what is wrong with it:
//
//   - not valid JSON (ErrSessionsCorrupt): it is copied, byte for byte, to
//     "<store>.corrupt-<timestamp>" (owner-only) and then replaced, with a
//     warning naming the copy — that is how `auth login` and `auth logout`
//     recover from a damaged file without throwing away what a person might
//     still rescue from it. If the copy can't be made, nothing is changed;
//   - a version this build doesn't know (ErrSessionsVersion): refused, and
//     the store is left exactly as it is;
//   - anything else (it can't be read at all): the error, and nothing is
//     written — an unreadable store is not an empty one.
//
// The store is written through a symbolic link, not over it (a sessions.json
// that is a link into a synced or encrypted directory stays one, and it is
// the file it points to that changes), and what was written is read back:
// a store that doesn't hold the new content afterwards is an error, so a
// logout never reports a credential as removed while it is still there.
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
		backup, berr := backupSessions(path)
		if berr != nil {
			return fmt.Errorf("%w; it was left alone because it could not be copied aside first: %w", err, berr)
		}
		SessionWarning(fmt.Sprintf("%v; it was copied to %s and is being replaced", err, backup))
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

// backupSessions copies the store at path, as it is, to a new owner-only
// file next to it, and returns that file's path.
func backupSessions(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the user's own session store
	if err != nil {
		return "", err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for i := 0; ; i++ {
		backup := path + ".corrupt-" + stamp
		if i > 0 {
			backup = fmt.Sprintf("%s-%d", backup, i)
		}
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // next to the store it copies
		if errors.Is(err, os.ErrExist) && i < 100 {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()         //nolint:errcheck,gosec // already failing
			os.Remove(backup) //nolint:errcheck,gosec // incomplete
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
		return backup, nil
	}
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
	data = append(data, '\n')
	if err := WriteFileAtomicPerm(path, data, 0o600); err != nil {
		return err
	}
	// Read back through whatever path resolves to: the store must now hold
	// exactly this, and nothing of what it held before.
	if have, err := os.ReadFile(path); err != nil { //nolint:gosec // the user's own session store
		return fmt.Errorf("pack: the session store %s could not be read back after writing it: %w", path, err)
	} else if !bytes.Equal(have, data) {
		return fmt.Errorf("pack: the session store %s does not hold what was just written to it; credentials removed from it may still be there", path)
	}
	return nil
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
// token.
//
// The helper is killed when ctx ends, or after 30s, and is then not waited
// for any longer even if a process it started still holds its output open.
// It runs with this process's environment minus every
// MOCKLY_REGISTRY_TOKEN_* variable: a helper for one registry has no
// business seeing the tokens of the others. What it writes to stderr is
// quoted in a failure only as a short, single-line excerpt.
func RunCredentialHelper(ctx context.Context, helper, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, credentialHelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, "get") //nolint:gosec // the user registered this helper for this host
	cmd.WaitDelay = credentialHelperWaitDelay
	cmd.Env = helperEnv(os.Environ())
	cmd.Stdin = strings.NewReader(host + "\n")
	stdout, stderr := &cappedBuffer{max: maxHelperOutput}, &cappedBuffer{max: maxHelperOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("pack: credential helper %s for %s did not answer within %s and was stopped", helper, host, time.Since(start).Round(100*time.Millisecond))
		}
		if msg := excerpt(stderr.buf.String()); msg != "" {
			return "", fmt.Errorf("pack: credential helper %s for %s failed: %w: %s", helper, host, err, msg)
		}
		return "", fmt.Errorf("pack: credential helper %s for %s failed: %w", helper, host, err)
	}
	out := bytes.TrimSpace(stdout.buf.Bytes())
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

// helperEnv is the environment a credential helper runs with: env without
// the registry token variables.
func helperEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(strings.ToUpper(name), registryTokenEnvPrefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// cappedBuffer keeps the first max bytes written to it and discards the
// rest (without failing the writer).
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// excerpt reduces a program's stderr to something safe to put in an error
// message: one line, printable characters only, at most 200 bytes.
func excerpt(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == 0x1b {
			return ' '
		}
		return r
	}, s)), " ")
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "…"
	}
	return s
}

// DefaultHost is the registry host an unqualified reference resolves to in
// this process (DefaultRegistryHost unless MOCKLY_DEFAULT_REGISTRY_HOST is
// set).
func DefaultHost() string { return defaultHost() }
