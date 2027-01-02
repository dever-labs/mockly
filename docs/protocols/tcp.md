# TCP

Raw TCP mock server. Each chunk of data the client sends is matched against the mocks in order; the first match's `response` is written back. A `match` is one of:

- an exact string (`"PING\r\n"`);
- a prefix wildcard: text ending in `*` matches any data starting with the text before it (`"GET *"`); a lone `"*"` matches anything. A trailing `*` is always a wildcard, so to require a literal `*` at the end, use a regex such as `"re:^PING\\*$"` (escaped as shown inside a double-quoted YAML string);
- a regex, `"re:…"`;
- hex bytes, `"hex:…"` (spaces allowed), matched as a prefix of the received bytes.

A `response` may also be `"hex:…"` for binary replies. The connection stays open for further exchanges unless the mock sets `close: true`; data no mock matches closes it. `delay` holds back the reply, and `state` limits a mock to when a state key has a given value.

```yaml
protocols:
  tcp:
    enabled: true
    port: 8083
    mocks:
      - id: ping
        match: "PING\r\n"
        response: "+PONG\r\n"
      - id: hex-response
        match: "re:^\\x02.*\\x03$"
        response: "hex:060000"
      - id: get-any-key
        match: "GET *"
        response: "VALUE\r\n"
        delay: 50ms
        close: true
```

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `response`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
