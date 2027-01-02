# Configuration

Mockly is driven by a YAML config file. Every section is optional.

```yaml
mockly:
  # ui:
  #   enabled: true # Serve the web UI, on the management API port (default: true).
  #                 # (ui.port is deprecated and ignored.)
  api:
    port: 9091   # Management API + Web UI port (default: 9091)
    # cors:      # CORS for the management API. Defaults to wide-open ("*").
    #   enabled: true                          # Set false to disable CORS headers entirely
    #   allowed_origins: ["http://localhost:3000"]
    #   allowed_methods: ["GET","POST","PUT","DELETE","OPTIONS"]
    #   allowed_headers: ["Content-Type","Authorization"]

protocols:
  http:
    enabled: true
    port: 8080
    # max_body_bytes: 10485760  # Request body size limit in bytes (0 = unlimited, default)
    mocks:
      - id: list-users
        request:
          method: GET
          path: /api/users
        response:
          status: 200
          headers:
            Content-Type: application/json
          body: '[{"id":1,"name":"Alice"}]'
          delay: 50ms

  websocket:
    enabled: true
    port: 8081
    mocks:
      - id: echo
        path: /ws/echo
        on_message:
          - match: ping
            respond: pong

  grpc:
    enabled: true
    port: 50051
    services:
      - mocks:
          - id: get-user
            method: GetUser
            response:
              id: "1"
              name: Alice

  graphql:
    enabled: true
    port: 8082
    path: /graphql
    mocks:
      - id: get-user
        operation_type: query
        operation_name: GetUser
        response:
          user:
            id: "1"
            name: Alice

  tcp:
    enabled: true
    port: 8083
    mocks:
      - id: hello
        match: "HELLO"
        response: "WORLD\n"

  redis:
    enabled: true
    port: 6379
    mocks:
      - id: get-session
        command: GET
        key: "session:*"
        response:
          type: bulk
          value: '{"userId":"abc"}'

  smtp:
    enabled: true
    port: 2525
    domain: mockly.local
    rules:
      - id: accept-all
        action: accept

  mqtt:
    enabled: true
    port: 1883
    mocks:
      - id: sensor-ack
        topic: "sensors/+"
        response:
          topic: "sensors/ack"
          payload: '{"ok":true}'

scenarios:
  - id: auth-down
    name: Auth Service Down
    description: Simulate auth outage — all token endpoints return 503
    patches:
      - mock_id: list-users
        status: 503
        body: '{"error":"auth unavailable"}'
```

### Unknown keys and invalid values

A key Mockly does not read — a misspelling like `reponse:`, or a setting at
the wrong level — is ignored, and reported as a warning with its file, line
and place in the config, in every file `include:` or directory mode merges in
too (top-level `x-...` keys, which hold YAML anchors, are left alone):

```
warn: mockly.yaml:17: unknown key "protocols.http.mocks[0].reponse" is ignored (did you mean "response"?)
```

`mockly config validate --strict` turns these warnings into a failure, for CI.

