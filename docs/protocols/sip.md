# SIP

SIP UDP mock server handling INVITE, REGISTER, OPTIONS, BYE, CANCEL, and ACK. Matches on method + URI using exact, wildcard, named segment, or regex patterns. Use `uri_regex` when you want a dedicated regex field.

```yaml
protocols:
  sip:
    enabled: true
    port: 5060
    mocks:
      - id: invite-ok
        method: INVITE
        uri: "sip:*@example.com"
        response:
          status: 200
          reason: "OK"
      - id: register
        method: REGISTER
        uri: "*"
        response:
          status: 200
          reason: "OK"
      - id: any-invite
        method: INVITE
        uri_regex: "^sip:[a-z]+@example\\.com$"
        response:
          status: 200
          reason: "OK"
```

If your SIP URI includes path segments, named captures are available in response templates (`response.body` and `response.headers` values), for example `{{.request.params.user}}` with a pattern like `sip:gateway.example.com/users/{user}`:

```yaml
      - id: register-user
        method: REGISTER
        uri: "sip:gateway.example.com/users/{user}"
        response:
          status: 200
          headers:
            X-User: "{{.request.params.user}}"
          body: "registered {{.request.params.user}}"
```

Responses copy every `Via` header in order plus `From`, `Call-ID` and `CSeq`, and copy `To` with a `tag` added when the request's has none (derived from the Call-ID, so a retransmission gets the same tag). Header names are read case-insensitively and in their compact forms (`v`, `f`, `t`, `i`, `l`, …). An `ACK` is never answered, as RFC 3261 requires.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `status`, `reason`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
