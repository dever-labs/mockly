package testcontainersmockly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	mocklydriver "github.com/dever-labs/mockly/clients/go"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	DefaultImage        = "ghcr.io/dever-labs/mockly:latest"
	HTTPPort            = "8090/tcp"
	APIPort             = "9091/tcp"
	ContainerConfigPath = "/config/mockly.yaml"
	// ContainerLockPath is where [WithLockFile] puts the project's mockly.lock.
	ContainerLockPath = "/config/mockly.lock"
	// ContainerCacheDir is where [WithCacheDir] mounts the pack cache.
	ContainerCacheDir = "/cache"
	defaultConfig     = `mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8090
`
)

// MocklyContainer wraps a running testcontainers container.
type MocklyContainer struct {
	testcontainers.Container
}

// Option is a functional option for configuring the container request.
type Option func(*testcontainers.GenericContainerRequest)

// WithImage overrides the default Docker image.
func WithImage(image string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		req.Image = image
	}
}

// WithInlineConfig copies the given YAML config into /config/mockly.yaml in the container.
// Packs added with [WithPacks] are appended to it, whichever option comes first.
func WithInlineConfig(yaml string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		src := configSourceOf(req)
		src.yaml = yaml
	}
}

// WithPacks declares mock packs ("[host/]namespace/name[:tag]", the ref of
// a mockly.yaml packs: entry), appended to the config as a top-level
// packs: block. [Run] fails when a config given to [WithInlineConfig] has
// a packs: block of its own: list every pack in one place. A pack's own
// servers listen on the ports the pack declares (plus its port offset, see
// [WithPackEntries]); expose those with [WithExposedPorts] if the test needs
// them.
func WithPacks(refs ...string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		src := configSourceOf(req)
		for _, ref := range refs {
			entry := mocklydriver.PackEntry{Ref: ref}
			if err := entry.Validate(); err != nil {
				src.fail(err)
			}
			src.packs = append(src.packs, entry)
		}
	}
}

// WithPackEntries declares mock packs with remaps or capabilities — a port
// offset, a path prefix, allow — appended to the packs: block like
// [WithPacks]. [Run] fails on an entry mockly would refuse
// ([mocklydriver.PackEntry.Validate]). A pack whose HTTP server listens on
// 8080 and gets PortOffset 100 serves on 8180 in the container:
//
//	testcontainersmockly.Run(ctx,
//		testcontainersmockly.WithPackEntries(mocklydriver.PackEntry{
//			Ref: "registry.example.com/acme/hooks:1.0.0", PortOffset: 100,
//			Allow: []string{mocklydriver.AllowWebhooks},
//		}),
//		testcontainersmockly.WithExposedPorts("8180/tcp"))
func WithPackEntries(entries ...mocklydriver.PackEntry) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		src := configSourceOf(req)
		for _, e := range entries {
			if err := e.Validate(); err != nil {
				src.fail(err)
			}
		}
		src.packs = append(src.packs, entries...)
	}
}

// PackID returns the "host/namespace/name" id of a pack reference, for
// [InPack]. A reference without a host resolves against
// [mocklydriver.DefaultRegistryHost]: the container does not see this
// process's MOCKLY_DEFAULT_REGISTRY_HOST. If you set that variable in the
// container, use [mocklydriver.PackIDWithDefaultHost], or write the host in
// the reference.
func PackID(ref string) (string, error) {
	return mocklydriver.PackIDWithDefaultHost(ref, mocklydriver.DefaultRegistryHost)
}

// WithLockFile copies the project's mockly.lock (a host path) next to the
// config in the container, so the versions it pins are used. [Run] fails
// when the file does not exist.
func WithLockFile(hostPath string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		if _, err := os.Stat(hostPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				err = fmt.Errorf("lockFile %s does not exist", hostPath)
			}
			configSourceOf(req).fail(err)
			return
		}
		req.Files = append(withoutFile(req.Files, ContainerLockPath), testcontainers.ContainerFile{
			HostFilePath:      hostPath,
			ContainerFilePath: ContainerLockPath,
			FileMode:          0o644,
		})
	}
}

