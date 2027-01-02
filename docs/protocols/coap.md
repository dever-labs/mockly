# CoAP

CoAP UDP mock server handling GET, POST, PUT, and DELETE requests. Matches on method + path with exact, wildcard, named segment, or regex patterns. Use `path_regex` when you want a dedicated regex field.

```yaml
protocols:
  coap:
    enabled: true
    port: 5683
    mocks:
      - id: temperature
        method: GET
        path: /sensors/temperature
        response:
          code: "2.05"
          payload: "23.5"
          content_format: 50   # application/json

      - id: region-sensor
        method: GET
        path: /sensors/{type}
        response:
          code: "2.05"
          payload: "Reading for {{.request.params.type}}: 42"

      - id: sensor-regex
        method: GET
        path_regex: "^/sensors/[a-z]+$"   # alternative regex field
        response:
          code: "2.05"
          payload: "ok"
```

`{name}` segments in `path` are captured and rendered with `{{.request.params.name}}` in `payload`.

`code` is any `c.dd` response code with class 2–5 (e.g. `2.03`, `4.01`, `5.03`); anything else is sent as `4.04`. `content_format` is sent as the Content-Format option (a number from the CoAP Content-Formats registry, e.g. `50` for `application/json`, up to 65535). It can't select `0` (`text/plain`): omitting `content_format` sends no Content-Format option. A confirmable request is answered with a piggybacked ACK, a non-confirmable one with a non-confirmable response.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `code`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
