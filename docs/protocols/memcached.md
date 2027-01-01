# Memcached

Memcached text-protocol mock handling `get`, `gets`, `set`, `add`, `replace`, `append`, `prepend`, `cas`, `delete`, `incr`, `decr`, `touch`, `flush_all`, `stats`, `version`, and `quit`. Keys support `*` wildcards and `re:` regex patterns.

```yaml
protocols:
  memcached:
    enabled: true
    port: 11211
    mocks:
      - id: session-cache
        command: get
        key: "session:*"
        response:
          value: '{"user_id":42,"role":"admin"}'
      - id: any-delete
        command: delete
        key: "*"
        response:
          status: DELETED
      - id: counter
        command: incr
        key: "hits"
        response:
          value: "43"
```

- `get`/`gets` mocks answer with `response.value` and `response.flags`; a multi-key `get` returns a `VALUE` for each mocked key in request order and skips the others. `gets` reports a CAS unique of `1`.
- Storage commands (`set`, `add`, `replace`, `append`, `prepend`, `cas`) answer `response.status`, or `STORED` when unset; `delete` answers `DELETED` and `touch` answers `TOUCHED` by default.
- `incr`/`decr` answer `response.value` as the new number, `response.status` when set (which wins), or `NOT_FOUND`.
- `noreply` suppresses the reply of every storage and mutation command. Nothing is stored: mocks alone decide what `get` returns.
- A data block larger than 1 MiB is answered `SERVER_ERROR object too large for cache` and skipped; a non-numeric length is a `CLIENT_ERROR` and closes the connection.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `error_type`, `message`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