// WithFrozenLockfile passes --frozen-lockfile to `mockly start`.
func WithFrozenLockfile() Option {
	return func(req *testcontainers.GenericContainerRequest) {
		req.Cmd = appendFlag(req.Cmd, "--frozen-lockfile")
	}
}

// WithOffline passes --offline to `mockly start`: packs come from the lock
// and the pack cache only (see [WithCacheDir]).
func WithOffline() Option {
	return func(req *testcontainers.GenericContainerRequest) {
		req.Cmd = appendFlag(req.Cmd, "--offline")
	}
}

// WithDenyYanked passes --deny-yanked to `mockly start`: fail instead of
// warning when a pack version in use was yanked (needs the network, so [Run]
// fails when it is combined with [WithOffline]).
func WithDenyYanked() Option {
	return func(req *testcontainers.GenericContainerRequest) {
		req.Cmd = appendFlag(req.Cmd, "--deny-yanked")
	}
}

// WithRegistryTokens sets a bearer token per registry host ("host[:port]")
// as the MOCKLY_REGISTRY_TOKEN_<HOST> variable in the container's
// environment (see [mocklydriver.RegistryTokenEnvVar]). An invalid host,
// or two hosts that are the same registry (in one call or across calls),
// makes [Run] fail, naming the hosts.
func WithRegistryTokens(tokens map[string]string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		src := configSourceOf(req)
		env, err := mocklydriver.RegistryTokenEnvVars(tokens)
		if err != nil {
			src.fail(err)
			return
		}
		if src.tokenHosts == nil {
			src.tokenHosts = map[string]string{}
		}
		for host := range tokens {
			name, _ := mocklydriver.RegistryTokenEnvVar(host) // valid: checked above
			if other, dup := src.tokenHosts[name]; dup && other != host {
				src.fail(fmt.Errorf("registry hosts %q and %q are the same registry", other, host))
				return
			}
			src.tokenHosts[name] = host
		}
		if req.Env == nil {
			req.Env = map[string]string{}
		}
		for name, token := range env {
			req.Env[name] = token
		}
	}
}

// WithCacheDir bind-mounts a host directory as the pack cache
// (MOCKLY_CACHE_DIR=/cache in the container), so packs are not downloaded
// again on every run and [WithOffline] can find them. The container runs
// as UID 65532: the directory must be writable by it for downloads and for
// --frozen-lockfile (a fully cached, read-only directory works for a plain
// offline start). A relative hostDir is resolved against the working
// directory (Docker would otherwise take it for a named volume).
func WithCacheDir(hostDir string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		abs, err := filepath.Abs(hostDir)
		if err != nil {
			configSourceOf(req).fail(fmt.Errorf("cache dir: %w", err))
			return
		}
		hostDir = abs
		if req.Env == nil {
			req.Env = map[string]string{}
		}
		req.Env["MOCKLY_CACHE_DIR"] = ContainerCacheDir
		prev := req.HostConfigModifier
		req.HostConfigModifier = func(hc *container.HostConfig) {
			if prev != nil {
				prev(hc)
			}
			hc.Binds = append(hc.Binds, hostDir+":"+ContainerCacheDir)
		}
	}
}

// WithExposedPorts exposes more container ports (e.g. "8080/tcp"), such as
// those a pack's own servers listen on — the port the pack declares plus
// the entry's PortOffset; read them with MappedPort.
func WithExposedPorts(ports ...string) Option {
	return func(req *testcontainers.GenericContainerRequest) {
		req.ExposedPorts = append(req.ExposedPorts, ports...)
	}
}

func appendFlag(cmd []string, flag string) []string {
	for _, a := range cmd {
		if a == flag {
			return cmd
		}
	}
	return append(cmd, flag)
}

func withoutFile(files []testcontainers.ContainerFile, path string) []testcontainers.ContainerFile {
	out := files[:0:0]
	for _, f := range files {
		if f.ContainerFilePath != path {
			out = append(out, f)
		}
	}
	return out
}

