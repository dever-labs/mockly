# Kafka

Kafka wire-protocol mock covering ApiVersions, Metadata, ListOffsets, Produce, and Fetch flows. Published messages are stored for later inspection.

```yaml
protocols:
  kafka:
    enabled: true
    port: 9092
    mocks:
      - id: orders-topic
        topic: orders
        records:
          - key: "order-1"
            value: '{"id":1,"status":"pending"}'
            headers:
              trace-id: "abc123"
              source: mockly
```

Fetch is served at versions 0–4. Clients that negotiate Fetch v4 or newer (every current client library does) receive the records as a RecordBatch, including `headers`; a client pinned to Fetch v0–v3 receives a legacy message set, which cannot carry headers. Records are numbered from offset 0 and the high watermark is the record count, so a consumer that has read them all gets an empty fetch instead of the same records again. ListOffsets (v0–v1) answers `0` for the earliest offset and the record count for the latest, so a real consumer (e.g. franz-go, with `AtStart()` or an exact offset) can consume the mocked records without a consumer group. Each topic has a single partition, `0`. Produce is served at v0 only, and consumer groups (FindCoordinator, JoinGroup, OffsetCommit) are not supported.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `error_code`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#message-stores-amqp-kafka-stomp) — list/clear captured Kafka messages
