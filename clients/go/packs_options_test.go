package mocklydriver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake mockly: with MOCKLY_DRIVER_FAKE set it
// records how it was started, writes a mockly.lock next to its config (as
// `mockly start` does when it resolves packs) and serves /api/protocols.
func TestMain(m *testing.M) {
	if os.Getenv("MOCKLY_DRIVER_FAKE") == "1" {
		runFakeMockly()
		return
	}
	os.Exit(m.Run())
}

type fakeRecord struct {
	Args       []string          `json:"args"`
	Config     string            `json:"config"`
	LockBefore *string           `json:"lock_before"`
	TokenEnv   map[string]string `json:"token_env"`
}

func runFakeMockly() {
	args := os.Args[1:]
	var configPath, apiPort string
	for i, a := range args {
		switch a {
		case "--config":
			configPath = args[i+1]
		case "--api-port":
			apiPort = args[i+1]
		}
	}
	rec := fakeRecord{Args: args, TokenEnv: map[string]string{}}
	cfg, _ := os.ReadFile(configPath)
	rec.Config = string(cfg)
	lockPath := filepath.Join(filepath.Dir(configPath), "mockly.lock")
	if lock, err := os.ReadFile(lockPath); err == nil {
		s := string(lock)
		rec.LockBefore = &s
	}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "MOCKLY_REGISTRY_TOKEN_") {
			k, v, _ := strings.Cut(kv, "=")
			rec.TokenEnv[k] = v
		}
	}
	data, _ := json.Marshal(rec)
	_ = os.WriteFile(os.Getenv("MOCKLY_DRIVER_FAKE_RECORD"), data, 0o644)
	if newLock := os.Getenv("MOCKLY_DRIVER_FAKE_WRITE_LOCK"); newLock != "" {
		_ = os.WriteFile(lockPath, []byte(newLock), 0o644)
	}
	// Each start appends its API port to MOCKLY_DRIVER_FAKE_ATTEMPTS; the
	// first MOCKLY_DRIVER_FAKE_PORT_CONFLICTS starts fail the way mockly
	// does when a port it was given is taken.
	if attempts := os.Getenv("MOCKLY_DRIVER_FAKE_ATTEMPTS"); attempts != "" {
		prev, _ := os.ReadFile(attempts)
		_ = os.WriteFile(attempts, append(prev, apiPort+"\n"...), 0o644)
		if conflicts, _ := strconv.Atoi(os.Getenv("MOCKLY_DRIVER_FAKE_PORT_CONFLICTS")); bytes.Count(prev, []byte("\n")) < conflicts {
			fmt.Fprintf(os.Stderr, "Error: http mock server listen :%[1]s (listener default): listen tcp :%[1]s: bind: address already in use\n", apiPort)
			os.Exit(1)
		}
	}
	if os.Getenv("MOCKLY_DRIVER_FAKE_HANG") == "1" {
		time.Sleep(time.Minute) // never ready: exercises the startup timeout
	}
	http.HandleFunc("/api/protocols", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("[]"))
	})
	_ = http.ListenAndServe("127.0.0.1:"+apiPort, nil) //nolint:gosec
	os.Exit(1)
}

// startFake starts the driver against the fake mockly and returns what the
// fake recorded.
func startFake(t *testing.T, opts Options, writeLock string) (*Server, fakeRecord) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	recPath := filepath.Join(t.TempDir(), "record.json")
	t.Setenv("MOCKLY_BINARY_PATH", exe)
	t.Setenv("MOCKLY_DRIVER_FAKE", "1")
	t.Setenv("MOCKLY_DRIVER_FAKE_RECORD", recPath)
	t.Setenv("MOCKLY_DRIVER_FAKE_WRITE_LOCK", writeLock)
	s, err := Create(opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	data, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("fake mockly left no record: %v", err)
	}
	var rec fakeRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	return s, rec
}

func TestPacksAreWrittenToTheConfig(t *testing.T) {
	_, rec := startFake(t, Options{Packs: []string{"localhost:5000/acme/pay:^1.0.0", "team/o'neil"}}, "")
	for _, want := range []string{"packs:\n", "  - ref: 'localhost:5000/acme/pay:^1.0.0'\n", "  - ref: 'team/o''neil'\n"} {
		if !strings.Contains(rec.Config, want) {
			t.Errorf("config missing %q:\n%s", want, rec.Config)
		}
	}
	for _, a := range rec.Args {
		if a == "--frozen-lockfile" || a == "--offline" || a == "--deny-yanked" {
			t.Errorf("unexpected flag %s in %v", a, rec.Args)
		}
	}
}

func TestNoPacksNoPacksBlock(t *testing.T) {
	_, rec := startFake(t, Options{}, "")
	if strings.Contains(rec.Config, "packs:") {
		t.Errorf("config has a packs: block:\n%s", rec.Config)
	}
}