// configSource renders /config/mockly.yaml when testcontainers reads it, so
// WithInlineConfig and WithPacks combine in any order.
type configSource struct {
	yaml  string
	packs []mocklydriver.PackEntry
	err   error
	// tokenHosts maps a token's env var to the host [WithRegistryTokens] got it for.
	tokenHosts map[string]string
	r          *strings.Reader
}

// fail records the first option error, which [Run] returns.
func (c *configSource) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

// topLevelPacks matches a top-level packs: key.
var topLevelPacks = regexp.MustCompile(`(?m)^packs[ \t]*:`)

func (c *configSource) render() string {
	if len(c.packs) == 0 {
		return c.yaml
	}
	var sb strings.Builder
	sb.WriteString(c.yaml)
	if c.yaml != "" && !strings.HasSuffix(c.yaml, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString("packs:\n")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	for _, p := range c.packs {
		sb.WriteString("  - ref: " + quote(p.Ref) + "\n")
		if p.PathPrefix != "" {
			sb.WriteString("    path_prefix: " + quote(p.PathPrefix) + "\n")
		}
		if p.PortOffset != 0 {
			sb.WriteString(fmt.Sprintf("    port_offset: %d\n", p.PortOffset))
		}
		if len(p.Allow) > 0 {
			quoted := make([]string, len(p.Allow))
			for i, a := range p.Allow {
				quoted[i] = quote(a)
			}
			sb.WriteString("    allow: [" + strings.Join(quoted, ", ") + "]\n")
		}
	}
	return sb.String()
}

func (c *configSource) Read(p []byte) (int, error) {
	if c.r == nil {
		c.r = strings.NewReader(c.render())
	}
	return c.r.Read(p)
}

// configSourceOf returns the request's config file source, installing one
// (holding the default config) if the file is missing or not one.
func configSourceOf(req *testcontainers.GenericContainerRequest) *configSource {
	for i, f := range req.Files {
		if f.ContainerFilePath != ContainerConfigPath {
			continue
		}
		if src, ok := f.Reader.(*configSource); ok {
			return src
		}
		src := &configSource{yaml: defaultConfig}
		if f.Reader != nil {
			if data, err := io.ReadAll(f.Reader); err == nil {
				src.yaml = string(data)
			}
		}
		req.Files[i].Reader = src
		return src
	}
	src := &configSource{yaml: defaultConfig}
	req.Files = append(req.Files, testcontainers.ContainerFile{Reader: src, ContainerFilePath: ContainerConfigPath, FileMode: 0o644})
	return src
}

// checkRequest reports an option error, or flags mockly refuses together.
func checkRequest(req *testcontainers.GenericContainerRequest) error {
	src := configSourceOf(req)
	if src.err != nil {
		return src.err
	}
	if len(src.packs) > 0 && topLevelPacks.MatchString(src.yaml) {
		return errors.New("the inline config already has a top-level packs: block; list every pack there or with WithPacks, not both")
	}
	if slices.Contains(req.Cmd, "--offline") && slices.Contains(req.Cmd, "--deny-yanked") {
		return errors.New("WithDenyYanked can't be combined with WithOffline: --deny-yanked reads each pack's yank state from the registry")
	}
	return nil
}

// Run starts a Mockly container and returns a MocklyContainer.
func Run(ctx context.Context, opts ...Option) (*MocklyContainer, error) {
	req := defaultContainerRequest()

	for _, opt := range opts {
		opt(&req)
	}
	if err := checkRequest(&req); err != nil {
		return nil, err
	}

	container, err := testcontainers.GenericContainer(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("starting mockly container: %w", err)
	}

	return &MocklyContainer{Container: container}, nil
}

func defaultContainerRequest() testcontainers.GenericContainerRequest {
	return testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        DefaultImage,
			ExposedPorts: []string{HTTPPort, APIPort},
			Cmd:          []string{"start", "-c", ContainerConfigPath},
			Files:        []testcontainers.ContainerFile{containerConfigFile(defaultConfig)},
			WaitingFor: wait.ForHTTP("/api/protocols").
				WithPort(APIPort).
				WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	}
}

