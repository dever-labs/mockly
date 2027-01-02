# MQTT

Full MQTT v3/v4/v5 broker (powered by mochi-mqtt). Configurable topic pattern matching with automatic response publishing.

```yaml
protocols:
  mqtt:
    enabled: true
    port: 1883
    # Optional: pin the broker to a single MQTT wire dialect ("3.1",
    # "3.1.1", or "5.0"). Omit to auto-negotiate per client (default).
    # CONNECT attempts using any other version are refused.
    protocol_version: "5.0"
    mocks:
      - id: command-ack
        topic: "devices/{device_id}/command"
        response:
          topic: "devices/{{.request.params.device_id}}/ack"
          payload: '{"device":"{{.request.params.device_id}}","status":"ok"}'
          qos: 1
```

Topic wildcards: `+` matches a single segment, `#` matches everything below. `{name}` captures a single segment value for use in response templates and logs.

`response.topic` is a topic *name*, so it must not contain `+` or `#`: the broker refuses such a publish (it is logged as `PUBLISH_ERR`) and subscribers receive nothing. To answer on a topic derived from the request, capture the segment with `{name}` as above and render it with `{{.request.params.name}}`. When `response.topic` is omitted, the response goes to the request topic plus `/response`.

Other response fields: `qos` (0–2) is the QoS the response is published at, `retain: true` makes the broker keep it as the topic's retained message for subscribers that arrive later, and `delay` waits before publishing. `{{.body}}` is the request payload as a string.

```yaml
      - id: status
        topic: "status/request"
        response:
          topic: "status/current"
          payload: "online"
          retain: true
```

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `delay`, `error_rate`
- [Management API](../reference/management-api.md#mqtt-messages) — list/clear captured MQTT messages