func TestFrozenLockfileAndOfflineFlags(t *testing.T) {
	_, rec := startFake(t, Options{Packs: []string{"a/b:1.0.0"}, FrozenLockfile: true, Offline: true}, "")
	got := strings.Join(rec.Args, " ")
	if !strings.Contains(got, "--frozen-lockfile") || !strings.Contains(got, "--offline") || strings.Contains(got, "--deny-yanked") {
		t.Errorf("args = %v, want --frozen-lockfile and --offline only", rec.Args)
	}
}

func TestDenyYankedFlag(t *testing.T) {
	_, rec := startFake(t, Options{Packs: []string{"a/b:1.0.0"}, DenyYanked: true}, "")
	if !strings.Contains(strings.Join(rec.Args, " "), "--deny-yanked") {
		t.Errorf("args = %v, want --deny-yanked", rec.Args)
	}
}

func TestDenyYankedWithOfflineIsRejectedBeforeStarting(t *testing.T) {
	t.Setenv("MOCKLY_BINARY_PATH", "/nonexistent/mockly")
	opts := Options{Packs: []string{"a/b:1.0.0"}, Offline: true, DenyYanked: true}
	if _, err := Create(opts); err == nil || !strings.Contains(err.Error(), "can't be combined with Offline") {
		t.Errorf("Create error = %v", err)
	}
	if _, err := Ensure(opts, InstallOptions{}); err == nil || !strings.Contains(err.Error(), "can't be combined with Offline") {
		t.Errorf("Ensure error = %v", err)
	}
}

func TestStartupTimeoutIsConfigurable(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOCKLY_BINARY_PATH", exe)
	t.Setenv("MOCKLY_DRIVER_FAKE", "1")
	t.Setenv("MOCKLY_DRIVER_FAKE_RECORD", filepath.Join(t.TempDir(), "record.json"))
	t.Setenv("MOCKLY_DRIVER_FAKE_HANG", "1")
	start := time.Now()
	_, err = Create(Options{StartupTimeout: 300 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "after 300ms") {
		t.Errorf("Create error = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Create took %s", d)
	}
}

func TestOptionsPrintWithoutTokens(t *testing.T) {
	opts := Options{Packs: []string{"a/b:1.0.0"}, RegistryTokens: map[string]string{"localhost:5055": "s3cr3t", "b.example": "t0k"}}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		got := fmt.Sprintf(verb, opts) + fmt.Sprintf(verb, opts.RegistryTokens) + fmt.Sprintf(verb, &opts)
		if strings.Contains(got, "s3cr3t") || strings.Contains(got, "t0k") || !strings.Contains(got, "localhost:5055") {
			t.Errorf("%s printed %s", verb, got)
		}
	}
	if got := fmt.Sprint(opts.RegistryTokens); got != "map[b.example:REDACTED localhost:5055:REDACTED]" {
		t.Errorf("Sprint = %s", got)
	}
	var plain map[string]string = opts.RegistryTokens // still a plain map
	if plain["localhost:5055"] != "s3cr3t" {
		t.Error("token lost")
	}
}

func TestOptionsJSONAndSlogWithoutTokens(t *testing.T) {
	opts := Options{Packs: []string{"a/b:1.0.0"}, RegistryTokens: map[string]string{"localhost:5055": "s3cr3t"}}
	data, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "s3cr3t") || !strings.Contains(string(data), `"localhost:5055":"REDACTED"`) {
		t.Errorf("json.Marshal = %s", data)
	}
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	logger.Info("starting", "opts", opts, "tokens", opts.RegistryTokens)
	if strings.Contains(buf.String(), "s3cr3t") || !strings.Contains(buf.String(), "localhost:5055") {
		t.Errorf("slog = %s", buf.String())
	}
	buf.Reset()
	slog.New(slog.NewTextHandler(&buf, nil)).Info("starting", "tokens", opts.RegistryTokens)
	if strings.Contains(buf.String(), "s3cr3t") || !strings.Contains(buf.String(), "tokens.localhost:5055=REDACTED") {
		t.Errorf("slog text = %s", buf.String())
	}
}

func TestRegistryTokenEnvVarsRejectsTheSameRegistryTwice(t *testing.T) {
	_, err := RegistryTokenEnvVars(map[string]string{"localhost:5000": "a", "LocalHost:05000": "s3cr3t"})
	if err == nil || !strings.Contains(err.Error(), "same registry") || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("err = %v", err)
	}
	env, err := RegistryTokenEnvVars(map[string]string{"localhost:5000": "a"})
	if err != nil || env["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000"] != "a" {
		t.Errorf("env = %v, %v", env, err)
	}
}

func TestNegativeStartupTimeoutIsRejected(t *testing.T) {
	t.Setenv("MOCKLY_BINARY_PATH", "/nonexistent/mockly")
	if _, err := Create(Options{StartupTimeout: -time.Second}); err == nil || !strings.Contains(err.Error(), "must not be negative") {
		t.Errorf("Create error = %v", err)
	}
}