func containerConfigFile(yaml string) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{
		Reader:            &configSource{yaml: yaml},
		ContainerFilePath: ContainerConfigPath,
		FileMode:          0o644,
	}
}

// HTTPBase returns the base URL for the HTTP mock server.
func (c *MocklyContainer) HTTPBase(ctx context.Context) (string, error) {
	host, err := c.Host(ctx)
	if err != nil {
		return "", fmt.Errorf("getting mockly host: %w", err)
	}

	port, err := c.MappedPort(ctx, HTTPPort)
	if err != nil {
		return "", fmt.Errorf("getting mapped HTTP port: %w", err)
	}

	return fmt.Sprintf("http://%s:%s", host, port.Port()), nil
}

// APIBase returns the base URL for the management API.
func (c *MocklyContainer) APIBase(ctx context.Context) (string, error) {
	host, err := c.Host(ctx)
	if err != nil {
		return "", fmt.Errorf("getting mockly host: %w", err)
	}

	port, err := c.MappedPort(ctx, APIPort)
	if err != nil {
		return "", fmt.Errorf("getting mapped API port: %w", err)
	}

	return fmt.Sprintf("http://%s:%s", host, port.Port()), nil
}

// AddMock registers a new mock with Mockly.
func (c *MocklyContainer) AddMock(ctx context.Context, mock mocklydriver.Mock) error {
	return c.expectStatus(ctx, http.MethodPost, "/api/mocks/http", mock, http.StatusCreated, "AddMock")
}

// ListMocks returns all configured HTTP mocks.
func (c *MocklyContainer) ListMocks(ctx context.Context) ([]mocklydriver.Mock, error) {
	resp, err := c.get(ctx, "/api/mocks/http")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListMocks: unexpected status %d: %s", resp.StatusCode, body)
	}

	mocks, err := decodeResponse[[]mocklydriver.Mock](resp, "ListMocks")
	if err != nil {
		return nil, err
	}

	return mocks, nil
}

// UpdateMock replaces an existing mock and returns the updated value.
func (c *MocklyContainer) UpdateMock(ctx context.Context, id string, mock mocklydriver.Mock) (*mocklydriver.Mock, error) {
	resp, err := c.put(ctx, "/api/mocks/http/"+url.PathEscape(id), mock)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("UpdateMock: unexpected status %d: %s", resp.StatusCode, body)
	}

	updated, err := decodeResponse[mocklydriver.Mock](resp, "UpdateMock")
	if err != nil {
		return nil, err
	}

	return &updated, nil
}

// PatchMock applies a partial response update and returns the updated mock.
func (c *MocklyContainer) PatchMock(ctx context.Context, id string, patch mocklydriver.MockResponsePatch) (*mocklydriver.Mock, error) {
	resp, err := c.patch(ctx, "/api/mocks/http/"+url.PathEscape(id), patch)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("PatchMock: unexpected status %d: %s", resp.StatusCode, body)
	}

	updated, err := decodeResponse[mocklydriver.Mock](resp, "PatchMock")
	if err != nil {
		return nil, err
	}

	return &updated, nil
}

// DeleteMock removes a mock by ID.
func (c *MocklyContainer) DeleteMock(ctx context.Context, id string) error {
	return c.expectStatus(ctx, http.MethodDelete, "/api/mocks/http/"+url.PathEscape(id), nil, http.StatusOK, "DeleteMock")
}

// GetState returns the full server state map: the local config's, or with
// [InPack] that pack's own state namespace.
func (c *MocklyContainer) GetState(ctx context.Context, opts ...mocklydriver.CallOption) (map[string]string, error) {
	resp, err := c.get(ctx, withQuery("/api/state", callQuery(opts)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetState: unexpected status %d: %s", resp.StatusCode, body)
	}

	state, err := decodeResponse[map[string]string](resp, "GetState")
	if err != nil {
		return nil, err
	}

	return state, nil
}

// SetState updates server state and returns the resulting map: the local
// config's state, or with [InPack] that pack's own state namespace.
func (c *MocklyContainer) SetState(ctx context.Context, state map[string]string, opts ...mocklydriver.CallOption) (map[string]string, error) {
	resp, err := c.doRequest(ctx, http.MethodPost, withQuery("/api/state", callQuery(opts)), state)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("SetState: unexpected status %d: %s", resp.StatusCode, body)
	}

	updated, err := decodeResponse[map[string]string](resp, "SetState")
	if err != nil {
		return nil, err
	}

	return updated, nil
}

