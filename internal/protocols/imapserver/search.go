package imapserver

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// searchMessages returns the messages matching the SEARCH criteria in args
// (RFC 3501 6.4.4), in mailbox order. Supported: ALL; sequence sets; UID;
// the flag keys; FROM, TO, SUBJECT, BODY, TEXT, CC, BCC, HEADER (substring,
// case-insensitive); KEYWORD/UNKEYWORD; LARGER/SMALLER; NOT, OR and
// parenthesised groups; a leading CHARSET. The date keys (BEFORE, ON, SINCE,
// SENTBEFORE, SENTON, SENTSINCE) are accepted but match every message, since
// message dates are free text. Strings may be atoms, quoted strings or
// literals ({n} followed by CRLF and n bytes, as handleConn assembles them).
// No criteria at all matches every message. Unknown keys are an error.
func searchMessages(messages []config.IMAPMessage, args string) ([]config.IMAPMessage, error) {
	tokens, err := tokenizeSearch(args)
	if err != nil {
		return nil, err
	}
	if len(tokens) >= 2 && strings.EqualFold(tokens[0], "CHARSET") {
		tokens = tokens[2:]
	}
	if len(tokens) == 0 {
		return append([]config.IMAPMessage(nil), messages...), nil
	}
	p := &searchParser{tokens: tokens}
	for _, m := range messages {
		p.maxSeq = max(p.maxSeq, m.SeqNum)
		p.maxUID = max(p.maxUID, messageUID(m))
	}
	var preds []searchPred
	for !p.done() {
		pred, err := p.key()
		if err != nil {
			return nil, err
		}
		preds = append(preds, pred)
	}
	var out []config.IMAPMessage
	for _, m := range messages {
		if all(preds, m) {
			out = append(out, m)
		}
	}
	return out, nil
}

type searchPred func(config.IMAPMessage) bool

func all(preds []searchPred, m config.IMAPMessage) bool {
	for _, p := range preds {
		if !p(m) {
			return false
		}
	}
	return true
}

// tokenizeSearch splits SEARCH arguments into atoms, quoted strings
// (unquoted, with \" and \\ unescaped) and parentheses.
func tokenizeSearch(s string) ([]string, error) {
	var tokens []string
	for i := 0; i < len(s); {
		switch c := s[i]; c {
		case ' ', '\t':
			i++
		case '(', ')':
			tokens = append(tokens, string(c))
			i++
		case '"':
			var b strings.Builder
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated quoted string")
			}
			i++
			tokens = append(tokens, "\x00"+b.String()) // marks a quoted string
		case '{':
			// A literal: {n} or {n+}, CRLF, then n bytes of string.
			end := strings.IndexByte(s[i:], '}')
			if end < 0 {
				return nil, fmt.Errorf("bad literal")
			}
			n, err := strconv.Atoi(strings.TrimSuffix(s[i+1:i+end], "+"))
			start := i + end + 1
			if err != nil || n < 0 || !strings.HasPrefix(s[start:], "\r\n") || len(s)-start-2 < n {
				return nil, fmt.Errorf("bad literal")
			}
			start += 2
			tokens = append(tokens, "\x00"+s[start:start+n])
			i = start + n
		default:
			j := i
			for j < len(s) && s[j] != ' ' && s[j] != '\t' && s[j] != '(' && s[j] != ')' {
				j++
			}
			tokens = append(tokens, s[i:j])
			i = j
		}
	}
	return tokens, nil
}

type searchParser struct {
	tokens []string
	pos    int
	maxSeq int
	maxUID int
	depth  int
}

// messageUID is a message's uid, or its sequence number when none is set.
func messageUID(m config.IMAPMessage) int {
	if m.UID != 0 {
		return int(m.UID)
	}
	return m.SeqNum
}

func (p *searchParser) done() bool { return p.pos >= len(p.tokens) }

func (p *searchParser) next() (string, error) {
	if p.done() {
		return "", fmt.Errorf("missing SEARCH argument")
	}
	t := p.tokens[p.pos]
	p.pos++
	return strings.TrimPrefix(t, "\x00"), nil
}

func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}

func hasFlag(m config.IMAPMessage, flag string) bool {
	for _, f := range m.Flags {
		if strings.EqualFold(f, flag) {
			return true
		}
	}
	return false
}