func TestMissingLockFileFailsFastWithoutUpdateLock(t *testing.T) {
	t.Setenv("MOCKLY_BINARY_PATH", "/nonexistent/mockly")
	lock := filepath.Join(t.TempDir(), "missing.lock")
	want := "lockFile " + lock + " does not exist"
	if _, err := Create(Options{Packs: []string{"a/b:1.0.0"}, LockFile: lock}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Create error = %v", err)
	}
	if _, err := Ensure(Options{LockFile: lock}, InstallOptions{}); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Ensure error = %v", err)
	}
}

func TestUpdateLockWithoutLockFileIsRejected(t *testing.T) {
	t.Setenv("MOCKLY_BINARY_PATH", "/nonexistent/mockly")
	if _, err := Create(Options{UpdateLock: true}); err == nil || !strings.Contains(err.Error(), "UpdateLock needs a LockFile") {
		t.Errorf("Create error = %v", err)
	}
}

func TestLockFileIsCopiedInAndNotWrittenBackByDefault(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "mockly.lock")
	if err := os.WriteFile(lock, []byte("version: 1\nend: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rec := startFake(t, Options{Packs: []string{"a/b:1.0.0"}, LockFile: lock}, "version: 1\nchanged\nend: true\n")
	if rec.LockBefore == nil || *rec.LockBefore != "version: 1\nend: true\n" {
		t.Errorf("mockly saw lock %v, want the project's", rec.LockBefore)
	}
	got, _ := os.ReadFile(lock)
	if string(got) != "version: 1\nend: true\n" {
		t.Errorf("lock rewritten without UpdateLock: %q", got)
	}
}

func TestUpdateLockWritesTheNewLockBack(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "mockly.lock") // does not exist yet
	_, rec := startFake(t, Options{Packs: []string{"a/b:1.0.0"}, LockFile: lock, UpdateLock: true}, "version: 1\nnew\nend: true\n")
	if rec.LockBefore != nil {
		t.Errorf("mockly saw a lock %q, want none", *rec.LockBefore)
	}
	got, err := os.ReadFile(lock)
	if err != nil || string(got) != "version: 1\nnew\nend: true\n" {
		t.Errorf("lock = %q, %v; want the one mockly wrote", got, err)
	}
}

func TestConfigDirIsFreshAndRemoved(t *testing.T) {
	_, rec := startFake(t, Options{}, "")
	cfg := rec.Args[2]
	if filepath.Base(cfg) != "mockly.yaml" || filepath.Dir(cfg) == os.TempDir() {
		t.Errorf("config %q is not in a directory of its own", cfg)
	}
	if _, err := os.Stat(filepath.Dir(cfg)); !os.IsNotExist(err) {
		t.Errorf("config dir %q left behind (err %v)", filepath.Dir(cfg), err)
	}
}

func TestRegistryTokensReachTheProcessOnly(t *testing.T) {
	s, rec := startFake(t, Options{RegistryTokens: map[string]string{
		"localhost:5055":        "tok-a",
		"mockly-packs.dever.dk": "tok-b",
	}}, "")
	want := map[string]string{
		"MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055":       "tok-a",
		"MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK": "tok-b",
	}
	for k, v := range want {
		if rec.TokenEnv[k] != v {
			t.Errorf("%s = %q, want %q", k, rec.TokenEnv[k], v)
		}
		if os.Getenv(k) != "" {
			t.Errorf("%s leaked into the test process", k)
		}
	}
	if strings.Contains(strings.Join(rec.Args, " ")+rec.Config+s.stderr.String(), "tok-") {
		t.Error("a token appears in the args, config or captured output")
	}
}

func TestInvalidRegistryHostNamesHostNotToken(t *testing.T) {
	_, err := Create(Options{RegistryTokens: map[string]string{"bad host": "s3cr3t"}})
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "bad host") {
		t.Errorf("error = %v", err)
	}
}

func TestRegistryTokenEnvVar(t *testing.T) {
	cases := map[string]string{
		"mockly-packs.dever.dk":              "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK",
		"mockly-registry.acme.internal:5000": "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000",
		"localhost:5055":                     "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055",
		"LocalHost.:05055":                   "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055",
		"packs-acme.com":                     "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM",
		"127.0.0.1:5000":                     "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000",
		"[::1]:5000":                         "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000",
	}
	for host, want := range cases {
		got, err := RegistryTokenEnvVar(host)
		if err != nil || got != want {
			t.Errorf("RegistryTokenEnvVar(%q) = %q, %v; want %q", host, got, err, want)
		}
	}
	for _, bad := range []string{"", "bad host", "-x.com", "x.com:", "x.com:0", "x.com:70000", "[::1", "[1.2.3.4]", "a_b.com"} {
		if got, err := RegistryTokenEnvVar(bad); err == nil {
			t.Errorf("RegistryTokenEnvVar(%q) = %q, want an error", bad, got)
		}
	}
}
