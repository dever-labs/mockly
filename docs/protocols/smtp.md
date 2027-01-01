# SMTP

SMTP server that captures emails and applies accept/reject rules.

```yaml
protocols:
  smtp:
    enabled: true
    port: 2525
    domain: mockly.local
    max_emails: 1000
    rules:
      - id: reject-spam
        from: "*@spam.example.com"
        action: reject
        message: "550 spam not accepted"
      - id: accept-all
        action: accept
```

Captured emails are visible at `GET /api/emails`. `max_emails` caps the inbox
size (default 1000); once full, the oldest captured email is evicted to make
room for each new one — it's a ring buffer, not a hard cutoff.

## Authentication

AUTH is optional. The server advertises `AUTH PLAIN LOGIN` and accepts any
username and password, so clients configured with credentials work
unchanged; clients without credentials can send mail too. The server does
not offer TLS (no `STARTTLS`), and AUTH is allowed over the plain
connection. Other mechanisms get `504`, and malformed AUTH exchanges get `454`
(or `501` when the client cancels with `*`). A failed AUTH does not end
the session.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `code`, `message`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#email-inbox-smtp) — list/clear captured emails
