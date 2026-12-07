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
	"time"
)

// sessionsFileEnv overrides where registry sessions are stored (tests, CI).
const sessionsFileEnv = "MOCKLY_SESSIONS_FILE"

// credentialHelperTimeout bounds one credential-helper invocation.
const credentialHelperTimeout = 30 * time.Second

// Session is one host's stored credential: a static token, or an external
// credential helper run on demand (never both). Sessions live on the
// machine, keyed by host — never in mockly.yaml or mockly.lock.
type Session struct {
	Token            string    `json:"token,omitempty"`
	CredentialHelper string    `json:"credential_helper,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// Sessions is the on-disk session store.
type Sessions struct {
	Version  int                 `json:"version"`
	Sessions map[string]*Session `json:"sessions"`
}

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

// LoadSessions reads the session store; a missing file is an empty store.
func LoadSessions() (*Sessions, error) {
	path, err := SessionsPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Sessions{Version: 1, Sessions: map[string]*Session{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var s Sessions
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("pack: parsing %s: %w", path, err)
	}
	if s.Sessions == nil {
		s.Sessions = map[string]*Session{}
	}
	return &s, nil
}

// Save writes the store with owner-only permissions (0600 file, 0700 dir),
// since it holds bearer tokens.
func (s *Sessions) Save() error {
	path, err := SessionsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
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
func ResolveToken(host string) (string, error) {
	if tok := TokenFromEnv(host); tok != "" {
		return tok, nil
	}
	s, err := LoadSessions()
	if err != nil {
		return "", err
	}
	sess := s.Sessions[host]
	switch {
	case sess == nil:
		return "", nil
	case sess.CredentialHelper != "":
		return RunCredentialHelper(sess.CredentialHelper, host)
	default:
		return sess.Token, nil
	}
}

// RunCredentialHelper asks an external program for host's token. The host is
// written to its stdin and it is run with the single argument "get" — the
// Docker credential-helper protocol, so existing docker-credential-* helpers
// work. Its stdout is either Docker's JSON ({"Secret": "..."}) or the bare
// token.
func RunCredentialHelper(helper, host string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), credentialHelperTimeout)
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