func messageSize(m config.IMAPMessage) int {
	return len(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\n\r\n%s", m.From, m.To, m.Subject, m.Date, m.Body))
}

// maxSearchDepth bounds how deeply NOT, OR and parentheses may nest, so a
// hostile query can't recurse without end.
const maxSearchDepth = 100

func (p *searchParser) key() (searchPred, error) {
	if p.done() {
		return nil, fmt.Errorf("missing SEARCH key")
	}
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxSearchDepth {
		return nil, fmt.Errorf("SEARCH criteria nest deeper than %d", maxSearchDepth)
	}
	raw := p.tokens[p.pos]
	tok, _ := p.next()
	if raw == "(" {
		var group []searchPred
		for {
			if p.done() {
				return nil, fmt.Errorf("unbalanced parentheses")
			}
			if p.tokens[p.pos] == ")" {
				p.pos++
				return func(m config.IMAPMessage) bool { return all(group, m) }, nil
			}
			pred, err := p.key()
			if err != nil {
				return nil, err
			}
			group = append(group, pred)
		}
	}
	if raw == ")" {
		return nil, fmt.Errorf("unbalanced parentheses")
	}
	if !strings.HasPrefix(raw, "\x00") && (tok[0] == '*' || (tok[0] >= '0' && tok[0] <= '9')) {
		set, err := parseSeqSet(tok, p.maxSeq)
		if err != nil {
			return nil, err
		}
		return func(m config.IMAPMessage) bool { return set(m.SeqNum) }, nil
	}

	flagKeys := map[string]struct {
		flag string
		want bool
	}{
		"ANSWERED": {`\Answered`, true}, "UNANSWERED": {`\Answered`, false},
		"DELETED": {`\Deleted`, true}, "UNDELETED": {`\Deleted`, false},
		"DRAFT": {`\Draft`, true}, "UNDRAFT": {`\Draft`, false},
		"FLAGGED": {`\Flagged`, true}, "UNFLAGGED": {`\Flagged`, false},
		"SEEN": {`\Seen`, true}, "UNSEEN": {`\Seen`, false},
	}
	key := strings.ToUpper(tok)
	if fk, ok := flagKeys[key]; ok {
		return func(m config.IMAPMessage) bool { return hasFlag(m, fk.flag) == fk.want }, nil
	}
	// stringKey reads one argument and matches it against field(m).
	stringKey := func(field func(config.IMAPMessage) string) (searchPred, error) {
		arg, err := p.next()
		if err != nil {
			return nil, err
		}
		return func(m config.IMAPMessage) bool { return containsFold(field(m), arg) }, nil
	}
	switch key {
	case "ALL", "OLD":
		// No message is \Recent (SELECT reports 0 RECENT), so all are OLD.
		return func(config.IMAPMessage) bool { return true }, nil
	case "NEW", "RECENT":
		return func(config.IMAPMessage) bool { return false }, nil
	case "FROM":
		return stringKey(func(m config.IMAPMessage) string { return m.From })
	case "TO":
		return stringKey(func(m config.IMAPMessage) string { return m.To })
	case "SUBJECT":
		return stringKey(func(m config.IMAPMessage) string { return m.Subject })
	case "BODY":
		return stringKey(func(m config.IMAPMessage) string { return m.Body })
	case "TEXT":
		return stringKey(func(m config.IMAPMessage) string {
			return strings.Join([]string{m.From, m.To, m.Subject, m.Date, m.Body}, "\n")
		})
	case "CC", "BCC":
		// Messages have no Cc/Bcc: only an empty string matches.
		return stringKey(func(config.IMAPMessage) string { return "" })
	case "HEADER":
		name, err := p.next()
		if err != nil {
			return nil, err
		}
		fields := map[string]func(config.IMAPMessage) string{
			"FROM":    func(m config.IMAPMessage) string { return m.From },
			"TO":      func(m config.IMAPMessage) string { return m.To },
			"SUBJECT": func(m config.IMAPMessage) string { return m.Subject },
			"DATE":    func(m config.IMAPMessage) string { return m.Date },
		}
		field, ok := fields[strings.ToUpper(name)]
		if !ok {
			field = func(config.IMAPMessage) string { return "" }
		}
		return stringKey(field)
	case "KEYWORD", "UNKEYWORD":
		flag, err := p.next()
		if err != nil {
			return nil, err
		}
		want := key == "KEYWORD"
		return func(m config.IMAPMessage) bool { return hasFlag(m, flag) == want }, nil
	case "LARGER", "SMALLER":
		arg, err := p.next()
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(arg)
		if err != nil {
			return nil, fmt.Errorf("bad %s size %q", key, arg)
		}
		if key == "LARGER" {
			return func(m config.IMAPMessage) bool { return messageSize(m) > n }, nil
		}
		return func(m config.IMAPMessage) bool { return messageSize(m) < n }, nil
	case "BEFORE", "ON", "SINCE", "SENTBEFORE", "SENTON", "SENTSINCE":
		if _, err := p.next(); err != nil {
			return nil, err
		}
		return func(config.IMAPMessage) bool { return true }, nil
	case "UID":
		arg, err := p.next()
		if err != nil {
			return nil, err
		}
		set, err := parseSeqSet(arg, p.maxUID)
		if err != nil {
			return nil, err
		}
		return func(m config.IMAPMessage) bool { return set(messageUID(m)) }, nil
	case "NOT":
		inner, err := p.key()
		if err != nil {
			return nil, err
		}
		return func(m config.IMAPMessage) bool { return !inner(m) }, nil
	case "OR":
		a, err := p.key()
		if err != nil {
			return nil, err
		}
		b, err := p.key()
		if err != nil {
			return nil, err
		}
		return func(m config.IMAPMessage) bool { return a(m) || b(m) }, nil
	}
	return nil, fmt.Errorf("unknown SEARCH key %q", tok)
}

// parseSeqSet parses a sequence set such as "1,3:5,7:*" ("*" is maxSeq).
func parseSeqSet(s string, maxSeq int) (func(int) bool, error) {
	type span struct{ lo, hi int }
	var spans []span
	num := func(v string) (int, error) {
		if v == "*" {
			return maxSeq, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("bad sequence set %q", s)
		}
		return n, nil
	}
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, ":")
		a, err := num(lo)
		if err != nil {
			return nil, err
		}
		b := a
		if isRange {
			if b, err = num(hi); err != nil {
				return nil, err
			}
		}
		if a > b {
			a, b = b, a
		}
		spans = append(spans, span{a, b})
	}
	return func(n int) bool {
		for _, sp := range spans {
			if n >= sp.lo && n <= sp.hi {
				return true
			}
		}
		return false
	}, nil
}
