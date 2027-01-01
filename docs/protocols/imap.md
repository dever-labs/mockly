# IMAP

IMAP4rev1 mock server serving pre-configured mailboxes and messages. Supports LOGIN, SELECT, FETCH, SEARCH, and LOGOUT.

```yaml
protocols:
  imap:
    enabled: true
    port: 1143
    mailboxes:
      - id: inbox
        name: INBOX
        messages:
          - seq_num: 1
            from: "sender@example.com"
            to: "user@example.com"
            subject: "Test email"
            body: "Hello world"
```

When `users` is set, `LOGIN` must match one of them (otherwise `NO`), and `LIST`, `SELECT`, `FETCH` and `SEARCH` need a successful login. A `SELECT` of a mailbox that doesn't exist answers `NO` and closes any mailbox selected before, so `FETCH`/`SEARCH` then answer `NO` until a mailbox is selected again.

### SEARCH

`SEARCH` evaluates its criteria against the selected mailbox's messages (all keys must match):

- `ALL`, sequence sets (`1:3`, `2,5:*`) and `UID <set>` (a message without `uid` uses its `seq_num`)
- `FROM`, `TO`, `SUBJECT`, `BODY`, `TEXT`, `HEADER <field> <string>` (From/To/Subject/Date): case-insensitive substring; `CC`/`BCC` match only an empty string, since messages have no Cc/Bcc
- flags: `SEEN`/`UNSEEN`, `FLAGGED`/`UNFLAGGED`, `ANSWERED`/`UNANSWERED`, `DELETED`/`UNDELETED`, `DRAFT`/`UNDRAFT`, `KEYWORD`/`UNKEYWORD <flag>`; no message is `\Recent`, so `NEW`/`RECENT` match nothing and `OLD` everything
- `LARGER`/`SMALLER <n>` (against `RFC822.SIZE`), `NOT`, `OR`, parenthesised groups, and a leading `CHARSET`

Limitations: the date keys (`BEFORE`, `ON`, `SINCE`, `SENTBEFORE`, `SENTON`, `SENTSINCE`) are accepted but match every message, because `date` is free text; literals (`{n}`) and `UID SEARCH` are not supported. An unknown key answers `BAD`.

## See also

- [Configuration](../getting-started/configuration.md) — matching, templated responses, state conditions, and scenarios shared by every protocol
- [Fault Injection](../testing/fault-injection.md#fault-fields-per-protocol) — this protocol's fault fields: `response`, `message`, `delay`, `error_rate`
- [Management API](../reference/management-api.md#http-mocks) — mocks for this protocol follow the same CRUD pattern as HTTP mocks (`/api/mocks/{protocol}`)
