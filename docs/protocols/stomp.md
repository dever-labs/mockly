# STOMP

STOMP 1.2 broker mock handling CONNECT, SEND, SUBSCRIBE, UNSUBSCRIBE, and DISCONNECT. Matching destinations can publish configured MESSAGE frames and captured inbound messages are stored for inspection.

```yaml
protocols:
  stomp:
    enabled: true
    port: 61613
    mocks:
      - id: process-order
        destination: "/queue/orders"
        response:
          destination: "/topic/order-events"   # optional: defaults to the SEND's destination
          body: '{"status":"queued","order":{{.body}}}'
          content_type: application/json
          headers:
            x-source: mockly
```

When a `SEND` matches a mock, a `MESSAGE` frame is delivered to every subscriber of `response.destination` (or of the `SEND`'s own destination when that is omitted), with `content-type` from `content_type`, the extra `headers`, and a `content-length`. `body` is a template: `{{.body}}` is the sent frame's body and `{{.request.headers.<name>}}` its headers. Any client frame carrying a `receipt` header is answered with a `RECEIPT` once it has been handled, so a `RECEIPT` for a `SEND` means its `MESSAGE` frames have already been written. After `UNSUBSCRIBE`, that subscription receives nothing more. A repeated header keeps its first value.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `message`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#message-stores-amqp-kafka-stomp) — list/clear captured STOMP messages
