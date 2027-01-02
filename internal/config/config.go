package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

// Sequence exhaustion strategies for HTTPMock.SequenceExhausted.
const (
	SequenceExhaustedHoldLast = "hold_last" // keep returning the last entry (default)
	SequenceExhaustedLoop     = "loop"      // restart from the first entry
	SequenceExhaustedNotFound = "not_found" // return 404
)

// Default capacities for bounded in-memory stores.
const (
	DefaultInboxSize        = 1000
	DefaultMessageStoreSize = 1000
)

// Default network constants.
const (
	DefaultTCPReadBufferSize = 65536
	DefaultTCPReadDeadline   = 30 * time.Second
)

// Config is the top-level Mockly configuration.
type Config struct {
	// Vars declares default values for "${NAME}"/"${NAME:-default}" references
	// used elsewhere in this file (e.g. in mock paths/bodies/headers). It lets
	// a config be parameterized in one place instead of repeating the same
	// literal value throughout the file. An OS environment variable of the
	// same name, if set, always takes precedence over a Vars entry, so CI/CD
	// can still override values without editing the file.
	Vars      map[string]string `yaml:"vars,omitempty" json:"vars,omitempty"`
	Mockly    MocklyConfig      `yaml:"mockly" json:"mockly"`
	Protocols ProtocolsConfig   `yaml:"protocols" json:"protocols"`
	Scenarios []Scenario        `yaml:"scenarios,omitempty" json:"scenarios,omitempty"`
	// Include lists additional YAML files (glob patterns, resolved relative
	// to this file's own directory) whose protocol mocks/scenarios are
	// merged into this one at load time — see mergeIncludedConfig for the
	// exact merge rule. Lets a large mock set be split across multiple
	// files (e.g. one per external service being mocked) instead of living
	// in a single monolithic config. Only processed on the top-level file
	// passed to Load; an included file's own Include field is ignored, so
	// include chains can't form (accidentally or otherwise). An included
	// file may not declare Packs: that is an error (see mergeIncludes).
	Include []string `yaml:"include,omitempty" json:"include,omitempty"`
	// Packs lists distributable mock packs this config pulls in from a
	// registry, by fully-qualified reference ([host/]namespace/name:tag). Each
	// pack's mocks are merged in before startup (local ids always win; between
	// packs, the later-declared pack wins on an id collision). There is
	// deliberately no "registries:" block — a ref's host segment *is* the
	// registry. See the internal/pack package for resolution and merge.
	Packs []PackSpec `yaml:"packs,omitempty" json:"packs,omitempty"`

	// PackServers are the protocol servers that packs run on ports of their
	// own (see PackServer). Set by the pack merge.
	PackServers []PackServer `yaml:"-" json:"-"`
	// PackProtocols names, by protocol, the pack ("host/namespace/name")
	// whose block a server of Protocols was taken from, because the local
	// config does not declare the protocol. Set by the pack merge.
	PackProtocols map[string]string `yaml:"-" json:"-"`

	// unknownKeys are the keys of the config files that no field reads; see
	// UnknownKeys.
	unknownKeys []UnknownKey
}

// PackSpec is one entry in the top-level packs: list. Ref is a fully-qualified
// pack reference; PathPrefix/PortOffset are the remap escape hatches used to
// resolve a port/path conflict reported by the pre-check without editing the
// pack itself.
//
// Allow lists the capabilities this pack is granted. A pack is third-party
// content, so everything that reaches beyond its own responses is off unless
// named here (see the internal/pack package for the values).
type PackSpec struct {
	Ref        string   `yaml:"ref" json:"ref"`
	PathPrefix string   `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	PortOffset int      `yaml:"port_offset,omitempty" json:"port_offset,omitempty"`
	Allow      []string `yaml:"allow,omitempty" json:"allow,omitempty"`
}

// UnmarshalYAML decodes a packs: entry strictly: a key it does not know
// ("prefix:" for "path_prefix:") is an error rather than a remap or a
// permission silently not applied. Elsewhere in a mockly.yaml an unknown key
// is only a warning (see Config.UnknownKeys).
func (p *PackSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a packs: entry must be a mapping with a ref: key (- ref: namespace/name:tag)", value.Line)
	}
	known := map[string]bool{"ref": true, "path_prefix": true, "port_offset": true, "allow": true}
	for i := 0; i+1 < len(value.Content); i += 2 {
		if key := value.Content[i]; !known[key.Value] {
			return fmt.Errorf("line %d: unknown key %q in a packs: entry (known keys: ref, path_prefix, port_offset, allow)", key.Line, key.Value)
		}
	}
	type plain PackSpec
	return value.Decode((*plain)(p))
}

// PackServer is a protocol server that belongs to one pack alone: the pack
// uses the protocol on a port no other source uses, so its whole protocol
// block — settings and entries — runs as a server of its own, next to the
// servers of Config.Protocols. Set by the pack merge, never read from a file.
type PackServer struct {
	// Source is the pack ("host/namespace/name"); Label adds its version.
	Source string
	Label  string
	// Protocols holds the protocol blocks served this way.
	Protocols ProtocolsConfig
}

type MocklyConfig struct {
	UI  UIConfig  `yaml:"ui" json:"ui"`
	API APIConfig `yaml:"api" json:"api"`
}

type UIConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Port is deprecated and ignored: the web UI is served on the
	// management API port (mockly.api.port). It is still accepted so
	// existing configs load; "mockly start" warns when it is set.
	Port int `yaml:"port,omitempty" json:"port,omitempty"`
}

type APIConfig struct {
	Port int        `yaml:"port" json:"port"`
	TLS  *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
	// CORS configures Cross-Origin Resource Sharing for the management API.
	// Defaults to wide-open (AllowedOrigins: ["*"]) for maximum compatibility
	// as a local mock tool. Set Enabled: false to strip the CORS middleware
	// entirely (useful when running behind a reverse proxy that handles CORS).
	CORS *CORSConfig `yaml:"cors,omitempty" json:"cors,omitempty"`
	// Metrics configures the optional Prometheus-format /metrics endpoint.
	// Disabled by default (opt-in) to keep the management API surface
	// minimal for users who don't need it.
	Metrics *MetricsConfig `yaml:"metrics,omitempty" json:"metrics,omitempty"`
}

// MetricsConfig controls the optional Prometheus /metrics endpoint exposed
// on the management API.
type MetricsConfig struct {
	// Enabled turns on GET /metrics (Prometheus text exposition format).
	Enabled bool `yaml:"enabled" json:"enabled"`
}

// CORSConfig controls the CORS middleware on the management API server.
// All fields are optional; omitting the cors block keeps the default
// wide-open behaviour (AllowedOrigins: ["*"]).
type CORSConfig struct {
	// Enabled controls whether CORS headers are sent at all.
	// Set to false to disable the middleware entirely (default: true).
	Enabled        *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	AllowedOrigins []string `yaml:"allowed_origins,omitempty" json:"allowed_origins,omitempty"`
	AllowedMethods []string `yaml:"allowed_methods,omitempty" json:"allowed_methods,omitempty"`
	AllowedHeaders []string `yaml:"allowed_headers,omitempty" json:"allowed_headers,omitempty"`
}

// ProtocolsConfig holds configuration for each supported protocol.
type ProtocolsConfig struct {
	HTTP      *HTTPConfig      `yaml:"http,omitempty" json:"http,omitempty"`
	WebSocket *WebSocketConfig `yaml:"websocket,omitempty" json:"websocket,omitempty"`
	GRPC      *GRPCConfig      `yaml:"grpc,omitempty" json:"grpc,omitempty"`
	GraphQL   *GraphQLConfig   `yaml:"graphql,omitempty" json:"graphql,omitempty"`
	TCP       *TCPConfig       `yaml:"tcp,omitempty" json:"tcp,omitempty"`
	Redis     *RedisConfig     `yaml:"redis,omitempty" json:"redis,omitempty"`
	SMTP      *SMTPConfig      `yaml:"smtp,omitempty" json:"smtp,omitempty"`
	MQTT      *MQTTConfig      `yaml:"mqtt,omitempty" json:"mqtt,omitempty"`
	NATS      *NATSConfig      `yaml:"nats,omitempty" json:"nats,omitempty"`
	SNMP      *SNMPConfig      `yaml:"snmp,omitempty" json:"snmp,omitempty"`
	DNS       *DNSConfig       `yaml:"dns,omitempty" json:"dns,omitempty"`
	AMQP      *AMQPConfig      `yaml:"amqp,omitempty" json:"amqp,omitempty"`
	Kafka     *KafkaConfig     `yaml:"kafka,omitempty" json:"kafka,omitempty"`
	LDAP      *LDAPConfig      `yaml:"ldap,omitempty" json:"ldap,omitempty"`
	IMAP      *IMAPConfig      `yaml:"imap,omitempty" json:"imap,omitempty"`
	FTP       *FTPConfig       `yaml:"ftp,omitempty" json:"ftp,omitempty"`
	Memcached *MemcachedConfig `yaml:"memcached,omitempty" json:"memcached,omitempty"`
	STOMP     *STOMPConfig     `yaml:"stomp,omitempty" json:"stomp,omitempty"`
	CoAP      *CoAPConfig      `yaml:"coap,omitempty" json:"coap,omitempty"`
	SIP       *SIPConfig       `yaml:"sip,omitempty" json:"sip,omitempty"`
}

// ---------------------------------------------------------------------------
// TLS
// ---------------------------------------------------------------------------

// TLSConfig enables TLS on a server. Set enabled: true and provide paths to
// a PEM-encoded certificate and private key file.
//
// CertFile/KeyFile are optional: if both are omitted, or both are set but
// point to files that don't exist yet, a self-signed certificate is
// generated automatically (see Generate). When CertFile/KeyFile are set and
// the generated cert/key are written there so subsequent runs reuse the
// same certificate instead of regenerating a new one on every start.
type TLSConfig struct {
	Enabled  bool   `yaml:"enabled" json:"enabled"`
	CertFile string `yaml:"cert_file,omitempty" json:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty" json:"key_file,omitempty"`

	// Generate configures the self-signed certificate that's generated
	// automatically when CertFile/KeyFile are omitted or missing. All
	// fields are optional and fall back to sensible defaults.
	Generate *TLSGenerate `yaml:"generate,omitempty" json:"generate,omitempty"`
}

// TLSGenerate configures an automatically generated self-signed
// certificate. It covers the certificate content that's meaningful for
// mocking: the subject identity (CommonName, Organization), the
// hostnames/IPs it's valid for (DNSNames, IPAddresses, carried as Subject
// Alternative Names since modern TLS clients require SANs rather than just
// CommonName), how long it's valid (ValidFor), and URIs/ClientAuth for
// scenarios that exercise authorization via the certificate itself (e.g.
// SPIFFE-style URI SANs, or mutual-TLS client authentication).
type TLSGenerate struct {
	// CommonName sets the certificate subject's CN. Defaults to
	// "localhost" when empty.
	CommonName string `yaml:"common_name,omitempty" json:"common_name,omitempty"`
	// Organization sets the certificate subject's O. Left unset by
	// default.
	Organization string `yaml:"organization,omitempty" json:"organization,omitempty"`
	// DNSNames are the DNS Subject Alternative Names. Defaults to
	// ["localhost"] when empty.
	DNSNames []string `yaml:"dns_names,omitempty" json:"dns_names,omitempty"`
	// IPAddresses are the IP Subject Alternative Names. Defaults to
	// ["127.0.0.1", "::1"] when empty.
	IPAddresses []string `yaml:"ip_addresses,omitempty" json:"ip_addresses,omitempty"`
	// URIs are URI Subject Alternative Names, useful for identity schemes
	// that encode identity as a URI (e.g. SPIFFE IDs) when testing
	// certificate-based authorization.
	URIs []string `yaml:"uris,omitempty" json:"uris,omitempty"`
	// ValidFor is how long the generated certificate remains valid from
	// generation time. Defaults to 8760h (1 year) when zero.
	ValidFor Duration `yaml:"valid_for,omitempty" json:"valid_for,omitempty"`
	// ClientAuth additionally marks the certificate's Extended Key Usage
	// for client authentication (on top of the default server
	// authentication usage), for mutual-TLS/authorization test scenarios
	// where the same cert is presented as a client certificate.
	ClientAuth bool `yaml:"client_auth,omitempty" json:"client_auth,omitempty"`
}

// ---------------------------------------------------------------------------
// HTTP
// ---------------------------------------------------------------------------

