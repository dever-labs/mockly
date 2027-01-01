# WebSocket

`on_connect.send` and each `on_message[*].respond` value are rendered as Go templates. The incoming message text is available as `{{.request.body}}`.

```yaml
protocols:
  websocket:
    enabled: true
    port: 8081
    mocks:
      - id: ticker
        path: /ws/ticker
        on_connect:
          send: '{"event":"connected","path":"{{.request.path}}"}'
        on_message:
          - match: ping
            respond: '{"event":"pong","echo":"{{.request.body}}"}'
```

## Binary frames

`match_binary`/`respond_binary` (and `on_connect.send_binary`) hold base64-encoded raw bytes and operate on binary (opcode `0x2`) WebSocket frames — useful for Protobuf/MessagePack-framed APIs or other binary protocols. A rule with `match_binary` only matches binary frames and compares the decoded bytes exactly (no wildcard/regex); plain `match`/`respond` rules are unaffected and keep working exactly as before (including against binary frames, matched as text, for backward compatibility).

```yaml
      - id: binary-echo
        path: /ws/binary
        on_connect:
          send_binary: "AQIDBA=="   # base64 for 0x01 0x02 0x03 0x04
        on_message:
          - match_binary: "3q2+7w==" # base64 for 0xDE 0xAD 0xBE 0xEF
            respond_binary: "yv4="  # base64 for 0xCA 0xFE
```

## State conditions

Several mocks may share a `path`. As with HTTP mocks, the first match wins: a connection is served by the first of them in list order whose `state` condition holds (a mock without `state` always applies), and the upgrade is refused with `404` when none applies. The list is your config's mocks in order, then mocks added through the management API (`POST /api/mocks/websocket` appends), then packs' mocks. So a mock added over the API at a path a config mock already serves without a `state` condition never answers. To change what that path serves, update the existing mock (`PUT /api/mocks/websocket/{id}`) or give the mocks `state` conditions.

The condition is checked once, when the client connects. Changing state later does not affect connections that are already open: they keep the mock they connected to.

```yaml
      - id: feed-maintenance
        path: /ws/feed
        state: { key: mode, value: maintenance }
        on_connect:
          send: '{"event":"maintenance"}'
      - id: feed
        path: /ws/feed
        on_connect:
          send: '{"event":"connected"}'
```

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `close_code`, `message`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