Settings that take one of a fixed set of values (a DNS record `type`, a Redis
`response.type`, an SNMP `type`, an HTTP `auth.type`, `sequence_exhausted`, an
MQTT `qos`, a fault's `rcode`/`code`, ...) are checked when the config is
loaded by `mockly start` and `mockly config validate`: an unsupported value is
an error that lists the valid ones. (In a [pack](../packs/index.md) they are
only warnings, as you can't fix someone else's published pack; `mockly pack`
refuses them.) A scenario patch whose `mock_id` no HTTP or GraphQL mock has is
a warning: the mock may still be added through the management API.

## Path matching

| Pattern | Matches |
|---|---|
| `/api/users` | Exact match |
| `/api/*` | Any path starting with `/api/` (trailing wildcard) |
| `/regions/*/emails` | Any single segment in the middle — e.g. `/regions/fr-par/emails` |
| `/users/{id}` | Named segment — value captured as `{id}` in templates and logs |
| `/orders/{id}/items/{item}` | Multiple named segments |
| `re:^/users/\d+$` | Inline regex with `re:` prefix |

Use `path_regex` when you prefer a dedicated regex field instead of the inline `re:` prefix on `path`:

```yaml
request:
  method: GET
  path_regex: "^/users/\\d+$"   # alternative to re: prefix
```

## Template responses

Response bodies **and response headers** are rendered as Go templates. Built-in functions:

| Function | Example | Description |
|---|---|---|
| `{{now}}` | `2024-01-15T10:30:00Z` | Current UTC time (RFC3339) |
| `{{date "2006-01-02"}}` | `2024-01-15` | Current date in Go format |
| `{{date_add "2006-01-02" "-7d"}}` | `2024-01-08` | Date with duration offset |
| `{{uuid}}` | `550e8400-e29b-41d4-a716-446655440000` | Random UUID v4 |
| `{{rand_int 1 100}}` | `42` | Random integer in [min, max] |
| `{{rand_float 0.0 1.0 2}}` | `0.73` | Random float with N decimal places |
| `{{rand_string 8}}` | `aB3xKp7m` | Random alphanumeric string |
| `{{rand_string 8 "hex"}}` | `3f9a1c2b` | Charset: `alpha`, `lower`, `upper`, `numeric`, `hex`, `alphanumeric`, or custom |
| `{{rand_bool}}` | `true` | Random boolean |
| `{{pick "a" "b" "c"}}` | `b` | Randomly pick one of the given values |
| `{{fake "name"}}` | `Alice Smith` | Fake full name |
| `{{fake "email"}}` | `alice.smith@example.com` | Fake email |
| `{{fake "phone"}}` | `+1-555-0142` | Fake phone number |
| `{{fake "company"}}` | `Apex Labs` | Fake company name |
| `{{fake "city"}}` | `Berlin` | Fake city |
| `{{fake "country"}}` | `Germany` | Fake country |
| `{{fake "street"}}` | `42 Main St` | Fake street address |
| `{{fake "zip"}}` | `10115` | Fake postal code |
| `{{fake "ip"}}` | `192.168.1.42` | Fake IPv4 |
| `{{fake "ipv6"}}` | `2001:db8::1a2b:3c4d` | Fake IPv6 |
| `{{fake "url"}}` | `https://apex.io/api/lorem` | Fake URL |
| `{{fake "username"}}` | `alice42` | Fake username |
| `{{fake "useragent"}}` | `Mozilla/5.0 …` | Random User-Agent string |
| `{{fake "word"}}` | `lorem` | Single lorem ipsum word |
| `{{fake "sentence"}}` | `lorem ipsum dolor sit amet` | Short lorem ipsum phrase |
| `{{seq "counter"}}` | `1`, `2`, `3`, … | Auto-incrementing integer per named counter |
| `{{lorem 5}}` | `lorem ipsum dolor sit amet` | N lorem ipsum words |
| `{{upper "hello"}}` | `HELLO` | Uppercase string |
| `{{lower "WORLD"}}` | `world` | Lowercase string |
| `{{.body}}` | *(request body)* | Incoming request body |
| `{{.headers.X-Foo}}` | *(header value)* | Incoming request header |
| `{{.query.foo}}` | *(query value)* | Incoming request query parameter |
| `{{state "key"}}` | *(state value)* | Value from runtime state store, or empty string if unset |
| `{{state_set "key" "value"}}` | *(empty string)* | Write a value into the runtime state store |
| `{{state_set_ttl "key" "value" 300}}` | *(empty string)* | Write a value that auto-expires after N seconds |
| `{{dict "k1" v1 "k2" v2}}` | `map[k1:v1 k2:v2]` | Build a map, e.g. to pass as `jwt_sign` claims |
| `{{jwt_sign (dict "sub" "guest") "my-key"}}` | *(JWT string)* | Sign claims as a compact JWT (RS256 by default; optional 3rd arg selects RS384/RS512/ES256/ES384/ES512) |
| `{{jwks_json "my-key"}}` | *(JWKS JSON)* | Public JWKS document for one or more `jwt_sign` key ids (`"kid:ALG"` to pick a non-default alg) |

### Request context

In addition to the legacy shorthand aliases above, templates expose a `request.*` namespace:

| Variable | Example | Description |
|---|---|---|
| `{{.request.method}}` | `POST` | HTTP method of the incoming request |
| `{{.request.path}}` | `/users/42` | Request path |
| `{{.request.params.id}}` | `42` | Named path parameter captured by `{id}` |
| `{{.request.query.foo}}` | `bar` | Query parameter (alias: `{{.query.foo}}` still works) |
| `{{.request.headers.X-Foo}}` | `…` | Request header (alias: `{{.headers.X-Foo}}` still works) |
| `{{.request.body.field}}` | `…` | JSON field from request body (alias: `{{.body}}` for raw body still works) |

**Sequence counters** (`{{seq "name"}}`) are reset to zero by `POST /api/reset` or `mockly reset`.

### Signed JWTs and carrying state between requests (OIDC)

`jwt_sign`/`jwks_json` let a mock sign real, verifiable JSON Web Tokens
instead of serving a static pre-signed fixture, and `state`/`state_set`
let one mock's response pass a value forward to a later request — e.g. so
an OIDC `/authorize` redirect can stash the caller's `nonce` and a later
`/token` response can echo it back into a signed `id_token`, satisfying
relying parties (such as Backstage's `oidc` auth provider) that validate
the `nonce` claim per the OIDC Core spec.

- `jwt_sign (dict "sub" "guest" "nonce" $nonce) "my-key"` signs the given
  claims as a compact JWT, defaulting to RS256. A key pair (RSA or EC,
  matching the chosen alg) is generated the first time a given key id
  (`"my-key"` above) is used, and reused for the lifetime of the running
  `mockly` process. `iat`/`exp` are filled in with sane defaults (now /
  now+1h) when not already present in the claims map. Pass an explicit
  third argument to sign with a different algorithm, e.g.
  `jwt_sign (dict "sub" "guest") "my-ec-key" "ES256"`. Supported algs:
  `RS256` (default), `RS384`, `RS512`, `ES256`, `ES384`, `ES512`. A given
  key id is permanently bound to whichever alg it was first used with —
  reusing it with a different alg is an error, so use a distinct key id
  per algorithm.
- `jwks_json "my-key"` serves that same key's real public half as a JWKS
  document (`{"keys": [...]}`), so a client's JWKS-based verifier accepts
  the signed tokens. Pass multiple key ids to serve several keys from one
  endpoint. To serve a key that hasn't been signed with yet (e.g. the
  JWKS endpoint is hit before the first `/token` call), suffix the key id
  with `:ALG`, e.g. `jwks_json "my-ec-key:ES256"`.
- `state_set "key" "value"` / `state_set_ttl "key" "value" 300` write into
  the same runtime state store used by `state:` match conditions and the
  management API (`/api/state`); `state "key"` reads it back (empty string
  if unset or expired). Both are typically used with `{{- -}}` trim
  markers so their empty-string output doesn't leak stray whitespace into
  the response.

Example — `/authorize` stashes the nonce, `/token` signs it into the
`id_token`:

```yaml
- id: authorize
  request:
    method: GET
    path: /oauth2/authorize
  response:
    status: 302
    headers:
      Location: '{{- state_set_ttl "nonce:mock-code" .query.nonce 300 -}}{{.query.redirect_uri}}?code=mock-code&state={{.query.state}}'
    body: ""

- id: jwks
  request:
    method: GET
    path: /.well-known/jwks.json
  response:
    status: 200
    body: '{{ jwks_json "mockly-rsa-key-1" }}'

- id: token
  request:
    method: POST
    path: /oauth2/token
  response:
    status: 200
    body: |
      {
        "id_token": "{{ jwt_sign (dict "iss" "http://localhost:8080" "aud" "my-app" "sub" "user-123" "nonce" (state "nonce:mock-code")) "mockly-rsa-key-1" }}"
      }
```

See the [`oauth2`](../presets.md) and [`keycloak`](../presets.md) presets
for the full working versions of this pattern.

!!! note "HTML responses escape reflected request data"
    When a mock's response `Content-Type` is `text/html`, request-derived
    values (`{{.query...}}`, `{{.headers...}}`, `{{.request.body...}}`,
    `{{.request.params...}}`) are rendered through Go's `html/template`
    instead of the plain `text/template` used for every other content type:
    each value is contextually HTML/attribute/URL-escaped based on where it
    appears in the markup, so a mock that reflects request data into an
    HTML page (e.g. the [Nets checkout preset](../presets.md)) can't be
    used to inject markup or script. Static markup around the template is
    untouched, and non-HTML responses (JSON, XML, plain text, …) are
    unaffected and keep reflecting data byte-for-byte as before.

Example — echo request fields in a create-style API:

```yaml
- id: create-email
  request:
    method: POST
    path: /transactional-email/v1alpha1/regions/{region}/emails
  response:
    status: 200
    body: |
      {
        "id": "{{uuid}}",
        "region": "{{.request.params.region}}",
        "project_id": "{{.request.body.project_id}}",
        "created_at": "{{now}}"
      }
```

Example — generate a realistic user object on every request:

```yaml
response:
  status: 200
  headers:
    Content-Type: application/json
  body: |
    {
      "id": "{{uuid}}",
      "name": "{{fake "name"}}",
      "email": "{{fake "email"}}",
      "role": "{{pick "user" "admin" "viewer"}}",
      "score": {{rand_float 0 100 1}},
      "created_at": "{{now}}"
    }
```

---

## Variables and environment substitution

Config files support `${NAME}` and `${NAME:-default}` references, expanded
before the file is parsed as YAML. A reference is resolved in this order:

1. An OS environment variable named `NAME`, if set.
2. An entry named `NAME` in the config's own top-level `vars:` map.
3. The inline `:-default` fallback, if present.
4. Otherwise, config loading fails with an error listing every missing name.

Environment variables keep secrets and per-environment values (signing
keys, ports, hostnames) out of a config file that might be committed to
source control. The `vars:` map lets a config (or a preset you're sharing)
define its own committable defaults in one place instead of repeating the
same literal value throughout the file — and those defaults can still be
overridden at runtime via an OS environment variable of the same name,
without editing the file:

```yaml
vars:
  realm: myrealm
  issuer: http://localhost:8080

protocols:
  http:
    enabled: true
    port: ${MOCKLY_HTTP_PORT:-8080}
    mocks:
      - id: webhook
        request: { method: POST, path: /webhook }
        response:
          status: 200
          headers:
            X-Signature: "${WEBHOOK_SIGNING_KEY}"
      - id: realm-info
        request: { method: GET, path: "/realms/${realm}" }
        response: { status: 200, body: "{\"issuer\": \"${issuer}/realms/${realm}\"}" }
```

- `${NAME}` — replaced with the env var or `vars:` entry. If neither
  exists, config loading fails with an error listing every missing name.
- `${NAME:-default}` — replaced with the env var or `vars:` entry if either
  exists, otherwise the literal `default` (which may be empty: `${NAME:-}`).
- `vars:` entries are plain string values — they are not themselves
  further expanded (no recursive `${...}` resolution inside a `vars:`
  entry's value).

## Splitting mocks across multiple files

A large mock set doesn't have to live in one monolithic file. Two
equivalent ways to split it up:

**`include:`** — list additional YAML files (glob patterns, resolved
relative to the file that declares them) in the main config:

```yaml
mockly:
  api:
    port: 9091

protocols:
  http:
    enabled: true
    port: 8080

include:
  - orders.yaml
  - users.yaml
  - services/*.yaml
```

**Directory mode** — point `--config`/`-c` at a directory instead of a
file. It must contain a `mockly.yaml` (the main file, same as above);
every other `*.yaml`/`*.yml` file directly inside that same directory is
automatically included, in filename order — no explicit `include:` list
needed:

```
mocks/
├── mockly.yaml   # mockly:/protocols: top-level settings, ports, enabled flags
├── orders.yaml   # protocols.http.mocks only
└── users.yaml    # protocols.ldap: a protocol mockly.yaml never mentions
```

```bash
mockly start -c ./mocks/
```

Each included file is parsed with the exact same schema as a normal
config, but only two things from it are actually used:

- **A protocol section not yet configured anywhere else** (port, enabled,
  users, everything) is adopted as-is from the first file that defines it.
- **Mocks for a protocol that's already configured** (in the main file or
  an earlier include) are merged in: an included mock whose `id` matches
  an existing one overrides it in place, anything else is appended —
  the same override-by-`id` rule used for OpenAPI/AsyncAPI/`.proto`
  generated mocks layered under hand-written ones.

Everything else in an included file (a different `mockly:` section, a
different port/enabled for a protocol the main file already configures)
is ignored, so there's always exactly one place that's authoritative for
where a protocol listens. An included file's own `include:` field is
ignored too — include chains can't form.

## Pulling in mock packs

A top-level `packs:` list pulls published [mock packs](../packs/index.md) —
versioned bundles of Mockly config — into this config by reference:

```yaml
packs:
  - ref: mockly-registry.acme.internal/payments-team/payments-api:^2.3.0
    path_prefix: /payments     # optional remap
    port_offset: 100           # optional remap
    allow: [webhooks]          # optional: webhooks, snmp-traps, global-faults, local-network
```

`mockly start` resolves, downloads and verifies each pack, pins it in a
`mockly.lock` next to the config, and merges its mocks in (your own mocks win
on an id collision). A pack's outbound webhooks and SNMP traps are off unless
its entry allows them, and go to public addresses only unless it also allows
`local-network`. `allow:` is local policy: `mockly.lock` does not record it
and `--frozen-lockfile` does not check it. See
[Using packs](../packs/using-packs.md).

## Hot-reload with `--watch`

Pass `--watch` to `mockly start` to reload mocks whenever the config file
(or, with `include:`/directory mode, any file that contributed to it)
changes on disk, without restarting the server or losing in-progress
connections:

```bash
mockly start -c ./mocks/ --watch
```

On each change, the config is re-read, inline schema refs
(`openapi`/`asyncapi`/`proto`) are re-resolved, and the result is
validated exactly like at startup:

- If it's **valid**, every already-running protocol server has its mocks
  replaced in place via the same `SetMocks`/`SetRules`/`SetMailboxes`/
  `SetFiles` code path the management API's bulk-set endpoints use.
- If it's **invalid** (parse error or failed validation), the reload is
  rejected, an error is logged to stderr, and the server keeps serving
  the last-known-good config — an editing mistake never crashes a running
  mock server.

`--watch` only updates mocks on protocols that were already enabled at
startup. Enabling a previously-disabled protocol, or changing a port,
requires a restart.

With [mock packs](../packs/using-packs.md#-watch-and-packs), a reload re-merges
the packs from `mockly.lock` and the local cache only: a running Mockly never
resolves or downloads packs, so adding a pack or changing its tag needs a
`mockly fetch` (or a restart). A change to a pack's `allow:` is not applied:
the reload is refused with `config reload not applied, keeping previous
config: the change needs a restart, because ...`, and the instance keeps the
capabilities it started with until it is restarted.

## TLS

Several protocols (`http`, `websocket`, `graphql`, `tcp`, and the
management API) accept a `tls:` block to serve over TLS:

```yaml
protocols:
  http:
    enabled: true
    port: 8443
    tls:
      enabled: true
      cert_file: ./certs/server.crt
      key_file: ./certs/server.key
```

`cert_file`/`key_file` must either both be set or both be omitted —
setting only one is rejected by `mockly config validate`.

**Automatic self-signed certificates.** If `cert_file`/`key_file` are
omitted (or point to files that don't exist yet), a self-signed
certificate is generated automatically — no extra flag needed:

```yaml
protocols:
  http:
    enabled: true
    port: 8443
    tls:
      enabled: true # no cert_file/key_file: generates one on the fly
```

- If `cert_file`/`key_file` are **omitted entirely**, the certificate
  stays in-memory only and a fresh one is generated on every start.
- If `cert_file`/`key_file` are **set but the files don't exist yet**,
  the generated cert/key are written there, so subsequent starts reuse
  the same certificate instead of generating a new one each time.

The certificate's content can be customized via `tls.generate`:

```yaml
tls:
  enabled: true
  cert_file: ./certs/server.crt
  key_file: ./certs/server.key
  generate:
    common_name: mocks.example.com
    organization: Example Corp
    dns_names: [mocks.example.com, api.example.local]
    ip_addresses: [127.0.0.1, "::1"]
    valid_for: 720h # default: 8760h (1 year)
    # For mutual-TLS/authorization test scenarios where the same cert is
    # also presented as a client certificate:
    client_auth: true
    uris: [spiffe://example.org/ns/default/sa/mockly]
```

With `mockly.api.tls` enabled, the [runtime CLI commands](../reference/cli.md#runtime-commands)
(`mockly list`, `mockly fault`, ...) reach the API over https and trust the
certificate in `mockly.api.tls.cert_file`; with an in-memory certificate they
need `--insecure`.

All `generate` fields are optional; omitted ones fall back to
`common_name: localhost`, `dns_names: [localhost]`,
`ip_addresses: [127.0.0.1, "::1"]`, and `valid_for: 8760h`.

**Per-listener TLS (HTTP only).** `protocols.http.listeners` adds extra
named listeners, each on its own port with its own optional `tls:` config,
alongside the protocol's default listener (`protocols.http.port`/`tls`).
A mock opts into a named listener via `listener: <name>`; mocks that
leave `listener` unset stay on the default listener exactly as before —
configs that don't use `listeners` are unaffected.

```yaml
protocols:
  http:
    enabled: true
    port: 8080 # default listener: plain HTTP
    listeners:
      - name: secure
        port: 8443
        tls:
          enabled: true # auto-generates a cert if none is configured
    mocks:
      - id: public
        request: { method: GET, path: /public }
        response: { status: 200, body: "ok" }
      - id: admin
        listener: secure # only reachable on :8443, over TLS
        request: { method: GET, path: /admin }
        response: { status: 200, body: "ok" }
```

This lets a subset of mocks be served only over TLS (or a different TLS
cert/listener) while the rest stay on the plain default listener, without
a whole separate `protocols.http` block. `mockly config validate` rejects
listener names that are empty or duplicated, ports that collide with
another listener or the default port, and a `listener:` on a mock that
doesn't match a declared listener.

---