type HTTPConfig struct {
	Enabled bool       `yaml:"enabled" json:"enabled"`
	Port    int        `yaml:"port" json:"port"`
	TLS     *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
	// MaxBodyBytes limits the size of incoming request bodies in bytes.
	// 0 (default) means unlimited, which is appropriate when simulating
	// endpoints that accept large payloads (file uploads, bulk imports, etc.).
	MaxBodyBytes int64 `yaml:"max_body_bytes,omitempty" json:"max_body_bytes,omitempty"`
	// OpenAPI, if set, points to a local OpenAPI 3.x document (resolved
	// relative to this config file's own directory) that mocks are derived
	// from at load time, exactly like `mockly generate` does for a
	// standalone file. Mocks below are layered on top: one whose "id"
	// matches a generated mock overrides it, any other is appended. This is
	// the alternative to running `mockly generate` once into a static file:
	// the spec and the hand-written overrides live side by side, and
	// re-running `mockly start`/`config validate` always reflects the
	// current spec.
	OpenAPI string     `yaml:"openapi,omitempty" json:"openapi,omitempty"`
	Mocks   []HTTPMock `yaml:"mocks" json:"mocks"`

	// Record enables "record mode": requests that don't match any existing
	// mock are transparently proxied to Target, the real response is
	// returned to the caller, and it's captured as a new mock so every
	// subsequent identical request is replayed locally without hitting the
	// upstream again. This bootstraps a component-test mock set from a real
	// backend without hand-authoring every response up front.
	Record *HTTPRecordConfig `yaml:"record,omitempty" json:"record,omitempty"`

	// Listeners configures additional named HTTP listeners, each bound on
	// its own port with its own optional TLS, alongside the protocol's
	// default listener (Port/TLS above). A mock opts into a named listener
	// via HTTPMock.Listener; mocks that leave Listener empty stay on the
	// default listener — configs that don't use Listeners are unaffected.
	// This lets e.g. a subset of mocks be served only over TLS (or over a
	// different TLS cert) while the rest stay on the plain default
	// listener, without needing a whole separate `protocols.http` block.
	Listeners []HTTPListener `yaml:"listeners,omitempty" json:"listeners,omitempty"`
}

// HTTPListener configures one additional named HTTP listener (see
// HTTPConfig.Listeners).
type HTTPListener struct {
	// Name identifies this listener; HTTPMock.Listener references it.
	// Must be non-empty and unique among a config's listeners.
	Name string `yaml:"name" json:"name"`
	// Port is the TCP port this listener binds, independent of the
	// protocol's default Port.
	Port int `yaml:"port" json:"port"`
	// TLS optionally enables TLS on this listener only, independent of the
	// default listener's TLS config.
	TLS *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
}

// HTTPRecordConfig configures HTTP record mode (see HTTPConfig.Record).
type HTTPRecordConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`

	// Target is the base URL of the real upstream service to proxy
	// unmatched requests to, e.g. "https://api.example.com".
	Target string `yaml:"target" json:"target"`

	// SaveTo, if set, persists every recorded mock as a YAML file
	// (rewritten after each new capture) so it can be reviewed and folded
	// into a hand-written config afterward. If empty, recorded mocks only
	// live in memory for the life of this process (still visible via
	// GET /api/mocks/http and `mockly list`).
	SaveTo string `yaml:"save_to,omitempty" json:"save_to,omitempty"`
}

type HTTPMock struct {
	ID string `yaml:"id" json:"id"`
	// Source is the pack this entry came from (its "host/namespace/name"
	// reference), or "" for the local config. It is set by the pack merge,
	// never read from a config file; see SourceOf.
	Source   string          `yaml:"-" json:"source,omitempty"`
	Request  HTTPRequest     `yaml:"request" json:"request"`
	Response HTTPResponse    `yaml:"response" json:"response"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`

	// Sequence returns a different HTTPResponse on each successive call.
	// Once exhausted the behaviour is governed by SequenceExhausted:
	//   "loop"      — restart from the first entry
	//   "hold_last" — keep returning the last entry (default)
	//   "not_found" — return 404
	Sequence          []HTTPResponse `yaml:"sequence,omitempty" json:"sequence,omitempty"`
	SequenceExhausted string         `yaml:"sequence_exhausted,omitempty" json:"sequence_exhausted,omitempty"`

	// Fault overrides the response for this mock independently of the global fault.
	Fault *MockFault `yaml:"fault,omitempty" json:"fault,omitempty"`

	// Webhooks are outbound HTTP callbacks fired asynchronously whenever this
	// mock is matched — see the Webhook type for details. Any number of
	// mocks (across any preset) can attach webhooks; the mechanism is generic
	// and not tied to any specific API shape.
	Webhooks []Webhook `yaml:"webhooks,omitempty" json:"webhooks,omitempty"`

	// Listener, if set, restricts this mock to a named listener declared in
	// HTTPConfig.Listeners — it's only matched against requests that
	// arrived on that listener. Left empty (the default), the mock stays on
	// the protocol's default listener, unchanged from before Listeners
	// existed.
	Listener string `yaml:"listener,omitempty" json:"listener,omitempty"`
}

// MockFault injects latency or error responses for a specific mock.
type MockFault struct {
	Delay          Duration          `yaml:"delay,omitempty" json:"delay,omitempty"`
	DelayRange     *DelayRange       `yaml:"delay_range,omitempty" json:"delay_range,omitempty"`
	StatusOverride int               `yaml:"status_override,omitempty" json:"status_override,omitempty"`
	Body           string            `yaml:"body,omitempty" json:"body,omitempty"`
	Headers        map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"` // Extra response headers
	ErrorRate      float64           `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
	// RateLimit, if set, returns OverLimitStatus once RequestsPerSecond is
	// exceeded for this mock, simulating throttling instead of a random
	// error rate.
	RateLimit *RateLimitFault `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`
}

// DelayRange configures a uniform-random delay between Min and Max,
// simulating jittery real-world latency instead of one fixed value. It is a
// sibling to the existing Delay field on MockFault/HTTPFault: when set (and
// Max > 0), it takes precedence over Delay for that fault.
type DelayRange struct {
	Min Duration `yaml:"min" json:"min"`
	Max Duration `yaml:"max" json:"max"`
}

// RateLimitFault simulates a throttled API: once more than
// RequestsPerSecond requests are observed in the trailing one-second window,
// OverLimitStatus (default 429) is returned instead of the normal response.
type RateLimitFault struct {
	RequestsPerSecond int    `yaml:"requests_per_second" json:"requests_per_second"`
	OverLimitStatus   int    `yaml:"over_limit_status,omitempty" json:"over_limit_status,omitempty"` // default 429
	Body              string `yaml:"body,omitempty" json:"body,omitempty"`
}

// Webhook defines an outbound HTTP call fired asynchronously when the mock it
// is attached to is matched. This simulates systems that notify clients via
// server-initiated callbacks rather than only responding synchronously —
// payment gateways, message brokers, job queues, CI systems, etc.
//
// URL, Headers, and Body support the same Go template syntax as response
// bodies (e.g. "{{.request.body.callback_url}}", "{{uuid}}", "{{now}}"),
// rendered against the request that triggered the mock. This lets a
// caller-supplied callback URL/credentials embedded in the request itself
// (a common pattern — e.g. a "webhooks" array in a payment creation request)
// drive where the callback is actually sent, without any protocol-specific
// code in Mockly.
type Webhook struct {
	// URL is the callback endpoint. Supports templating. If the template
	// references an optional/missing request field (e.g. an array element
	// that wasn't present on this particular request) and fails to render,
	// the webhook is skipped entirely — no delay, no HTTP attempt, no
	// retries — and a single record with an explanatory error is stored
	// instead of attempting the call with a broken literal URL.
	URL string `yaml:"url" json:"url"`
	// Method is the HTTP method used for the callback (default: POST).
	Method string `yaml:"method,omitempty" json:"method,omitempty"`
	// Headers are extra request headers sent with the callback. Values support templating.
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// Body is the callback request body. Supports templating.
	Body string `yaml:"body,omitempty" json:"body,omitempty"`
	// Delay waits before sending the callback, simulating asynchronous
	// processing (e.g. a payment gateway sending a "charge completed"
	// webhook a few hundred ms after the charge call returns).
	Delay Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	// Retries is the number of additional attempts on failure or a 5xx
	// response (0 = no retry, the default).
	Retries int `yaml:"retries,omitempty" json:"retries,omitempty"`
	// RetryDelay is the wait between retry attempts (default: 1s).
	RetryDelay Duration `yaml:"retry_delay,omitempty" json:"retry_delay,omitempty"`

	// Source and PublicOnly are set by the pack merge on the webhooks of a
	// pack's mocks (never read from a config file or an API request).
	// Source is the pack, as on the mock. PublicOnly confines the webhook
	// to public addresses: the sender refuses to connect to a loopback,
	// private, link-local or unspecified address, or to any address of
	// this machine (see webhook.Sender). The pack merge sets it unless the
	// pack's packs: entry allows "local-network".
	Source     string `yaml:"-" json:"-"`
	PublicOnly bool   `yaml:"-" json:"-"`
}

type HTTPRequest struct {
	Method  string            `yaml:"method" json:"method"`
	Path    string            `yaml:"path" json:"path"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body    string            `yaml:"body,omitempty" json:"body,omitempty"`

	// PathRegex matches the request path against a regular expression.
	// When set it takes priority over Path.
	PathRegex string `yaml:"path_regex,omitempty" json:"path_regex,omitempty"`

	// PathPrefix confines the mock to one part of the URL space: the request
	// path must be PathPrefix itself or continue with "/" after it, and what
	// follows (with its leading "/"; "/" if nothing follows) is what Path /
	// PathRegex are matched against. It is set by the pack merge for a pack
	// declared with path_prefix — never read from YAML — so that a pack's
	// own patterns, whatever they are, cannot match outside the prefix. See
	// engine.MatchRequestPath.
	PathPrefix string `yaml:"-" json:"path_prefix,omitempty"`

	// Query matches URL query parameters (exact value or "*" wildcard).
	Query map[string]string `yaml:"query,omitempty" json:"query,omitempty"`

	// BodyJSON matches fields in a JSON request body using dot-notation paths.
	// Example: {"user.role": "admin"} matches {"user":{"role":"admin"}}.
	BodyJSON map[string]string `yaml:"body_json,omitempty" json:"body_json,omitempty"`

	// BodyForm matches fields in an application/x-www-form-urlencoded
	// request body (e.g. a classic HTML <form method="post"> submission,
	// such as a payment page's card-details post-back). Keys are form
	// field names. Unlike BodyJSON/BodyMultipart/BodyXML, values support
	// the "re:" regex prefix (in addition to "*" and exact match) — e.g.
	// "card_number": "re:.*0000$" — since matching form input against a
	// pattern (not just an exact value) is the common case for this kind
	// of mock. If a field is repeated (e.g. multiple checkboxes sharing a
	// name), a match succeeds if ANY submitted value satisfies the
	// configured value/pattern.
	BodyForm map[string]string `yaml:"body_form,omitempty" json:"body_form,omitempty"`

	// BodyMultipart matches fields in a multipart/form-data request body.
	// Keys are the form field name for text parts (e.g. "name": "Alice"),
	// or "<field>.filename"/"<field>.content_type" for file parts (e.g.
	// "avatar.filename": "*" asserts a file was uploaded under "avatar").
	// All values support the "*" wildcard (field/attribute present, any value).
	BodyMultipart map[string]string `yaml:"body_multipart,omitempty" json:"body_multipart,omitempty"`

	// BodyXML matches elements/attributes in an XML request body using
	// dot-notation paths, mirroring BodyJSON. "user.role" resolves to the
	// text content of <user><role>...</role></user>; a leading "@" segment
	// resolves to an attribute (e.g. "user.@id" matches <user id="...">).
	BodyXML map[string]string `yaml:"body_xml,omitempty" json:"body_xml,omitempty"`

	// Auth requires the incoming request to carry valid credentials.
	// When set, the mock is skipped if authentication fails — add a fallback
	// mock (without auth) to return a 401 for unauthenticated callers.
	// For type "ntlm" the server automatically handles the 3-step handshake.
	Auth *HTTPAuth `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// HTTPAuth configures authentication matching for an HTTP mock.
// Type selects the authentication scheme; the remaining fields depend on Type:
//
//   - bearer: Token is matched against the value in "Authorization: Bearer <token>".
//     Token supports exact strings, "re:…" regex, and "*" (any token present).
//
//   - basic: Username and Password are matched against the decoded Basic credentials.
//
//   - api_key: Value is matched against the key found in the named Header or Query param.
//     Value supports exact strings, "re:…" regex, and "*" (any value present).
//
//   - ntlm: The server performs a full 3-step NTLM challenge/response handshake.
//     Any well-formed NTLM token is accepted (no credential validation).
//
//   - digest: The mock matches when an Authorization: Digest header is present.
type HTTPAuth struct {
	// Type is the authentication scheme: bearer | basic | api_key | ntlm | digest.
	Type string `yaml:"type" json:"type"`

	// Token is the expected bearer token value (bearer only).
	// Supports exact match, "re:…" regex, and "*" (any non-empty token).
	Token string `yaml:"token,omitempty" json:"token,omitempty"`

	// Username and Password are the expected Basic auth credentials (basic only).
	Username string `yaml:"username,omitempty" json:"username,omitempty"`
	Password string `yaml:"password,omitempty" json:"password,omitempty"`

	// Header is the request header name that carries the API key (api_key only).
	// Mutually exclusive with Query.
	Header string `yaml:"header,omitempty" json:"header,omitempty"`

	// Query is the URL query parameter name that carries the API key (api_key only).
	// Mutually exclusive with Header.
	Query string `yaml:"query,omitempty" json:"query,omitempty"`

	// Value is the expected API key value (api_key only).
	// Supports exact match, "re:…" regex, and "*" (any non-empty value).
	Value string `yaml:"value,omitempty" json:"value,omitempty"`
}

type HTTPResponse struct {
	Status  int               `yaml:"status" json:"status"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body    HTTPBody          `yaml:"body,omitempty" json:"body,omitzero"`
	Delay   Duration          `yaml:"delay,omitempty" json:"delay,omitempty"`

	// Stream, when set, turns this response into a streamed sequence of
	// flushed events instead of a single static Body write — e.g. for
	// Server-Sent Events (text/event-stream) or plain chunked/flushed
	// streaming. Mutually exclusive with Body (Stream takes precedence);
	// not combined with Sequence/scenario patches/faults, which still take
	// priority and fall back to a normal static response when they fire.
	Stream *HTTPStream `yaml:"stream,omitempty" json:"stream,omitempty"`
}