// DeleteState removes a single state key: from the local config's state, or
// with [InPack] from that pack's own state namespace.
func (c *MocklyContainer) DeleteState(ctx context.Context, key string, opts ...mocklydriver.CallOption) error {
	return c.expectStatus(ctx, http.MethodDelete, withQuery("/api/state/"+url.PathEscape(key), callQuery(opts)), nil, http.StatusOK, "DeleteState")
}

// Reset removes all dynamic mocks, deactivates scenarios, and clears faults.
func (c *MocklyContainer) Reset(ctx context.Context) error {
	return c.expectStatus(ctx, http.MethodPost, "/api/reset", nil, http.StatusOK, "Reset")
}

// ActivateScenario activates the scenario with the given ID: the local one,
// or with [InPack] that pack's.
func (c *MocklyContainer) ActivateScenario(ctx context.Context, id string, opts ...mocklydriver.CallOption) error {
	return c.expectStatus(ctx, http.MethodPost, withQuery("/api/scenarios/"+url.PathEscape(id)+"/activate", callQuery(opts)), nil, http.StatusOK, "ActivateScenario")
}

// DeactivateScenario deactivates the scenario with the given ID: the local
// one, or with [InPack] that pack's.
func (c *MocklyContainer) DeactivateScenario(ctx context.Context, id string, opts ...mocklydriver.CallOption) error {
	return c.expectStatus(ctx, http.MethodPost, withQuery("/api/scenarios/"+url.PathEscape(id)+"/deactivate", callQuery(opts)), nil, http.StatusOK, "DeactivateScenario")
}

// ListScenarios returns all configured scenarios.
func (c *MocklyContainer) ListScenarios(ctx context.Context) ([]mocklydriver.Scenario, error) {
	resp, err := c.get(ctx, "/api/scenarios")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListScenarios: unexpected status %d: %s", resp.StatusCode, body)
	}

	scenarios, err := decodeResponse[[]mocklydriver.Scenario](resp, "ListScenarios")
	if err != nil {
		return nil, err
	}

	return scenarios, nil
}

// CreateScenario registers a scenario and returns the created value.
func (c *MocklyContainer) CreateScenario(ctx context.Context, scenario mocklydriver.Scenario) (*mocklydriver.Scenario, error) {
	resp, err := c.doRequest(ctx, http.MethodPost, "/api/scenarios", scenario)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("CreateScenario: unexpected status %d: %s", resp.StatusCode, body)
	}

	created, err := decodeResponse[mocklydriver.Scenario](resp, "CreateScenario")
	if err != nil {
		return nil, err
	}

	return &created, nil
}

// GetScenario returns a scenario by ID: the local one, or with [InPack]
// that pack's (read-only) scenario.
func (c *MocklyContainer) GetScenario(ctx context.Context, id string, opts ...mocklydriver.CallOption) (*mocklydriver.Scenario, error) {
	resp, err := c.get(ctx, withQuery("/api/scenarios/"+url.PathEscape(id), callQuery(opts)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetScenario: unexpected status %d: %s", resp.StatusCode, body)
	}

	scenario, err := decodeResponse[mocklydriver.Scenario](resp, "GetScenario")
	if err != nil {
		return nil, err
	}

	return &scenario, nil
}

// UpdateScenario replaces a scenario and returns the updated value.
func (c *MocklyContainer) UpdateScenario(ctx context.Context, id string, scenario mocklydriver.Scenario) (*mocklydriver.Scenario, error) {
	resp, err := c.put(ctx, "/api/scenarios/"+url.PathEscape(id), scenario)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("UpdateScenario: unexpected status %d: %s", resp.StatusCode, body)
	}

	updated, err := decodeResponse[mocklydriver.Scenario](resp, "UpdateScenario")
	if err != nil {
		return nil, err
	}

	return &updated, nil
}

