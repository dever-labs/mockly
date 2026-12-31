package mocklydriver

import "time"

// CallEntry is a single HTTP request recorded by Mockly.
type CallEntry struct {
	ID         string            `json:"id"`
	Timestamp  string            `json:"timestamp"`
	Protocol   string            `json:"protocol"`
	Method     string            `json:"method,omitempty"`
	Path       string            `json:"path"`
	Status     int               `json:"status,omitempty"`
	DurationMs int64             `json:"duration_ms"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	MatchedID  string            `json:"matched_id,omitempty"`
	// MatchedSource is the mock pack ("host/namespace/name") the matched
	// mock came from; empty for a local mock or an unmatched request.
	MatchedSource string            `json:"matched_source,omitempty"`
	PathParams    map[string]string `json:"path_params,omitempty"`
}

// CallSummary holds recorded calls for a specific HTTP mock.
type CallSummary struct {
	MockID string      `json:"mock_id"`
	Count  int64       `json:"count"`
	Calls  []CallEntry `json:"calls"`
}

// MockRequest describes the conditions a request must match.
type MockRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
}

// MockResponse describes the response Mockly will return.
type MockResponse struct {
	Status  int               `json:"status"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Delay   string            `json:"delay,omitempty"` // e.g. "50ms"
}

// MockResponsePatch describes a partial response update for an existing mock.
type MockResponsePatch struct {
	Status  *int              `json:"status,omitempty"`
	Body    *string           `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Delay   *string           `json:"delay,omitempty"`
}

// Mock is a request/response pair registered with Mockly.
type Mock struct {
	ID       string       `json:"id"`
	Request  MockRequest  `json:"request"`
	Response MockResponse `json:"response"`
}

// ScenarioPatch overrides a mock's behaviour when a scenario is active.
type ScenarioPatch struct {
	MockID   string            `json:"mock_id"`
	Status   *int              `json:"status,omitempty"`
	Body     *string           `json:"body,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Delay    *string           `json:"delay,omitempty"`
	Disabled *bool             `json:"disabled,omitempty"`
}

// Scenario groups patches that are applied together when activated.
type Scenario struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Patches     []ScenarioPatch `json:"patches"`
}

// ActiveScenariosResponse reports active scenario IDs and their full definitions.
type ActiveScenariosResponse struct {
	Active    []string   `json:"active"`
	Scenarios []Scenario `json:"scenarios"`
}

// FaultConfig configures global fault injection.
type FaultConfig struct {
	Enabled   bool    `json:"enabled"`
	Delay     string  `json:"delay,omitempty"`
	Status    *int    `json:"status,omitempty"`
	ErrorRate float64 `json:"error_rate,omitempty"` // 0.0–1.0
}

// Options controls MocklyServer startup.
type Options struct {
	Scenarios []Scenario

	// Packs are mock pack references ("[host/]namespace/name[:tag]", the
	// ref of a mockly.yaml packs: entry) merged into the server at startup.
	Packs []string
	// PackEntries are packs with remaps or capabilities (port offset, path
	// prefix, allow), written after Packs.
	PackEntries []PackEntry
	// LockFile is the path of the project's mockly.lock. It is copied next
	// to the generated config before start, so the versions it pins are
	// used. Create fails when the file does not exist, unless UpdateLock is
	// set (the write-back then creates it).
	LockFile string
	// UpdateLock writes the mockly.lock the server ended up with back to
	// LockFile (only if it changed), which it needs. Off by default, so a
	// test run never rewrites a committed lock behind your back.
	UpdateLock bool
	// FrozenLockfile passes --frozen-lockfile: fail unless LockFile pins
	// exactly the declared packs, and verify every pack against it.
	FrozenLockfile bool
	// Offline passes --offline: packs come from the lock and the local
	// cache only, the network is never used.
	Offline bool
	// DenyYanked passes --deny-yanked: fail instead of warning when a pack
	// version in use was yanked. It needs the network, so Create fails when
	// it is combined with Offline.
	DenyYanked bool
	// RegistryTokens maps a registry host ("host[:port]") to a bearer token.
	// Each is set as MOCKLY_REGISTRY_TOKEN_<HOST> (see RegistryTokenEnvVar)
	// in the environment of the mockly process only. Printing Options with
	// fmt, encoding/json or log/slog shows the hosts but not the tokens.
	RegistryTokens RegistryTokens
	// StartupTimeout bounds each start attempt's wait for the management
	// API to answer; zero (the zero value) means DefaultStartupTimeout, and
	// a negative value makes Create fail.
	StartupTimeout time.Duration
}

// DefaultStartupTimeout is how long a start attempt waits for the
// management API when Options.StartupTimeout is zero.
const DefaultStartupTimeout = 15 * time.Second

// InstallOptions controls binary download behaviour.
type InstallOptions struct {
	Version string // default: DefaultMocklyVersion
	BaseURL string // default: GitHub releases
	BinDir  string // default: ./bin
	Force   bool   // re-download even if binary exists
}