// HTTPStream configures a mock HTTP response as a sequence of flushed
// events written over time instead of one static body.
type HTTPStream struct {
	Events []HTTPStreamEvent `yaml:"events" json:"events"`

	// KeepOpen, when true, leaves the response open after Events is
	// exhausted instead of ending it, so the stream management API
	// (POST /api/streams/push, POST /api/streams/close) can deliver
	// further ad-hoc events or explicitly close the connection. The
	// response only ends when the client disconnects or the API closes
	// it. Defaults to false: the response ends normally once Events has
	// been fully written, preserving prior behavior.
	KeepOpen bool `yaml:"keep_open,omitempty" json:"keep_open,omitempty"`
}

// HTTPStreamEvent is a single flushed chunk of a streamed response.
//
// When the response's Content-Type header contains "text/event-stream",
// each event is framed as a Server-Sent Event: optional "event: <Event>"
// and "id: <ID>" lines, one "data: <line>" line per line of Data (per the
// SSE spec, allowing multi-line payloads), followed by a blank line.
// Otherwise (plain chunked/flushed streaming) Data is written and flushed
// as-is, with no SSE framing.
type HTTPStreamEvent struct {
	// Data is rendered as a Go template (same {{ }} syntax as Body) before
	// being written.
	Data string `yaml:"data" json:"data"`

	// Event and ID set the optional SSE "event:"/"id:" fields (SSE mode only).
	Event string `yaml:"event,omitempty" json:"event,omitempty"`
	ID    string `yaml:"id,omitempty" json:"id,omitempty"`

	// Delay is slept before writing and flushing this event.
	Delay Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// WebSocket
// ---------------------------------------------------------------------------

type WebSocketConfig struct {
	Enabled bool       `yaml:"enabled" json:"enabled"`
	Port    int        `yaml:"port" json:"port"`
	TLS     *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
	// AsyncAPI, if set, points to a local AsyncAPI 2.x/3.x document (resolved
	// relative to this config file's own directory); its WebSocket
	// channels/operations are generated into mocks at load time and layered
	// underneath Mocks below (a matching "id" overrides, anything else is
	// appended). See HTTPConfig.OpenAPI for the same mechanism applied to
	// HTTP.
	AsyncAPI string          `yaml:"asyncapi,omitempty" json:"asyncapi,omitempty"`
	Mocks    []WebSocketMock `yaml:"mocks" json:"mocks"`
}

type WebSocketMock struct {
	ID        string           `yaml:"id" json:"id"`
	Source    string           `yaml:"-" json:"source,omitempty"`
	Path      string           `yaml:"path" json:"path"`
	OnConnect *WebSocketAction `yaml:"on_connect,omitempty" json:"on_connect,omitempty"`
	OnMessage []WebSocketRule  `yaml:"on_message,omitempty" json:"on_message,omitempty"`
	State     *StateCondition  `yaml:"state,omitempty" json:"state,omitempty"`
}

type WebSocketAction struct {
	Send string `yaml:"send,omitempty" json:"send,omitempty"`

	// SendBinary is base64-encoded bytes sent as a binary (opcode 0x2) frame
	// instead of Send's text frame. Mutually exclusive with Send; if both are
	// set, SendBinary takes precedence.
	SendBinary string   `yaml:"send_binary,omitempty" json:"send_binary,omitempty"`
	Delay      Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

// WebSocketRule matches an incoming message and optionally sends a response.
//
// Match/Respond operate on text (opcode 0x1) frames and work exactly as
// before. MatchBinary/RespondBinary are additive: they hold base64-encoded
// raw bytes and only apply to binary (opcode 0x2) frames, letting a rule
// require a specific frame type in addition to (or instead of) matching
// payload content. A rule with MatchBinary set only matches binary frames;
// a rule with only Match set matches any frame's payload as text, same as
// pre-existing behavior.
type WebSocketRule struct {
	Match   string `yaml:"match" json:"match"`
	Respond string `yaml:"respond,omitempty" json:"respond,omitempty"`

	// MatchBinary is base64-encoded bytes to compare against an incoming
	// binary frame's raw payload (exact match only; no wildcard/regex).
	MatchBinary string `yaml:"match_binary,omitempty" json:"match_binary,omitempty"`

	// RespondBinary is base64-encoded bytes sent as a binary frame response.
	// Mutually exclusive with Respond; if both are set, RespondBinary takes
	// precedence.
	RespondBinary string   `yaml:"respond_binary,omitempty" json:"respond_binary,omitempty"`
	Close         bool     `yaml:"close,omitempty" json:"close,omitempty"`
	Delay         Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// gRPC
// ---------------------------------------------------------------------------

type GRPCConfig struct {
	Enabled  bool          `yaml:"enabled" json:"enabled"`
	Port     int           `yaml:"port" json:"port"`
	Services []GRPCService `yaml:"services" json:"services"`
}

type GRPCService struct {
	// Proto, if set, points to a local .proto service definition (resolved
	// relative to this config file's own directory); its unary RPC methods
	// are generated into mocks at load time and layered underneath Mocks
	// below (a matching "id" overrides, anything else is appended). See
	// HTTPConfig.OpenAPI for the same mechanism applied to HTTP.
	Proto string     `yaml:"proto" json:"proto"`
	Mocks []GRPCMock `yaml:"mocks" json:"mocks"`
}

type GRPCMock struct {
	ID       string                 `yaml:"id" json:"id"`
	Source   string                 `yaml:"-" json:"source,omitempty"`
	Method   string                 `yaml:"method" json:"method"`
	Response map[string]interface{} `yaml:"response" json:"response,omitempty"`
	Error    *GRPCError             `yaml:"error,omitempty" json:"error,omitempty"`
	Delay    Duration               `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition        `yaml:"state,omitempty" json:"state,omitempty"`

	// ClientStream, when true, makes the handler drain every message the
	// client sends (until it half-closes) before responding, instead of
	// reading just one — i.e. a client-streaming or bidirectional-streaming
	// RPC. Combine with Stream for bidirectional streaming; omit Stream for
	// plain client-streaming (a single Response/Error is sent once the
	// client is done sending).
	ClientStream bool `yaml:"client_stream,omitempty" json:"client_stream,omitempty"`

	// Stream, when set, makes the handler send each listed message in
	// sequence instead of the single static Response/Error above:
	//   - Server-streaming (ClientStream false): the client's one request is
	//     read first, then every Stream message is sent in order.
	//   - Bidirectional-streaming (ClientStream true): each Stream message is
	//     sent immediately after the correspondingly-indexed message
	//     received from the client (an interleaved request/reply loop);
	//     once Stream is exhausted, any further client messages are drained
	//     silently until it half-closes.
	Stream []GRPCStreamMessage `yaml:"stream,omitempty" json:"stream,omitempty"`

	// KeepOpen, when true, leaves a streaming RPC (server- or
	// bidirectional-streaming, i.e. len(Stream) > 0) open after Stream is
	// exhausted instead of returning, so the stream management API
	// (POST /api/streams/push, POST /api/streams/close) can deliver
	// further ad-hoc messages or explicitly end the call (optionally as an
	// error). The RPC only ends when the client disconnects, half-closes
	// (server-streaming) and all configured/pushed messages have been
	// sent, or the API explicitly closes it. Defaults to false: the RPC
	// returns normally once Stream has been fully sent, preserving prior
	// behavior. Ignored when Stream is empty.
	KeepOpen bool `yaml:"keep_open,omitempty" json:"keep_open,omitempty"`
}

// GRPCStreamMessage is a single message sent as part of a streaming
// GRPCMock response (see GRPCMock.Stream).
type GRPCStreamMessage struct {
	Response map[string]interface{} `yaml:"response,omitempty" json:"response,omitempty"`
	// Error, if set, ends the stream immediately with this gRPC status
	// instead of sending Response, skipping any later messages in Stream.
	Error *GRPCError `yaml:"error,omitempty" json:"error,omitempty"`
	Delay Duration   `yaml:"delay,omitempty" json:"delay,omitempty"`
}

type GRPCError struct {
	Code    int    `yaml:"code" json:"code"`
	Message string `yaml:"message" json:"message"`
}

// ---------------------------------------------------------------------------
// GraphQL
// ---------------------------------------------------------------------------

type GraphQLConfig struct {
	Enabled bool          `yaml:"enabled" json:"enabled"`
	Port    int           `yaml:"port" json:"port"`
	Path    string        `yaml:"path,omitempty" json:"path,omitempty"` // default: /graphql
	TLS     *TLSConfig    `yaml:"tls,omitempty" json:"tls,omitempty"`
	Mocks   []GraphQLMock `yaml:"mocks" json:"mocks"`
}

// GraphQLMock matches an incoming GraphQL operation and returns a response.
type GraphQLMock struct {
	ID            string                 `yaml:"id" json:"id"`
	Source        string                 `yaml:"-" json:"source,omitempty"`
	OperationType string                 `yaml:"operation_type,omitempty" json:"operation_type,omitempty"` // query|mutation|subscription (empty = any)
	OperationName string                 `yaml:"operation_name,omitempty" json:"operation_name,omitempty"` // exact or wildcard, empty = any
	Response      map[string]interface{} `yaml:"response,omitempty" json:"response,omitempty"`             // data field
	Errors        []GraphQLError         `yaml:"errors,omitempty" json:"errors,omitempty"`
	Delay         Duration               `yaml:"delay,omitempty" json:"delay,omitempty"`
	State         *StateCondition        `yaml:"state,omitempty" json:"state,omitempty"`

	// Stream, when set, turns this mock into a live subscription instead of
	// a single query/mutation response (typically paired with
	// operation_type: subscription): a client that connects over
	// graphql-transport-ws and subscribes to this operation gets each
	// listed event pushed in order as a "next" message, then a "complete"
	// message. Requesting a Stream mock over plain HTTP (no WebSocket
	// upgrade) returns an error directing the client to the WebSocket
	// transport instead, since there's no way to push multiple messages
	// over a single HTTP response.
	Stream []GraphQLStreamEvent `yaml:"stream,omitempty" json:"stream,omitempty"`
}

// GraphQLStreamEvent is a single message pushed to a GraphQL subscription
// (see GraphQLMock.Stream) as a graphql-transport-ws "next" message.
type GraphQLStreamEvent struct {
	// Data is the full GraphQL execution result for this event (e.g.
	// `{"data":{"field":...}}`), rendered as a Go template (same {{ }}
	// syntax as Response) before being sent as the "next" message's
	// payload verbatim, so it must render to valid JSON.
	Data string `yaml:"data" json:"data"`

	// Delay is slept before sending this event.
	Delay Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

type GraphQLError struct {
	Message    string                 `yaml:"message" json:"message"`
	Path       []string               `yaml:"path,omitempty" json:"path,omitempty"`
	Extensions map[string]interface{} `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

// ---------------------------------------------------------------------------
// TCP
// ---------------------------------------------------------------------------

type TCPConfig struct {
	Enabled bool       `yaml:"enabled" json:"enabled"`
	Port    int        `yaml:"port" json:"port"`
	TLS     *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
	Mocks   []TCPMock  `yaml:"mocks" json:"mocks"`
}

// TCPMock matches incoming raw TCP data and sends a response.
// Match is an exact string, a text prefix ending in "*", a "re:…" regex, or
// "hex:…" hex bytes (matched as a prefix).
// Response can be a plain string or "hex:…" hex bytes.
type TCPMock struct {
	ID       string          `yaml:"id" json:"id"`
	Source   string          `yaml:"-" json:"source,omitempty"`
	Match    string          `yaml:"match" json:"match"`
	Response string          `yaml:"response" json:"response"`
	Close    bool            `yaml:"close,omitempty" json:"close,omitempty"`
	Delay    Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

// ---------------------------------------------------------------------------
// Redis
// ---------------------------------------------------------------------------

type RedisConfig struct {
	Enabled bool        `yaml:"enabled" json:"enabled"`
	Port    int         `yaml:"port" json:"port"`
	Mocks   []RedisMock `yaml:"mocks" json:"mocks"`

	// Mode selects how commands are resolved:
	//   ""          (default) — static mocks only, exactly as before.
	//   "stateful"  — a real in-memory key/value datastore backs
	//                 SET/GET/DEL/EXPIRE/TTL/INCR/DECR and basic hash/list
	//                 commands, so writes actually round-trip on reads.
	//                 Commands not covered by the datastore still fall
	//                 back to static mock matching, so existing configs
	//                 keep working unchanged.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
}

// RedisMock matches an incoming Redis command and returns a configured response.
// Key supports exact, "re:…" regex, and "*" wildcards.
type RedisMock struct {
	ID       string          `yaml:"id" json:"id"`
	Source   string          `yaml:"-" json:"source,omitempty"`
	Command  string          `yaml:"command" json:"command"` // e.g. GET, SET, HGET
	Key      string          `yaml:"key,omitempty" json:"key,omitempty"`
	Response RedisResponse   `yaml:"response" json:"response"`
	Delay    Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

// RedisResponse holds the value to return for a matched Redis command.
// Type is one of: string | bulk | integer | array | error | nil.
// For type "array", Value should be a []interface{} (each element a string).
type RedisResponse struct {
	Type  string      `yaml:"type" json:"type"`
	Value interface{} `yaml:"value,omitempty" json:"value,omitempty"`
}

// ---------------------------------------------------------------------------
// SMTP
// ---------------------------------------------------------------------------

type SMTPConfig struct {
	Enabled   bool       `yaml:"enabled" json:"enabled"`
	Port      int        `yaml:"port" json:"port"`
	Domain    string     `yaml:"domain,omitempty" json:"domain,omitempty"` // default: mockly.local
	MaxEmails int        `yaml:"max_emails,omitempty" json:"max_emails,omitempty"`
	Rules     []SMTPRule `yaml:"rules,omitempty" json:"rules,omitempty"`
}

// SMTPRule defines accept/reject behaviour for incoming emails.
// From, To, Subject are matched as exact strings, "re:…" regexes, or wildcards.
// Action is "accept" (default) or "reject".
type SMTPRule struct {
	ID      string `yaml:"id" json:"id"`
	Source  string `yaml:"-" json:"source,omitempty"`
	From    string `yaml:"from,omitempty" json:"from,omitempty"`
	To      string `yaml:"to,omitempty" json:"to,omitempty"`
	Subject string `yaml:"subject,omitempty" json:"subject,omitempty"`
	Action  string `yaml:"action" json:"action"`                       // accept | reject
	Message string `yaml:"message,omitempty" json:"message,omitempty"` // SMTP reject error message
}

// ReceivedEmail is a captured inbound email stored in the SMTP inbox.
type ReceivedEmail struct {
	ID         string   `json:"id"`
	From       string   `json:"from"`
	To         []string `json:"to"`
	Subject    string   `json:"subject"`
	Body       string   `json:"body"`
	ReceivedAt string   `json:"received_at"`
}

// ---------------------------------------------------------------------------
// MQTT
// ---------------------------------------------------------------------------

type MQTTConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// ProtocolVersion pins the broker to a single MQTT wire dialect: "3.1",
	// "3.1.1", or "5.0". When empty (default), the broker auto-negotiates
	// per client CONNECT packet (today's behavior, unchanged). When set,
	// CONNECT attempts using any other version are refused with
	// "unsupported protocol version".
	ProtocolVersion string `yaml:"protocol_version,omitempty" json:"protocol_version,omitempty"`
	// AsyncAPI, if set, points to a local AsyncAPI 2.x/3.x document (resolved
	// relative to this config file's own directory); its MQTT
	// channels/operations are generated into mocks at load time and layered
	// underneath Mocks below (a matching "id" overrides, anything else is
	// appended). See HTTPConfig.OpenAPI for the same mechanism applied to
	// HTTP.
	AsyncAPI string     `yaml:"asyncapi,omitempty" json:"asyncapi,omitempty"`
	Mocks    []MQTTMock `yaml:"mocks" json:"mocks"`
}

// MQTTMock subscribes to a topic pattern. When a message arrives, the broker
// publishes Response to ResponseTopic (defaults to <topic>/response).
// Topic supports MQTT wildcards: + (single level) and # (multi-level).
type MQTTMock struct {
	ID       string          `yaml:"id" json:"id"`
	Source   string          `yaml:"-" json:"source,omitempty"`
	Topic    string          `yaml:"topic" json:"topic"`
	Response *MQTTResponse   `yaml:"response,omitempty" json:"response,omitempty"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type MQTTResponse struct {
	Topic   string   `yaml:"topic" json:"topic"` // publish on this topic; empty = <incoming>/response
	Payload string   `yaml:"payload" json:"payload"`
	QoS     byte     `yaml:"qos,omitempty" json:"qos,omitempty"`
	Retain  bool     `yaml:"retain,omitempty" json:"retain,omitempty"`
	Delay   Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// NATS
// ---------------------------------------------------------------------------

// NATSConfig runs a real, embedded NATS server (core pub/sub + request/reply
// + queue groups), optionally with JetStream (streams/consumers, which also
// backs KV and Object Store) enabled. Because this embeds the official
// nats-server library, any real nats.go/JetStream/KV client can connect and
// use the full protocol — Mocks below are an optional declarative
// auto-responder layer on top, for the no-client-code "fake service" use case.
type NATSConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// JetStream enables NATS JetStream (streams/consumers/KV/Object Store).
	// Disabled by default to keep core-only setups lightweight.
	JetStream *NATSJetStreamConfig `yaml:"jetstream,omitempty" json:"jetstream,omitempty"`
	// AsyncAPI, if set, points to a local AsyncAPI 2.x/3.x document (resolved
	// relative to this config file's own directory); its NATS
	// channels/operations are generated into mocks at load time and layered
	// underneath Mocks below (a matching "id" overrides, anything else is
	// appended). See HTTPConfig.OpenAPI for the same mechanism applied to
	// HTTP.
	AsyncAPI string     `yaml:"asyncapi,omitempty" json:"asyncapi,omitempty"`
	Mocks    []NATSMock `yaml:"mocks,omitempty" json:"mocks,omitempty"`
}

// NATSJetStreamConfig enables JetStream on the embedded server.
type NATSJetStreamConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// StoreDir is the on-disk directory JetStream uses for file-backed
	// streams. Empty = a fresh temp directory (ephemeral, cleared on
	// restart) — the common case for a mock/test server.
	StoreDir string `yaml:"store_dir,omitempty" json:"store_dir,omitempty"`
	// Streams optionally pre-creates JetStream streams at startup, so a
	// client can start publishing/consuming immediately without first
	// calling the JetStream management API itself. Entirely optional —
	// any real client can create streams/consumers/KV buckets on its own.
	Streams []NATSStreamConfig `yaml:"streams,omitempty" json:"streams,omitempty"`
	// KVBuckets optionally pre-creates JetStream-backed KV buckets at
	// startup (same rationale as Streams).
	KVBuckets []NATSKVBucketConfig `yaml:"kv_buckets,omitempty" json:"kv_buckets,omitempty"`
}

// NATSStreamConfig declaratively pre-provisions a JetStream stream.
type NATSStreamConfig struct {
	Name     string   `yaml:"name" json:"name"`
	Subjects []string `yaml:"subjects" json:"subjects"`
}

// NATSKVBucketConfig declaratively pre-provisions a JetStream KV bucket.
type NATSKVBucketConfig struct {
	Bucket string `yaml:"bucket" json:"bucket"`
}

// NATSMock subscribes to a subject pattern (core NATS wildcards: "*" for a
// single token, ">" for the remainder, must be last). When a matching
// message arrives: if it carries a reply-to subject (i.e. it was sent via
// nats.Request), Mockly answers there directly (request/reply); otherwise,
// if Response.Subject is set, Mockly publishes the response there
// (pub/sub reaction). QueueGroup, if set, makes this mock join a NATS queue
// group so only one member of the group receives each matching message.
type NATSMock struct {
	ID         string          `yaml:"id" json:"id"`
	Source     string          `yaml:"-" json:"source,omitempty"`
	Subject    string          `yaml:"subject" json:"subject"`
	QueueGroup string          `yaml:"queue_group,omitempty" json:"queue_group,omitempty"`
	Response   *NATSResponse   `yaml:"response,omitempty" json:"response,omitempty"`
	State      *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type NATSResponse struct {
	// Subject to publish the response on for plain pub/sub reactions.
	// Ignored for request/reply (the incoming message's reply-to subject is
	// used instead, matching real NATS request/reply semantics).
	Subject string   `yaml:"subject,omitempty" json:"subject,omitempty"`
	Payload string   `yaml:"payload" json:"payload"`
	Delay   Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// SNMP
// ---------------------------------------------------------------------------

// SNMPConfig configures the SNMP agent mock server.
type SNMPConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// Community is the v1/v2c community string accepted by the agent (default: public).
	Community string `yaml:"community,omitempty" json:"community,omitempty"`
	// ProtocolVersion pins the agent's accepted SNMP dialect(s): "v1",
	// "v2c", or "v3". When empty (default), both community-based (v1/v2c)
	// and USM (v3) requests are accepted, unchanged from today's behavior.
	// Setting "v3" rejects v1/v2c requests outright. Setting "v1" or "v2c"
	// disables v3/USM authentication (configured V3Users are not
	// registered), so any v3 request fails authentication; note this does
	// NOT distinguish v1 from v2c traffic specifically (both remain
	// accepted together) since the underlying library has no separate
	// v1-only/v2c-only flag.
	ProtocolVersion string `yaml:"protocol_version,omitempty" json:"protocol_version,omitempty"`
	// V3Users lists SNMPv3 USM user credentials.
	V3Users []SNMPUser `yaml:"v3_users,omitempty" json:"v3_users,omitempty"`
	Mocks   []SNMPMock `yaml:"mocks,omitempty" json:"mocks,omitempty"`
	// Traps lists outbound TRAP configurations that can be triggered via API.
	Traps []SNMPTrap `yaml:"traps,omitempty" json:"traps,omitempty"`
}

// SNMPMock defines a single OID value returned by the agent.
// Type is one of: string, integer, gauge32, counter32, counter64, timeticks, ipaddress, objectidentifier.
// Value is the raw value (string is marshalled from YAML; numeric types accepted as int or string).
type SNMPMock struct {
	ID     string          `yaml:"id" json:"id"`
	Source string          `yaml:"-" json:"source,omitempty"`
	OID    string          `yaml:"oid" json:"oid"`
	Type   string          `yaml:"type" json:"type"`
	Value  interface{}     `yaml:"value" json:"value"`
	State  *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

// SNMPUser defines a SNMPv3 USM user credential set.
type SNMPUser struct {
	Username       string `yaml:"username" json:"username"`
	AuthProtocol   string `yaml:"auth_protocol,omitempty" json:"auth_protocol,omitempty"` // md5|sha|sha224|sha256|sha384|sha512
	AuthPassphrase string `yaml:"auth_passphrase,omitempty" json:"auth_passphrase,omitempty"`
	PrivProtocol   string `yaml:"priv_protocol,omitempty" json:"priv_protocol,omitempty"` // des|aes|aes192|aes256
	PrivPassphrase string `yaml:"priv_passphrase,omitempty" json:"priv_passphrase,omitempty"`
}

// SNMPTrap is an outbound TRAP definition that can be triggered via the management API.
type SNMPTrap struct {
	ID     string `yaml:"id" json:"id"`
	Source string `yaml:"-" json:"source,omitempty"`
	Target string `yaml:"target" json:"target"` // host:port
	// PublicOnly is set by the pack merge on the traps of a pack the user
	// did not allow the local network: the trap may only be sent to a
	// public address (see webhook.PublicOnlyControl).
	PublicOnly bool              `yaml:"-" json:"-"`
	Version    string            `yaml:"version,omitempty" json:"version,omitempty"` // "1"|"2c"|"3"
	Community  string            `yaml:"community,omitempty" json:"community,omitempty"`
	OID        string            `yaml:"oid" json:"oid"`
	Bindings   []SNMPTrapBinding `yaml:"bindings,omitempty" json:"bindings,omitempty"`
	// Enterprise and AgentAddress are required by RFC 1157 §4.1.6 for
	// Version 1 traps only (ignored for v2c/v3). If unset, Enterprise
	// defaults to OID and AgentAddress defaults to the agent's outbound
	// local address for the trap connection.
	Enterprise   string `yaml:"enterprise,omitempty" json:"enterprise,omitempty"`
	AgentAddress string `yaml:"agent_address,omitempty" json:"agent_address,omitempty"`
	GenericTrap  int    `yaml:"generic_trap,omitempty" json:"generic_trap,omitempty"`
	SpecificTrap int    `yaml:"specific_trap,omitempty" json:"specific_trap,omitempty"`
}

// SNMPTrapBinding is a variable binding attached to an outbound TRAP.
type SNMPTrapBinding struct {
	OID   string      `yaml:"oid" json:"oid"`
	Type  string      `yaml:"type" json:"type"`
	Value interface{} `yaml:"value" json:"value"`
}

// ---------------------------------------------------------------------------
// Shared
// ---------------------------------------------------------------------------

// StateCondition allows mocks to fire only when a named state value matches.
type StateCondition struct {
	Key   string `yaml:"key" json:"key"`
	Value string `yaml:"value" json:"value"`
}

// ---------------------------------------------------------------------------
// DNS
// ---------------------------------------------------------------------------

type DNSConfig struct {
	Enabled bool      `yaml:"enabled" json:"enabled"`
	Port    int       `yaml:"port" json:"port"`
	Mocks   []DNSMock `yaml:"mocks" json:"mocks"`
}

type DNSMock struct {
	ID      string          `yaml:"id" json:"id"`
	Source  string          `yaml:"-" json:"source,omitempty"`
	Name    string          `yaml:"name" json:"name"`
	Type    string          `yaml:"type" json:"type"`
	Records []string        `yaml:"records" json:"records"`
	TTL     uint32          `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	Delay   Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State   *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

// ---------------------------------------------------------------------------
// AMQP
// ---------------------------------------------------------------------------

type AMQPConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// ProtocolVersion pins the server to a single AMQP wire dialect.
	// Currently only "0.9.1" (today's default, also used when empty) is
	// implemented; AMQP 1.0 is a structurally different protocol and is not
	// yet supported — setting "1.0" fails config validation with a clear
	// error rather than starting a server that cannot actually speak it.
	ProtocolVersion string `yaml:"protocol_version,omitempty" json:"protocol_version,omitempty"`
	// AsyncAPI, if set, points to a local AsyncAPI 2.x/3.x document (resolved
	// relative to this config file's own directory); its AMQP
	// channels/operations are generated into mocks at load time and layered
	// underneath Mocks below (a matching "id" overrides, anything else is
	// appended). See HTTPConfig.OpenAPI for the same mechanism applied to
	// HTTP.
	AsyncAPI string `yaml:"asyncapi,omitempty" json:"asyncapi,omitempty"`
	// Exchanges declares the type of each named exchange, which controls how
	// Bindings below route a published message's routing key to queues:
	//   - "direct" (default when an exchange isn't listed here): a binding's
	//     RoutingKeyPattern must equal the published routing key exactly
	//     (empty pattern matches any key).
	//   - "fanout": every binding for that exchange matches, regardless of
	//     routing key or RoutingKeyPattern.
	//   - "topic": RoutingKeyPattern is matched against the routing key using
	//     real AMQP topic semantics ("."-separated words, "*" matches
	//     exactly one word, "#" matches zero or more words; empty pattern
	//     matches any key).
	// An exchange is never required to be declared here — publishing to or
	// binding against an undeclared exchange defaults to "direct" semantics.
	Exchanges []AMQPExchange `yaml:"exchanges,omitempty" json:"exchanges,omitempty"`
	// Bindings, when non-empty, enables real exchange/queue topology: a
	// published message's exchange+routing_key is routed (per that
	// exchange's type above) to every bound Queue, and mocks are matched by
	// Queue (see AMQPMock.Queue) rather than directly by exchange+routing
	// key. When Bindings is empty (default), publishing behaves exactly as
	// before this field existed: mocks are matched directly against
	// AMQPMock.Exchange/RoutingKey and delivered to whichever consumer
	// happens to be active on the publishing channel (or the first
	// available consumer).
	Bindings []AMQPBinding `yaml:"bindings,omitempty" json:"bindings,omitempty"`
	Mocks    []AMQPMock    `yaml:"mocks" json:"mocks"`
}

// AMQPExchange declares an exchange's routing type for AMQPConfig.Bindings.
type AMQPExchange struct {
	Name string `yaml:"name" json:"name"`
	// Type is one of "direct" (default), "topic", or "fanout".
	Type string `yaml:"type,omitempty" json:"type,omitempty"`
}

// AMQPBinding ties an exchange+routing-key pattern to a queue, mirroring a
// real broker's Exchange.Bind/Queue.Bind topology. See AMQPConfig.Bindings.
type AMQPBinding struct {
	Exchange          string `yaml:"exchange" json:"exchange"`
	RoutingKeyPattern string `yaml:"routing_key_pattern,omitempty" json:"routing_key_pattern,omitempty"`
	Queue             string `yaml:"queue" json:"queue"`
}

type AMQPMock struct {
	ID         string `yaml:"id" json:"id"`
	Source     string `yaml:"-" json:"source,omitempty"`
	Exchange   string `yaml:"exchange,omitempty" json:"exchange,omitempty"`
	RoutingKey string `yaml:"routing_key,omitempty" json:"routing_key,omitempty"`
	// Queue matches a mock against a queue routed to by AMQPConfig.Bindings
	// instead of directly by Exchange/RoutingKey above. Only used when
	// Bindings is non-empty; ignored (and Exchange/RoutingKey used instead)
	// otherwise.
	Queue    string          `yaml:"queue,omitempty" json:"queue,omitempty"`
	Response *AMQPResponse   `yaml:"response,omitempty" json:"response,omitempty"`
	Delay    Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type AMQPResponse struct {
	Exchange   string `yaml:"exchange,omitempty" json:"exchange,omitempty"`
	RoutingKey string `yaml:"routing_key,omitempty" json:"routing_key,omitempty"`
	Body       string `yaml:"body" json:"body"`
}

type ReceivedAMQPMessage struct {
	ID         string `json:"id"`
	Exchange   string `json:"exchange"`
	RoutingKey string `json:"routing_key"`
	Body       string `json:"body"`
	Timestamp  string `json:"timestamp"`
}

// ---------------------------------------------------------------------------
// Kafka
// ---------------------------------------------------------------------------

type KafkaConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// AsyncAPI, if set, points to a local AsyncAPI 2.x/3.x document (resolved
	// relative to this config file's own directory); its Kafka
	// channels/operations are generated into mocks at load time and layered
	// underneath Mocks below (a matching "id" overrides, anything else is
	// appended). See HTTPConfig.OpenAPI for the same mechanism applied to
	// HTTP.
	AsyncAPI string      `yaml:"asyncapi,omitempty" json:"asyncapi,omitempty"`
	Mocks    []KafkaMock `yaml:"mocks" json:"mocks"`
}

type KafkaMock struct {
	ID      string          `yaml:"id" json:"id"`
	Source  string          `yaml:"-" json:"source,omitempty"`
	Topic   string          `yaml:"topic" json:"topic"`
	Records []KafkaRecord   `yaml:"records" json:"records"`
	Delay   Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State   *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type KafkaRecord struct {
	Key     string            `yaml:"key,omitempty" json:"key,omitempty"`
	Value   string            `yaml:"value" json:"value"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type ProducedKafkaMessage struct {
	ID        string `json:"id"`
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Timestamp string `json:"timestamp"`
}

// ---------------------------------------------------------------------------
// LDAP
// ---------------------------------------------------------------------------

type LDAPConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	Port    int  `yaml:"port" json:"port"`
	// ProtocolVersion pins the server to a single LDAP dialect. Currently
	// only "v3" (today's default, also used when empty) is implemented;
	// LDAPv2 is a legacy, largely-obsolete dialect and is not yet supported
	// — setting "v2" fails config validation with a clear error rather than
	// starting a server that cannot actually speak it.
	ProtocolVersion string `yaml:"protocol_version,omitempty" json:"protocol_version,omitempty"`
	// Users lists bind credentials the server will enforce. When empty
	// (default), every bind request succeeds regardless of DN/password,
	// unchanged from today's behavior. When set, a bind only succeeds for
	// a matching username+password pair (wrong credentials get a real
	// bindResponse with invalidCredentials), and search requests are only
	// served to bound connections — restricted to AllowedMockIDs when that
	// user's list is non-empty, or unrestricted (today's behavior) when it
	// is empty.
	Users []LDAPUser `yaml:"users,omitempty" json:"users,omitempty"`
	Mocks []LDAPMock `yaml:"mocks" json:"mocks"`
}

type LDAPUser struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
	// AllowedMockIDs restricts this user's search results to mocks with a
	// matching ID. Omit/empty to allow this user to see all search mocks.
	AllowedMockIDs []string `yaml:"allowed_mock_ids,omitempty" json:"allowed_mock_ids,omitempty"`
}

type LDAPMock struct {
	ID         string              `yaml:"id" json:"id"`
	Source     string              `yaml:"-" json:"source,omitempty"`
	BaseDN     string              `yaml:"base_dn" json:"base_dn"`
	Filter     string              `yaml:"filter,omitempty" json:"filter,omitempty"`
	Attributes map[string][]string `yaml:"attributes" json:"attributes"`
	Delay      Duration            `yaml:"delay,omitempty" json:"delay,omitempty"`
	State      *StateCondition     `yaml:"state,omitempty" json:"state,omitempty"`
}

// ---------------------------------------------------------------------------
// IMAP
// ---------------------------------------------------------------------------

type IMAPConfig struct {
	Enabled   bool          `yaml:"enabled" json:"enabled"`
	Port      int           `yaml:"port" json:"port"`
	Users     []IMAPUser    `yaml:"users,omitempty" json:"users,omitempty"`
	Mailboxes []IMAPMailbox `yaml:"mailboxes" json:"mailboxes"`
}

type IMAPUser struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

type IMAPMailbox struct {
	ID       string        `yaml:"id" json:"id"`
	Source   string        `yaml:"-" json:"source,omitempty"`
	Name     string        `yaml:"name" json:"name"`
	Messages []IMAPMessage `yaml:"messages" json:"messages"`
}

type IMAPMessage struct {
	SeqNum  int      `yaml:"seq_num" json:"seq_num"`
	UID     uint32   `yaml:"uid,omitempty" json:"uid,omitempty"`
	From    string   `yaml:"from" json:"from"`
	To      string   `yaml:"to" json:"to"`
	Subject string   `yaml:"subject" json:"subject"`
	Body    string   `yaml:"body" json:"body"`
	Flags   []string `yaml:"flags,omitempty" json:"flags,omitempty"`
	Date    string   `yaml:"date,omitempty" json:"date,omitempty"`
}

// ---------------------------------------------------------------------------
// FTP
// ---------------------------------------------------------------------------

type FTPConfig struct {
	Enabled          bool `yaml:"enabled" json:"enabled"`
	Port             int  `yaml:"port" json:"port"`
	PassivePortStart int  `yaml:"passive_port_start,omitempty" json:"passive_port_start,omitempty"`
	// Users lists login credentials the server will enforce. When empty
	// (default), USER/PASS always succeeds regardless of value, unchanged
	// from today's behavior. When set, PASS only succeeds for a matching
	// username+password pair (wrong credentials get "530 Login
	// incorrect"), and file-access commands (LIST/NLST/RETR/STOR/DELE/SIZE)
	// require a successful login first — restricted to AllowedFiles when
	// that user's list is non-empty, or unrestricted (today's behavior)
	// when it is empty.
	Users []FTPUser `yaml:"users,omitempty" json:"users,omitempty"`
	Files []FTPFile `yaml:"files" json:"files"`
}

type FTPUser struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
	// AllowedFiles restricts this user's visible/accessible files to
	// entries with a matching ID. Omit/empty to allow this user to access
	// all files.
	AllowedFiles []string `yaml:"allowed_files,omitempty" json:"allowed_files,omitempty"`
}

type FTPFile struct {
	ID          string `yaml:"id" json:"id"`
	Source      string `yaml:"-" json:"source,omitempty"`
	Path        string `yaml:"path" json:"path"`
	Content     string `yaml:"content" json:"content"`
	Permissions string `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	Size        int64  `yaml:"size,omitempty" json:"size,omitempty"`
}

// ---------------------------------------------------------------------------
// Memcached
// ---------------------------------------------------------------------------

type MemcachedConfig struct {
	Enabled bool            `yaml:"enabled" json:"enabled"`
	Port    int             `yaml:"port" json:"port"`
	Mocks   []MemcachedMock `yaml:"mocks" json:"mocks"`
}

type MemcachedMock struct {
	ID       string            `yaml:"id" json:"id"`
	Source   string            `yaml:"-" json:"source,omitempty"`
	Command  string            `yaml:"command" json:"command"`
	Key      string            `yaml:"key,omitempty" json:"key,omitempty"`
	Response MemcachedResponse `yaml:"response" json:"response"`
	Delay    Duration          `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition   `yaml:"state,omitempty" json:"state,omitempty"`
}

type MemcachedResponse struct {
	Value  string `yaml:"value,omitempty" json:"value,omitempty"`
	Flags  uint32 `yaml:"flags,omitempty" json:"flags,omitempty"`
	Status string `yaml:"status,omitempty" json:"status,omitempty"`
}

// ---------------------------------------------------------------------------
// STOMP
// ---------------------------------------------------------------------------

type STOMPConfig struct {
	Enabled bool        `yaml:"enabled" json:"enabled"`
	Port    int         `yaml:"port" json:"port"`
	Mocks   []STOMPMock `yaml:"mocks" json:"mocks"`
}

type STOMPMock struct {
	ID          string          `yaml:"id" json:"id"`
	Source      string          `yaml:"-" json:"source,omitempty"`
	Destination string          `yaml:"destination" json:"destination"`
	Response    *STOMPResponse  `yaml:"response,omitempty" json:"response,omitempty"`
	Delay       Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State       *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type STOMPResponse struct {
	Destination string            `yaml:"destination,omitempty" json:"destination,omitempty"`
	Body        string            `yaml:"body" json:"body"`
	ContentType string            `yaml:"content_type,omitempty" json:"content_type,omitempty"`
	Headers     map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type ReceivedSTOMPMessage struct {
	ID          string            `json:"id"`
	Destination string            `json:"destination"`
	Body        string            `json:"body"`
	Headers     map[string]string `json:"headers"`
	Timestamp   string            `json:"timestamp"`
}

// ---------------------------------------------------------------------------
// CoAP
// ---------------------------------------------------------------------------

type CoAPConfig struct {
	Enabled bool       `yaml:"enabled" json:"enabled"`
	Port    int        `yaml:"port" json:"port"`
	Mocks   []CoAPMock `yaml:"mocks" json:"mocks"`
}

type CoAPMock struct {
	ID        string `yaml:"id" json:"id"`
	Source    string `yaml:"-" json:"source,omitempty"`
	Method    string `yaml:"method" json:"method"`
	Path      string `yaml:"path" json:"path"`
	PathRegex string `yaml:"path_regex,omitempty" json:"path_regex,omitempty"`
	// PathPrefix: see HTTPRequest.PathPrefix (set by the pack merge only).
	PathPrefix string          `yaml:"-" json:"path_prefix,omitempty"`
	Response   CoAPResponse    `yaml:"response" json:"response"`
	Delay      Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State      *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type CoAPResponse struct {
	Code          string `yaml:"code" json:"code"`
	Payload       string `yaml:"payload,omitempty" json:"payload,omitempty"`
	ContentFormat int    `yaml:"content_format,omitempty" json:"content_format,omitempty"`
}

// ---------------------------------------------------------------------------
// SIP
// ---------------------------------------------------------------------------

type SIPConfig struct {
	Enabled bool      `yaml:"enabled" json:"enabled"`
	Port    int       `yaml:"port" json:"port"`
	Mocks   []SIPMock `yaml:"mocks" json:"mocks"`
}

type SIPMock struct {
	ID       string          `yaml:"id" json:"id"`
	Source   string          `yaml:"-" json:"source,omitempty"`
	Method   string          `yaml:"method" json:"method"`
	URI      string          `yaml:"uri,omitempty" json:"uri,omitempty"`
	URIRegex string          `yaml:"uri_regex,omitempty" json:"uri_regex,omitempty"`
	Response SIPResponse     `yaml:"response" json:"response"`
	Delay    Duration        `yaml:"delay,omitempty" json:"delay,omitempty"`
	State    *StateCondition `yaml:"state,omitempty" json:"state,omitempty"`
}

type SIPResponse struct {
	Status  int               `yaml:"status" json:"status"`
	Reason  string            `yaml:"reason,omitempty" json:"reason,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body    string            `yaml:"body,omitempty" json:"body,omitempty"`
}

// ---------------------------------------------------------------------------
// Scenarios & Fault injection
// ---------------------------------------------------------------------------

// Scenario is a named set of mock patches that can be activated/deactivated
// at runtime via the management API. Dependency teams ship these alongside
// their preset configs to let consuming teams toggle error states, latency,
// and other failure modes deterministically.
type Scenario struct {
	ID          string          `yaml:"id" json:"id"`
	Source      string          `yaml:"-" json:"source,omitempty"`
	Name        string          `yaml:"name" json:"name"`
	Description string          `yaml:"description" json:"description"`
	Patches     []MockPatch     `yaml:"patches" json:"patches"`
	Faults      *ProtocolFaults `yaml:"faults,omitempty" json:"faults,omitempty"`
}

// MockPatch overrides specific response fields for a named mock when a
// scenario is active. Only non-zero/non-nil fields are applied.
type MockPatch struct {
	MockID   string            `yaml:"mock_id" json:"mock_id"`
	Status   int               `yaml:"status,omitempty" json:"status,omitempty"`
	Headers  map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body     string            `yaml:"body,omitempty" json:"body,omitempty"`
	Delay    *Duration         `yaml:"delay,omitempty" json:"delay,omitempty"`
	Disabled bool              `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

// ---------------------------------------------------------------------------
// Per-protocol fault types
// ---------------------------------------------------------------------------

type DNSFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Rcode     string   `yaml:"rcode,omitempty" json:"rcode,omitempty"` // NXDOMAIN|SERVFAIL|REFUSED|NOTIMP|FORMERR or a number 1-15 (default SERVFAIL)
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type GRPCFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Code      string   `yaml:"code,omitempty" json:"code,omitempty"` // gRPC status code: UNAVAILABLE|NOT_FOUND|DEADLINE_EXCEEDED|PERMISSION_DENIED|RESOURCE_EXHAUSTED|INTERNAL or a number 1-16 (default UNAVAILABLE)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type HTTPFault struct {
	Delay      Duration          `yaml:"delay,omitempty" json:"delay,omitempty"`
	DelayRange *DelayRange       `yaml:"delay_range,omitempty" json:"delay_range,omitempty"`
	Status     int               `yaml:"status,omitempty" json:"status,omitempty"` // HTTP status code (default 503 when non-zero status/body is set)
	Body       string            `yaml:"body,omitempty" json:"body,omitempty"`
	Headers    map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"` // Extra response headers (e.g. Retry-After)
	ErrorRate  float64           `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
	// Abort closes the connection immediately with a TCP reset — no response is sent.
	Abort bool `yaml:"abort,omitempty" json:"abort,omitempty"`
	// TruncateBody sends only the first N bytes of the response body then abruptly
	// closes the connection, simulating a mid-transfer server crash.
	TruncateBody int `yaml:"truncate_body,omitempty" json:"truncate_body,omitempty"`
	// RateLimit, if set, returns OverLimitStatus once RequestsPerSecond is
	// exceeded, simulating an API throttling clients.
	RateLimit *RateLimitFault `yaml:"rate_limit,omitempty" json:"rate_limit,omitempty"`
}

type WebSocketFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	CloseCode int      `yaml:"close_code,omitempty" json:"close_code,omitempty"` // WS close code (default 1011)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type TCPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Response  string   `yaml:"response,omitempty" json:"response,omitempty"` // bytes to send before closing (default: just close)
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type RedisFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Error     string   `yaml:"error,omitempty" json:"error,omitempty"` // Redis error string, e.g. "LOADING" (default "ERR fault injected")
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type MQTTFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
	// When injected: response publish is silently dropped
}

type NATSFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
	// When injected: the mock response/reply is silently dropped.
}

type SMTPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Code      int      `yaml:"code,omitempty" json:"code,omitempty"` // SMTP error code: 421|450|550 (default 421)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type SNMPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type AMQPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
	// When injected: delivery silently dropped
}

type KafkaFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ErrorCode int16    `yaml:"error_code,omitempty" json:"error_code,omitempty"` // Kafka error code: 3=UNKNOWN_TOPIC|5=LEADER_NOT_AVAILABLE|7=REQUEST_TIMED_OUT (default 5)
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type LDAPFault struct {
	Delay      Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ResultCode int      `yaml:"result_code,omitempty" json:"result_code,omitempty"` // LDAP result code: 32=NO_SUCH_OBJECT|49=INVALID_CREDENTIALS|50=INSUFFICIENT_ACCESS|52=UNAVAILABLE (default 52)
	Message    string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate  float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type IMAPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Response  string   `yaml:"response,omitempty" json:"response,omitempty"` // NO|BAD|BYE (default NO)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type FTPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Code      int      `yaml:"code,omitempty" json:"code,omitempty"` // FTP error code: 421|530|550 (default 421)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type MemcachedFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	ErrorType string   `yaml:"error_type,omitempty" json:"error_type,omitempty"` // SERVER_ERROR|CLIENT_ERROR (default SERVER_ERROR)
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type STOMPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Message   string   `yaml:"message,omitempty" json:"message,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type CoAPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Code      string   `yaml:"code,omitempty" json:"code,omitempty"` // CoAP code: "4.01"|"4.03"|"4.04"|"5.00"|"5.03" (default "5.00")
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

type SIPFault struct {
	Delay     Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	Status    int      `yaml:"status,omitempty" json:"status,omitempty"` // SIP status: 404|408|486|503 (default 503)
	Reason    string   `yaml:"reason,omitempty" json:"reason,omitempty"`
	ErrorRate float64  `yaml:"error_rate,omitempty" json:"error_rate,omitempty"`
}

// ProtocolFaults holds optional fault configs for each protocol.
// Only non-nil fields are active.
type ProtocolFaults struct {
	HTTP      *HTTPFault      `yaml:"http,omitempty" json:"http,omitempty"`
	GraphQL   *HTTPFault      `yaml:"graphql,omitempty" json:"graphql,omitempty"`
	WebSocket *WebSocketFault `yaml:"websocket,omitempty" json:"websocket,omitempty"`
	GRPC      *GRPCFault      `yaml:"grpc,omitempty" json:"grpc,omitempty"`
	TCP       *TCPFault       `yaml:"tcp,omitempty" json:"tcp,omitempty"`
	Redis     *RedisFault     `yaml:"redis,omitempty" json:"redis,omitempty"`
	MQTT      *MQTTFault      `yaml:"mqtt,omitempty" json:"mqtt,omitempty"`
	NATS      *NATSFault      `yaml:"nats,omitempty" json:"nats,omitempty"`
	SMTP      *SMTPFault      `yaml:"smtp,omitempty" json:"smtp,omitempty"`
	SNMP      *SNMPFault      `yaml:"snmp,omitempty" json:"snmp,omitempty"`
	DNS       *DNSFault       `yaml:"dns,omitempty" json:"dns,omitempty"`
	AMQP      *AMQPFault      `yaml:"amqp,omitempty" json:"amqp,omitempty"`
	Kafka     *KafkaFault     `yaml:"kafka,omitempty" json:"kafka,omitempty"`
	LDAP      *LDAPFault      `yaml:"ldap,omitempty" json:"ldap,omitempty"`
	IMAP      *IMAPFault      `yaml:"imap,omitempty" json:"imap,omitempty"`
	FTP       *FTPFault       `yaml:"ftp,omitempty" json:"ftp,omitempty"`
	Memcached *MemcachedFault `yaml:"memcached,omitempty" json:"memcached,omitempty"`
	STOMP     *STOMPFault     `yaml:"stomp,omitempty" json:"stomp,omitempty"`
	CoAP      *CoAPFault      `yaml:"coap,omitempty" json:"coap,omitempty"`
	SIP       *SIPFault       `yaml:"sip,omitempty" json:"sip,omitempty"`
}

// Duration is a yaml-decodable time.Duration.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalText(text []byte) error {
	dur, err := time.ParseDuration(string(text))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", string(text), err)
	}
	d.Duration = dur
	return nil
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	dur, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	d.Duration = dur
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" || s == "0s" {
		d.Duration = 0
		return nil
	}
	return d.UnmarshalText([]byte(s))
}

func (d Duration) MarshalYAML() (interface{}, error) {
	return d.String(), nil
}

// ---------------------------------------------------------------------------
// Defaults & Loading
// ---------------------------------------------------------------------------

func defaults() Config {
	return Config{
		Mockly: MocklyConfig{
			UI:  UIConfig{Enabled: true},
			API: APIConfig{Port: 9091},
		},
	}
}

// Defaults returns a Config pre-populated with Mockly's baseline defaults
// (management API/UI ports) and no protocols enabled. Useful for building a
// new config programmatically (e.g. `mockly generate`) without duplicating
// those values.
func Defaults() Config {
	return defaults()
}

// ResolvedFiles returns the main config file at path plus every file that
// Load(path) would merge into it — directory-mode auto-included siblings
// and the main file's own explicit Include globs — in the same order Load
// processes them. It does not re-resolve an included file's own Include
// field (Load ignores those too; see mergeIncludedConfig). Intended for
// callers that need to know which files to watch for changes (e.g. the
// `start --watch` hot-reload flag) without duplicating Load's merge logic.
func ResolvedFiles(path string) ([]string, error) {
	mainPath, autoIncludes, err := resolveConfigPath(path)
	if err != nil {
		return nil, err
	}

	cfg, err := loadFile(mainPath, loadOptions{})
	if err != nil {
		return nil, err
	}

	mainAbs, err := filepath.Abs(mainPath)
	if err != nil {
		mainAbs = mainPath
	}
	files := []string{mainPath}
	seen := map[string]bool{mainAbs: true}

	baseDir := filepath.Dir(mainPath)
	patterns := append(append([]string{}, autoIncludes...), cfg.Include...)
	for _, pattern := range patterns {
		full := pattern
		if !filepath.IsAbs(full) {
			full = filepath.Join(baseDir, pattern)
		}
		matches, err := filepath.Glob(full)
		if err != nil {
			return nil, fmt.Errorf("include %q: %w", pattern, err)
		}
		sort.Strings(matches)
		for _, m := range matches {
			abs, err := filepath.Abs(m)
			if err != nil {
				abs = m
			}
			if seen[abs] {
				continue
			}
			seen[abs] = true
			files = append(files, m)
		}
	}
	return files, nil
}

// Load reads and parses a YAML config file (or a directory — see below).
// Missing file returns defaults.
//
// If path is a directory, it must contain a "mockly.yaml" file (the main
// config); every other *.yaml/*.yml file directly inside that same
// directory is automatically merged in, in filename order, exactly as if
// each had been listed under the main file's Include field. This is the
// zero-configuration way to split a mock set across one file per service:
// `mockly start -c ./mocks/` with `./mocks/mockly.yaml` (ports/protocol
// enablement) alongside `./mocks/orders.yaml`, `./mocks/users.yaml`, etc.
//
// Either way, the resolved main file's own Include field (explicit glob
// patterns, resolved relative to the main file's directory) is merged in
// afterward. See mergeIncludedConfig for the exact per-protocol merge rule.
func Load(path string) (*Config, error) {
	return load(path, loadOptions{})
}

// LoadSandboxed loads a config from untrusted content — a downloaded mock
// pack — the same way Load does, except that:
//
//   - "${NAME}" references never read OS environment variables (only the
//     file's own "vars:" map and ":-default" fallbacks), so a pack can't
//     copy a secret from the user's environment into, say, a webhook body;
//   - include patterns must be relative and stay inside the config's own
//     directory.
//
// Body-file references are already confined to the config's directory by
// Load itself.
func LoadSandboxed(path string) (*Config, error) {
	return load(path, loadOptions{sandboxed: true})
}

// Sources lists what a config was loaded from on disk, as collected by
// LoadWithSources while loading it.
type Sources struct {
	// Files are the YAML files read, in load order: the main config (listed
	// even when it does not exist — a missing config loads as defaults) and
	// every file merged in through directory mode or include:.
	Files []string
	// BodyFiles are the files HTTP mocks reference with body.file (also
	// inside sequence:), as absolute paths. Their content is read on every
	// request, not at load time; the load only requires them to exist.
	BodyFiles []string
	// BodyDirs are the directories HTTP mocks reference with body.dir, as
	// absolute paths. Each is walked at load time, one mock per file found.
	BodyDirs []string
}

// addBodies records the body.file/body.dir references of mocks, which were
// read from a config file in baseDir. References that do not resolve are
// skipped: the load itself reports them.
func (s *Sources) addBodies(mocks []HTTPMock, baseDir string) {
	add := func(to *[]string, raw string) {
		if raw == "" {
			return
		}
		if abs, err := resolveBodyPath(raw, baseDir, true); err == nil {
			*to = append(*to, abs)
		}
	}
	for _, m := range mocks {
		add(&s.BodyDirs, m.Response.Body.Dir)
		add(&s.BodyFiles, m.Response.Body.File)
		for _, r := range m.Sequence {
			add(&s.BodyFiles, r.Body.File)
		}
	}
}

// LoadWithSources is Load that also reports what the config was loaded
// from, for callers that watch those files for changes (`start --watch`).
// When the load fails, the sources collected up to the failure are still
// returned, next to the error and a nil config.
func LoadWithSources(path string) (*Config, *Sources, error) {
	src := &Sources{}
	cfg, err := load(path, loadOptions{sources: src})
	return cfg, src, err
}

// loadOptions controls how config files are read; see LoadSandboxed.
type loadOptions struct {
	sandboxed bool
	// sources, when set, collects what is read; see LoadWithSources.
	sources *Sources
}

func load(path string, opts loadOptions) (*Config, error) {
	mainPath, autoIncludes, err := resolveConfigPath(path)
	if err != nil {
		return nil, err
	}

	cfg, err := loadFile(mainPath, opts)
	if err != nil {
		return nil, err
	}

	mainAbs, err := filepath.Abs(mainPath)
	if err != nil {
		mainAbs = mainPath
	}
	patterns := append(append([]string{}, autoIncludes...), cfg.Include...)
	if err := mergeIncludes(cfg, filepath.Dir(mainPath), mainAbs, patterns, opts); err != nil {
		return nil, err
	}
	return cfg, nil
}

// resolveConfigPath inspects path and, if it names a directory, returns the
// required "mockly.yaml" inside it plus the sorted list of every other
// *.yaml/*.yml file directly in that directory (to be auto-included). For
// anything else (a file, or a path that doesn't exist yet — preserving
// Load's existing "missing file = defaults" behavior) it's returned as-is
// with no auto-includes.
func resolveConfigPath(path string) (mainPath string, autoIncludes []string, err error) {
	info, statErr := os.Stat(path)
	if statErr != nil || !info.IsDir() {
		return path, nil, nil
	}

	mainPath = filepath.Join(path, "mockly.yaml")
	if _, err := os.Stat(mainPath); err != nil {
		return "", nil, fmt.Errorf("config directory %q: no mockly.yaml found (directory mode requires a mockly.yaml alongside any additional *.yaml mock files)", path)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return "", nil, fmt.Errorf("reading config directory %q: %w", path, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "mockly.yaml" {
			continue
		}
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		autoIncludes = append(autoIncludes, name)
	}
	sort.Strings(autoIncludes)
	return mainPath, autoIncludes, nil
}

// loadFile is Load's original single-file logic (read, expand vars, parse,
// apply defaults), factored out so it can also be used to parse each
// included file the same way the main file is parsed.
func loadFile(path string, opts loadOptions) (*Config, error) {
	cfg := defaults()

	if opts.sources != nil {
		opts.sources.Files = append(opts.sources.Files, path)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is user-supplied config file, intentional
	if err != nil {
		if os.IsNotExist(err) {
			return &cfg, nil
		}
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	}

	data, err = expandVars(data, extractVars(data), !opts.sandboxed)
	if err != nil {
		return nil, fmt.Errorf("expanding env vars in config %q: %w", path, err)
	}

	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config %q: %w", path, err)
	}
	cfg.unknownKeys = findUnknownKeys(data, path)

	ApplyDefaults(&cfg)

	if cfg.Protocols.HTTP != nil {
		if opts.sources != nil {
			opts.sources.addBodies(cfg.Protocols.HTTP.Mocks, filepath.Dir(path))
		}
		expanded, err := ExpandHTTPMocks(cfg.Protocols.HTTP.Mocks, filepath.Dir(path), true)
		if err != nil {
			return nil, fmt.Errorf("parsing config %q: %w", path, err)
		}
		cfg.Protocols.HTTP.Mocks = expanded
	}

	return &cfg, nil
}

// mergeIncludes resolves each glob pattern relative to baseDir, loads every
// matched file (skipping the main file itself and any file already merged,
// so a pattern that happens to also match the main config is a no-op
// rather than double-merging it), and folds each one into cfg in turn.
func mergeIncludes(cfg *Config, baseDir, mainAbs string, patterns []string, opts loadOptions) error {
	seen := map[string]bool{mainAbs: true}
	for _, pattern := range patterns {
		if opts.sandboxed && (filepath.IsAbs(pattern) || strings.Contains(pattern, "..")) {
			return fmt.Errorf("include %q: must be a relative path inside the config's directory", pattern)
		}
		full := pattern
		if !filepath.IsAbs(full) {
			full = filepath.Join(baseDir, pattern)
		}
		matches, err := filepath.Glob(full)
		if err != nil {
			return fmt.Errorf("include %q: %w", pattern, err)
		}
		if len(matches) == 0 {
			return fmt.Errorf("include %q: no files matched", pattern)
		}
		sort.Strings(matches)
		for _, m := range matches {
			abs, err := filepath.Abs(m)
			if err != nil {
				abs = m
			}
			if seen[abs] {
				continue
			}
			seen[abs] = true

			inc, err := loadFile(m, opts)
			if err != nil {
				return fmt.Errorf("include %q: %w", m, err)
			}
			// packs: belongs to the project, not to one of its files:
			// mockly.lock sits next to the top-level config, `mockly fetch
			// --save` edits that file, and the order of the list decides
			// which pack wins. A list in an included file used to be
			// dropped without a word — and with it every mock of those
			// packs, and the --frozen-lockfile check.
			if len(inc.Packs) > 0 {
				return fmt.Errorf("include %q: it declares packs:, which is only allowed in the top-level config (%s) — declare packs in the top-level config: move the %d entr%s there",
					m, mainAbs, len(inc.Packs), map[bool]string{true: "y", false: "ies"}[len(inc.Packs) == 1])
			}
			mergeIncludedConfig(cfg, inc)
			cfg.unknownKeys = append(cfg.unknownKeys, inc.unknownKeys...)
		}
	}
	return nil
}

// mergeIncludedConfig folds inc's protocol mocks and scenarios into base.
// For each protocol: if base doesn't already have that protocol configured,
// inc's whole section (port, enabled, mocks, everything) is adopted as-is;
// otherwise only inc's mocks are merged into base's existing section,
// overriding an existing mock with the same ID (same "layer by ID"
// convention used for OpenAPI/AsyncAPI/.proto-derived mocks — see
// HTTPConfig.OpenAPI) and appending anything else. This keeps exactly one
// place (the file that first configures a protocol) authoritative for its
// port/enabled/etc, while still letting any number of files contribute
// mocks to it.
func mergeIncludedConfig(base, inc *Config) {
	base.Scenarios = append(base.Scenarios, inc.Scenarios...)

	if inc.Protocols.HTTP != nil {
		if base.Protocols.HTTP == nil {
			base.Protocols.HTTP = inc.Protocols.HTTP
		} else {
			base.Protocols.HTTP.Mocks = mergeByID(base.Protocols.HTTP.Mocks, inc.Protocols.HTTP.Mocks, func(m HTTPMock) string { return m.ID })
		}
	}
	if inc.Protocols.WebSocket != nil {
		if base.Protocols.WebSocket == nil {
			base.Protocols.WebSocket = inc.Protocols.WebSocket
		} else {
			base.Protocols.WebSocket.Mocks = mergeByID(base.Protocols.WebSocket.Mocks, inc.Protocols.WebSocket.Mocks, func(m WebSocketMock) string { return m.ID })
		}
	}
	if inc.Protocols.GRPC != nil {
		if base.Protocols.GRPC == nil {
			base.Protocols.GRPC = inc.Protocols.GRPC
		} else {
			base.Protocols.GRPC.Services = append(base.Protocols.GRPC.Services, inc.Protocols.GRPC.Services...)
		}
	}
	if inc.Protocols.GraphQL != nil {
		if base.Protocols.GraphQL == nil {
			base.Protocols.GraphQL = inc.Protocols.GraphQL
		} else {
			base.Protocols.GraphQL.Mocks = mergeByID(base.Protocols.GraphQL.Mocks, inc.Protocols.GraphQL.Mocks, func(m GraphQLMock) string { return m.ID })
		}
	}
	if inc.Protocols.TCP != nil {
		if base.Protocols.TCP == nil {
			base.Protocols.TCP = inc.Protocols.TCP
		} else {
			base.Protocols.TCP.Mocks = mergeByID(base.Protocols.TCP.Mocks, inc.Protocols.TCP.Mocks, func(m TCPMock) string { return m.ID })
		}
	}
	if inc.Protocols.Redis != nil {
		if base.Protocols.Redis == nil {
			base.Protocols.Redis = inc.Protocols.Redis
		} else {
			base.Protocols.Redis.Mocks = mergeByID(base.Protocols.Redis.Mocks, inc.Protocols.Redis.Mocks, func(m RedisMock) string { return m.ID })
		}
	}
	if inc.Protocols.SMTP != nil {
		if base.Protocols.SMTP == nil {
			base.Protocols.SMTP = inc.Protocols.SMTP
		} else {
			base.Protocols.SMTP.Rules = mergeByID(base.Protocols.SMTP.Rules, inc.Protocols.SMTP.Rules, func(m SMTPRule) string { return m.ID })
		}
	}
	if inc.Protocols.MQTT != nil {
		if base.Protocols.MQTT == nil {
			base.Protocols.MQTT = inc.Protocols.MQTT
		} else {
			base.Protocols.MQTT.Mocks = mergeByID(base.Protocols.MQTT.Mocks, inc.Protocols.MQTT.Mocks, func(m MQTTMock) string { return m.ID })
		}
	}
	if inc.Protocols.NATS != nil {
		if base.Protocols.NATS == nil {
			base.Protocols.NATS = inc.Protocols.NATS
		} else {
			base.Protocols.NATS.Mocks = mergeByID(base.Protocols.NATS.Mocks, inc.Protocols.NATS.Mocks, func(m NATSMock) string { return m.ID })
		}
	}
	if inc.Protocols.SNMP != nil {
		if base.Protocols.SNMP == nil {
			base.Protocols.SNMP = inc.Protocols.SNMP
		} else {
			base.Protocols.SNMP.Mocks = mergeByID(base.Protocols.SNMP.Mocks, inc.Protocols.SNMP.Mocks, func(m SNMPMock) string { return m.ID })
			base.Protocols.SNMP.Traps = mergeByID(base.Protocols.SNMP.Traps, inc.Protocols.SNMP.Traps, func(t SNMPTrap) string { return t.ID })
		}
	}
	if inc.Protocols.DNS != nil {
		if base.Protocols.DNS == nil {
			base.Protocols.DNS = inc.Protocols.DNS
		} else {
			base.Protocols.DNS.Mocks = mergeByID(base.Protocols.DNS.Mocks, inc.Protocols.DNS.Mocks, func(m DNSMock) string { return m.ID })
		}
	}
	if inc.Protocols.AMQP != nil {
		if base.Protocols.AMQP == nil {
			base.Protocols.AMQP = inc.Protocols.AMQP
		} else {
			base.Protocols.AMQP.Mocks = mergeByID(base.Protocols.AMQP.Mocks, inc.Protocols.AMQP.Mocks, func(m AMQPMock) string { return m.ID })
			base.Protocols.AMQP.Exchanges = append(base.Protocols.AMQP.Exchanges, inc.Protocols.AMQP.Exchanges...)
			base.Protocols.AMQP.Bindings = append(base.Protocols.AMQP.Bindings, inc.Protocols.AMQP.Bindings...)
		}
	}
	if inc.Protocols.Kafka != nil {
		if base.Protocols.Kafka == nil {
			base.Protocols.Kafka = inc.Protocols.Kafka
		} else {
			base.Protocols.Kafka.Mocks = mergeByID(base.Protocols.Kafka.Mocks, inc.Protocols.Kafka.Mocks, func(m KafkaMock) string { return m.ID })
		}
	}
	if inc.Protocols.LDAP != nil {
		if base.Protocols.LDAP == nil {
			base.Protocols.LDAP = inc.Protocols.LDAP
		} else {
			base.Protocols.LDAP.Mocks = mergeByID(base.Protocols.LDAP.Mocks, inc.Protocols.LDAP.Mocks, func(m LDAPMock) string { return m.ID })
			base.Protocols.LDAP.Users = append(base.Protocols.LDAP.Users, inc.Protocols.LDAP.Users...)
		}
	}
	if inc.Protocols.IMAP != nil {
		if base.Protocols.IMAP == nil {
			base.Protocols.IMAP = inc.Protocols.IMAP
		} else {
			base.Protocols.IMAP.Mailboxes = mergeByID(base.Protocols.IMAP.Mailboxes, inc.Protocols.IMAP.Mailboxes, func(m IMAPMailbox) string { return m.ID })
			base.Protocols.IMAP.Users = append(base.Protocols.IMAP.Users, inc.Protocols.IMAP.Users...)
		}
	}
	if inc.Protocols.FTP != nil {
		if base.Protocols.FTP == nil {
			base.Protocols.FTP = inc.Protocols.FTP
		} else {
			base.Protocols.FTP.Files = mergeByID(base.Protocols.FTP.Files, inc.Protocols.FTP.Files, func(f FTPFile) string { return f.ID })
			base.Protocols.FTP.Users = append(base.Protocols.FTP.Users, inc.Protocols.FTP.Users...)
		}
	}
	if inc.Protocols.Memcached != nil {
		if base.Protocols.Memcached == nil {
			base.Protocols.Memcached = inc.Protocols.Memcached
		} else {
			base.Protocols.Memcached.Mocks = mergeByID(base.Protocols.Memcached.Mocks, inc.Protocols.Memcached.Mocks, func(m MemcachedMock) string { return m.ID })
		}
	}
	if inc.Protocols.STOMP != nil {
		if base.Protocols.STOMP == nil {
			base.Protocols.STOMP = inc.Protocols.STOMP
		} else {
			base.Protocols.STOMP.Mocks = mergeByID(base.Protocols.STOMP.Mocks, inc.Protocols.STOMP.Mocks, func(m STOMPMock) string { return m.ID })
		}
	}
	if inc.Protocols.CoAP != nil {
		if base.Protocols.CoAP == nil {
			base.Protocols.CoAP = inc.Protocols.CoAP
		} else {
			base.Protocols.CoAP.Mocks = mergeByID(base.Protocols.CoAP.Mocks, inc.Protocols.CoAP.Mocks, func(m CoAPMock) string { return m.ID })
		}
	}
	if inc.Protocols.SIP != nil {
		if base.Protocols.SIP == nil {
			base.Protocols.SIP = inc.Protocols.SIP
		} else {
			base.Protocols.SIP.Mocks = mergeByID(base.Protocols.SIP.Mocks, inc.Protocols.SIP.Mocks, func(m SIPMock) string { return m.ID })
		}
	}
}

// mergeByID layers included entries over base ones: an entry whose ID
// matches a base one overrides it in place (keeping the base ordering),
// and any other entry is appended after. Mirrors configgen's identically-
// named/shaped helper for layering generated mocks under hand-written
// ones; duplicated here rather than shared to avoid an import cycle
// (configgen already imports config).
func mergeByID[T any](base, included []T, idOf func(T) string) []T {
	if len(included) == 0 {
		return base
	}
	index := make(map[string]int, len(base))
	result := make([]T, len(base))
	copy(result, base)
	for i, m := range result {
		index[idOf(m)] = i
	}
	for _, m := range included {
		id := idOf(m)
		if idx, ok := index[id]; ok {
			result[idx] = m
		} else {
			index[id] = len(result)
			result = append(result, m)
		}
	}
	return result
}

// envVarPattern matches "${NAME}" and "${NAME:-default}" references in raw
// config bytes, prior to YAML parsing. NAME must look like a shell-style
// environment variable name; "default" may be empty or contain any
// characters except "}".
var envVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// extractVars does a best-effort, preliminary parse of the raw config bytes
// to read just the top-level "vars:" map, before "${...}" expansion and
// before the full Config struct is unmarshalled. This lets "vars:" entries
// be referenced anywhere else in the same file via "${NAME}"/"${NAME:-default}".
// If the document can't be parsed at this stage, extractVars returns nil and
// the real parse error surfaces later from the full yaml.Unmarshal in Load.
func extractVars(data []byte) map[string]string {
	var wrapper struct {
		Vars map[string]string `yaml:"vars"`
	}
	if err := yaml.Unmarshal(data, &wrapper); err != nil {
		return nil
	}
	return wrapper.Vars
}

// expandEnvVars substitutes "${VAR}"/"${VAR:-default}" references in raw
// config bytes using only OS environment variables (no "vars:" map). It
// exists for callers/tests that only care about env-var expansion.
func expandEnvVars(data []byte) ([]byte, error) {
	return expandVars(data, nil, true)
}

// expandVars substitutes "${NAME}"/"${NAME:-default}" references in raw
// config bytes with, in order of precedence: (1) an OS environment variable
// of the same name, (2) an entry in the "vars" map (parsed from the config's
// own top-level "vars:" section), (3) the inline ":-default" fallback. This
// lets a config reference a secret or per-environment value (e.g. a webhook
// signing key) without hardcoding it into a file that might be committed to
// source control, and lets a config parameterize repeated values (e.g. a
// realm name reused throughout a preset) in one place via "vars:".
//
// A missing, undefaulted reference ("${NAME}" with no ":-default", no
// matching env var, and no "vars" entry) is a hard error — config loading
// fails loudly rather than silently substituting an empty string, so a
// broken reference can't go unnoticed.
//
// useEnv false skips (1) entirely — used for untrusted configs (see
// LoadSandboxed).
func expandVars(data []byte, vars map[string]string, useEnv bool) ([]byte, error) {
	var missing []string
	result := envVarPattern.ReplaceAllFunc(data, func(match []byte) []byte {
		groups := envVarPattern.FindSubmatch(match)
		name := string(groups[1])
		hasDefault := len(groups[2]) > 0
		if useEnv {
			if val, ok := os.LookupEnv(name); ok {
				return []byte(val)
			}
		}
		if val, ok := vars[name]; ok {
			return []byte(val)
		}
		if hasDefault {
			return groups[3]
		}
		missing = append(missing, name)
		return match
	})
	if len(missing) > 0 {
		return nil, fmt.Errorf("undefined variable(s) referenced with no default: %s (use \"${VAR:-default}\", or add it to the config's \"vars:\" map)", strings.Join(missing, ", "))
	}
	return result, nil
}

// Save writes the config back to the given path as YAML.
func Save(path string, cfg *Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshalling config: %w", err)
	}
	return os.WriteFile(path, data, 0o600)
}

// ApplyDefaults fills in zero-value ports/fields across cfg with Mockly's
// documented per-protocol defaults, for any enabled protocol whose settings
// weren't explicitly set. Exported so callers that build a Config
// programmatically (e.g. the "generate" CLI commands) get the same
// defaulting behavior as loading a YAML file through Load.
func ApplyDefaults(cfg *Config) {
	if cfg.Mockly.API.Port == 0 {
		cfg.Mockly.API.Port = 9091
	}
	if cfg.Protocols.HTTP != nil && cfg.Protocols.HTTP.Port == 0 {
		cfg.Protocols.HTTP.Port = 8080
	}
	if cfg.Protocols.WebSocket != nil && cfg.Protocols.WebSocket.Port == 0 {
		cfg.Protocols.WebSocket.Port = 8081
	}
	if cfg.Protocols.GRPC != nil && cfg.Protocols.GRPC.Port == 0 {
		cfg.Protocols.GRPC.Port = 50051
	}
	if cfg.Protocols.GraphQL != nil {
		if cfg.Protocols.GraphQL.Port == 0 {
			cfg.Protocols.GraphQL.Port = 8082
		}
		if cfg.Protocols.GraphQL.Path == "" {
			cfg.Protocols.GraphQL.Path = "/graphql"
		}
	}
	if cfg.Protocols.TCP != nil && cfg.Protocols.TCP.Port == 0 {
		cfg.Protocols.TCP.Port = 8083
	}
	if cfg.Protocols.Redis != nil && cfg.Protocols.Redis.Port == 0 {
		cfg.Protocols.Redis.Port = 6379
	}
	if cfg.Protocols.SMTP != nil {
		if cfg.Protocols.SMTP.Port == 0 {
			cfg.Protocols.SMTP.Port = 2525
		}
		if cfg.Protocols.SMTP.Domain == "" {
			cfg.Protocols.SMTP.Domain = "mockly.local"
		}
		if cfg.Protocols.SMTP.MaxEmails == 0 {
			cfg.Protocols.SMTP.MaxEmails = 1000
		}
	}
	if cfg.Protocols.MQTT != nil && cfg.Protocols.MQTT.Port == 0 {
		cfg.Protocols.MQTT.Port = 1883
	}
	if cfg.Protocols.NATS != nil && cfg.Protocols.NATS.Port == 0 {
		cfg.Protocols.NATS.Port = 4222
	}
	if cfg.Protocols.SNMP != nil {
		if cfg.Protocols.SNMP.Port == 0 {
			cfg.Protocols.SNMP.Port = 1161
		}
		if cfg.Protocols.SNMP.Community == "" {
			cfg.Protocols.SNMP.Community = "public"
		}
	}
	if cfg.Protocols.DNS != nil && cfg.Protocols.DNS.Port == 0 {
		cfg.Protocols.DNS.Port = 5353
	}
	if cfg.Protocols.AMQP != nil && cfg.Protocols.AMQP.Port == 0 {
		cfg.Protocols.AMQP.Port = 5672
	}
	if cfg.Protocols.Kafka != nil && cfg.Protocols.Kafka.Port == 0 {
		cfg.Protocols.Kafka.Port = 9092
	}
	if cfg.Protocols.LDAP != nil && cfg.Protocols.LDAP.Port == 0 {
		cfg.Protocols.LDAP.Port = 3893
	}
	if cfg.Protocols.IMAP != nil && cfg.Protocols.IMAP.Port == 0 {
		cfg.Protocols.IMAP.Port = 1143
	}
	if cfg.Protocols.FTP != nil {
		if cfg.Protocols.FTP.Port == 0 {
			cfg.Protocols.FTP.Port = 2121
		}
		if cfg.Protocols.FTP.PassivePortStart == 0 {
			cfg.Protocols.FTP.PassivePortStart = 50000
		}
	}
	if cfg.Protocols.Memcached != nil && cfg.Protocols.Memcached.Port == 0 {
		cfg.Protocols.Memcached.Port = 11211
	}
	if cfg.Protocols.STOMP != nil && cfg.Protocols.STOMP.Port == 0 {
		cfg.Protocols.STOMP.Port = 61613
	}
	if cfg.Protocols.CoAP != nil && cfg.Protocols.CoAP.Port == 0 {
		cfg.Protocols.CoAP.Port = 5683
	}
	if cfg.Protocols.SIP != nil && cfg.Protocols.SIP.Port == 0 {
		cfg.Protocols.SIP.Port = 5060
	}
}
