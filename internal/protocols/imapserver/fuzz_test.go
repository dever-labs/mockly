package imapserver

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// FuzzSearchMessages checks no SEARCH criteria can panic the parser.
func FuzzSearchMessages(f *testing.F) {
	for _, seed := range []string{
		"", "ALL", `FROM "alice"`, "OR SEEN FLAGGED", "NOT (UID 1:* SMALLER 10)", "CHARSET UTF-8 BODY {3}\r\nabc",
		"OR", "NOT", "(", ")", "{5}\r\nab", `"unterminated`, "1,2:*", "HEADER", "LARGER x",
	} {
		f.Add(seed)
	}
	messages := []config.IMAPMessage{
		{SeqNum: 1, UID: 7, From: "a@example.com", Subject: "s", Body: "b", Flags: []string{`\Seen`}},
		{SeqNum: 2, From: "b@example.com"},
	}
	f.Fuzz(func(t *testing.T, criteria string) {
		_, _ = searchMessages(messages, criteria)
	})
}