// DeleteScenario removes a scenario by ID.
func (c *MocklyContainer) DeleteScenario(ctx context.Context, id string) error {
	return c.expectStatus(ctx, http.MethodDelete, "/api/scenarios/"+url.PathEscape(id), nil, http.StatusOK, "DeleteScenario")
}

// ListActiveScenarios returns active scenario IDs together with their full definitions.
func (c *MocklyContainer) ListActiveScenarios(ctx context.Context) (*mocklydriver.ActiveScenariosResponse, error) {
	resp, err := c.get(ctx, "/api/scenarios/active")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ListActiveScenarios: unexpected status %d: %s", resp.StatusCode, body)
	}

	active, err := decodeResponse[mocklydriver.ActiveScenariosResponse](resp, "ListActiveScenarios")
	if err != nil {
		return nil, err
	}

	return &active, nil
}

// SetFault configures a direct HTTP fault.
func (c *MocklyContainer) SetFault(ctx context.Context, cfg mocklydriver.FaultConfig) error {
	payload := map[string]any{}
	if cfg.Delay != "" {
		payload["delay"] = cfg.Delay
	}
	if cfg.Status != nil {
		payload["status"] = *cfg.Status
	}
	if cfg.ErrorRate != 0 {
		payload["error_rate"] = cfg.ErrorRate
	}

	return c.expectStatus(ctx, http.MethodPost, "/api/fault/http", payload, http.StatusOK, "SetFault")
}

// ClearFault removes all direct fault configuration.
func (c *MocklyContainer) ClearFault(ctx context.Context) error {
	return c.expectStatus(ctx, http.MethodDelete, "/api/fault", nil, http.StatusOK, "ClearFault", http.StatusNoContent)
}

// GetLogs fetches recent log entries from the management API, optionally
// filtered by matched mock ID. With [InPack], matchedID names that pack's
// mock instead of the local one.
func (c *MocklyContainer) GetLogs(ctx context.Context, matchedID string, opts ...mocklydriver.CallOption) ([]mocklydriver.CallEntry, error) {
	q := callQuery(opts)
	if matchedID != "" {
		q.Set("matched_id", matchedID)
	}
	path := withQuery("/api/logs", q)

	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetLogs: unexpected status %d: %s", resp.StatusCode, body)
	}

	logs, err := decodeResponse[[]mocklydriver.CallEntry](resp, "GetLogs")
	if err != nil {
		return nil, err
	}

	return logs, nil
}

// ClearLogs clears all stored log entries.
func (c *MocklyContainer) ClearLogs(ctx context.Context) error {
	return c.expectStatus(ctx, http.MethodDelete, "/api/logs", nil, http.StatusOK, "ClearLogs")
}

// GetLogsCount returns the number of recorded logs, optionally filtered by
// matched mock ID. With [InPack], matchedID names that pack's mock.
func (c *MocklyContainer) GetLogsCount(ctx context.Context, matchedID string, opts ...mocklydriver.CallOption) (int, error) {
	q := callQuery(opts)
	if matchedID != "" {
		q.Set("matched_id", matchedID)
	}
	path := withQuery("/api/logs/count", q)

	resp, err := c.get(ctx, path)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("GetLogsCount: unexpected status %d: %s", resp.StatusCode, body)
	}

	count, err := decodeResponse[struct {
		Count int `json:"count"`
	}](resp, "GetLogsCount")
	if err != nil {
		return 0, err
	}

	return count.Count, nil
}

// GetCalls returns recorded calls for the given mock ID: the local mock's,
// or with [InPack] that pack's.
func (c *MocklyContainer) GetCalls(ctx context.Context, mockID string, opts ...mocklydriver.CallOption) (*mocklydriver.CallSummary, error) {
	resp, err := c.get(ctx, withQuery("/api/calls/http/"+url.PathEscape(mockID), callQuery(opts)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GetCalls: unexpected status %d: %s", resp.StatusCode, body)
	}

	summary, err := decodeResponse[mocklydriver.CallSummary](resp, "GetCalls")
	if err != nil {
		return nil, err
	}

	return &summary, nil
}

// ClearCalls clears recorded calls for the given mock ID: the local mock's,
// or with [InPack] that pack's.
func (c *MocklyContainer) ClearCalls(ctx context.Context, mockID string, opts ...mocklydriver.CallOption) error {
	return c.expectStatus(ctx, http.MethodDelete, withQuery("/api/calls/http/"+url.PathEscape(mockID), callQuery(opts)), nil, http.StatusOK, "ClearCalls")
}

// ClearAllCalls clears recorded calls for all mocks.
func (c *MocklyContainer) ClearAllCalls(ctx context.Context) error {
	return c.expectStatus(ctx, http.MethodDelete, "/api/calls/http", nil, http.StatusOK, "ClearAllCalls")
}

// WaitForCalls blocks until mockID has been called at least count times.
// With [InPack], mockID names that pack's mock instead of the local one.
func (c *MocklyContainer) WaitForCalls(ctx context.Context, mockID string, count int, timeout time.Duration, opts ...mocklydriver.CallOption) (*mocklydriver.CallSummary, error) {
	payload := map[string]any{
		"count":   count,
		"timeout": timeout.String(),
	}

	resp, err := c.doRequest(ctx, http.MethodPost, withQuery("/api/calls/http/"+url.PathEscape(mockID)+"/wait", callQuery(opts)), payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode == http.StatusRequestTimeout {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("WaitForCalls: timeout waiting for %d call(s) on %q: %s", count, mockID, body)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("WaitForCalls: unexpected status %d: %s", resp.StatusCode, body)
	}

	summary, err := decodeResponse[mocklydriver.CallSummary](resp, "WaitForCalls")
	if err != nil {
		return nil, err
	}

	return &summary, nil
}

func (c *MocklyContainer) expectStatus(ctx context.Context, method, path string, body any, expected int, op string, additional ...int) error {
	resp, err := c.doRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading %s response: %w", op, err)
	}

	allowed := append([]int{expected}, additional...)
	for _, status := range allowed {
		if resp.StatusCode == status {
			return nil
		}
	}

	return fmt.Errorf("%s: unexpected status %d: %s", op, resp.StatusCode, responseBody)
}

func decodeResponse[T any](resp *http.Response, op string) (T, error) {
	var decoded T
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return decoded, fmt.Errorf("%s: decoding response: %w", op, err)
	}
	return decoded, nil
}

func (c *MocklyContainer) doRequest(ctx context.Context, method, path string, body any) (*http.Response, error) {
	baseURL, err := c.APIBase(ctx)
	if err != nil {
		return nil, err
	}

	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshalling request body: %w", err)
		}
		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("creating %s request for %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("performing %s request for %s: %w", method, path, err)
	}

	return resp, nil
}

func (c *MocklyContainer) get(ctx context.Context, path string) (*http.Response, error) {
	return c.doRequest(ctx, http.MethodGet, path, nil)
}

func (c *MocklyContainer) put(ctx context.Context, path string, body any) (*http.Response, error) {
	return c.doRequest(ctx, http.MethodPut, path, body)
}

func (c *MocklyContainer) patch(ctx context.Context, path string, body any) (*http.Response, error) {
	return c.doRequest(ctx, http.MethodPatch, path, body)
}

// InPack addresses the mock with that id in a loaded mock pack instead of
// the local config's, by sending "?pack=<host/namespace/name>". It is
// [mocklydriver.InPack], for GetCalls, ClearCalls, WaitForCalls, GetLogs
// and GetLogsCount.
func InPack(pack string) mocklydriver.CallOption { return mocklydriver.InPack(pack) }

func callQuery(opts []mocklydriver.CallOption) url.Values {
	q := url.Values{}
	for _, o := range opts {
		if o != nil {
			o(q)
		}
	}
	return q
}

func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
