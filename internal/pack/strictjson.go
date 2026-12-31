package pack

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file is the JSON reader for documents that come from outside:
// manifest.json, info.json and index.json, whether bundled in a pack or
// served by a registry. encoding/json is not used for them, for two reasons.
//
// Memory. json.Unmarshal bounds nothing but the input: `[{},{},{},...]` costs
// three bytes per element on the wire and a whole Go struct per element once
// decoded, so a document within its size cap could still decode to tens or
// hundreds of times that (a 4 MiB info.json of empty mocks was 200 MiB of
// heap). Here every array has an element limit, every string a length limit
// and nesting a depth limit, all enforced while reading — the reader stops at
// the first element over a limit, before allocating anything for it — so
// what a document can make this process hold is a small multiple of its
// encoded size, known in advance.
//
// Ambiguity. encoding/json matches object keys case-insensitively and lets
// the last duplicate win, so {"name":"a/b","NAME":"x/y"} is one pack to Go
// and another to a reader that matches keys exactly. Here a key is matched
// exactly; a duplicate key, two keys differing only in letter case, and a key
// that is a known field's name in another letter case are all errors.
//
// Unknown keys are otherwise ignored, as before (their values are skipped
// without being decoded), so a newer mockly can add fields. Inside such a
// skipped value only the JSON grammar and the depth limit are checked.
//
// The grammar is RFC 8259, strictly: no trailing commas, comments, NaN or
// leading zeros; strings must be valid UTF-8 with no lone surrogates; and
// object keys may not use escape sequences (no honest writer escapes a
// field name, and it keeps key comparison trivially exact).

const (
	// maxJSONDepth bounds nesting anywhere in a document, skipped values
	// included. The deepest honest document (a manifest's footprint) is
	// five levels.
	maxJSONDepth = 16
	// maxJSONObjectKeys bounds the members of any one object that is read.
	// The largest honest object has eight; the rest is room for fields
	// added by future versions.
	maxJSONObjectKeys = 64
	// maxJSONKeyBytes bounds an object key.
	maxJSONKeyBytes = 128
)

// errTooManyEntries is matched by the error for an array over its element
// limit.
var errTooManyEntries = errors.New("too many entries")

// errJSONSyntax is the base of every grammar error.
var errJSONSyntax = errors.New("invalid JSON")

// jsonReader reads one JSON document held in memory, front to back.
type jsonReader struct {
	data  []byte
	pos   int
	depth int
}

func (r *jsonReader) syntax(format string, args ...any) error {
	return fmt.Errorf("%w at byte %d: %s", errJSONSyntax, r.pos, fmt.Sprintf(format, args...))
}

func (r *jsonReader) skipSpace() {
	for r.pos < len(r.data) {
		switch r.data[r.pos] {
		case ' ', '\t', '\n', '\r':
			r.pos++
		default:
			return
		}
	}
}

// peek returns the first byte of the next value (or 0 at the end).
func (r *jsonReader) peek() byte {
	r.skipSpace()
	if r.pos >= len(r.data) {
		return 0
	}
	return r.data[r.pos]
}

// end requires that nothing but white space follows the document.
func (r *jsonReader) end() error {
	if r.peek() != 0 || r.pos < len(r.data) {
		return r.syntax("unexpected data after the document")
	}
	return nil
}

func (r *jsonReader) literal(word string) bool {
	if bytes.HasPrefix(r.data[r.pos:], []byte(word)) {
		r.pos += len(word)
		return true
	}
	return false
}

// null consumes a null if that is the next value. Like encoding/json, the
// readers treat a null as "field not set".
func (r *jsonReader) null() bool {
	return r.peek() == 'n' && r.literal("null")
}

// boolean reads true or false.
func (r *jsonReader) boolean(what string) (bool, error) {
	switch {
	case r.peek() == 't' && r.literal("true"):
		return true, nil
	case r.peek() == 'f' && r.literal("false"):
		return false, nil
	}
	return false, r.syntax("%s must be true or false", what)
}

func (r *jsonReader) enter() error {
	if r.depth++; r.depth > maxJSONDepth {
		return fmt.Errorf("it is nested more than %d levels deep", maxJSONDepth)
	}
	return nil
}

// object reads an object, calling member for each key with the reader
// positioned at the key's value, which member must consume. known lists the
// field names the caller understands: a key equal to one of them except for
// letter case is an error rather than an unknown field.
func (r *jsonReader) object(what string, known []string, member func(key string) error) error {
	if r.peek() != '{' {
		return fmt.Errorf("%s is not an object", what)
	}
	r.pos++
	if err := r.enter(); err != nil {
		return err
	}
	defer func() { r.depth-- }()
	var seen []string // few, by maxJSONObjectKeys
	for first := true; ; first = false {
		c := r.peek()
		if c == '}' && first {
			r.pos++
			return nil
		}
		if !first {
			switch c {
			case '}':
				r.pos++
				return nil
			case ',':
				r.pos++
			default:
				return r.syntax("expected , or } in %s", what)
			}
		}
		if r.peek() != '"' {
			return r.syntax("expected a key in %s", what)
		}
		if len(seen) >= maxJSONObjectKeys {
			return fmt.Errorf("%s has more than %d keys", what, maxJSONObjectKeys)
		}
		key, err := r.key()
		if err != nil {
			return err
		}
		for _, prev := range seen {
			if prev == key {
				return fmt.Errorf("%s has the key %q more than once", what, key)
			}
			if strings.EqualFold(prev, key) {
				return fmt.Errorf("%s has the keys %q and %q, which differ only in letter case", what, prev, key)
			}
		}
		for _, k := range known {
			if k != key && strings.EqualFold(k, key) {
				return fmt.Errorf("%s has the key %q; the field is spelled %q", what, key, k)
			}
		}
		seen = append(seen, key)
		if r.peek() != ':' {
			return r.syntax("expected : after the key %q", key)
		}
		r.pos++
		if err := member(key); err != nil {
			return err
		}
	}
}

// key reads an object key: a string without escape sequences.
func (r *jsonReader) key() (string, error) {
	start := r.pos + 1
	for i := start; i < len(r.data); i++ {
		switch c := r.data[i]; {
		case c == '"':
			if !utf8.Valid(r.data[start:i]) {
				return "", r.syntax("a key is not valid UTF-8")
			}
			r.pos = i + 1
			return string(r.data[start:i]), nil
		case c == '\\':
			return "", r.syntax("a key uses an escape sequence")
		case c < 0x20:
			return "", r.syntax("control character in a key")
		case i-start >= maxJSONKeyBytes:
			return "", fmt.Errorf("a key is longer than %d bytes", maxJSONKeyBytes)
		}
	}
	return "", r.syntax("unterminated key")
}

// array reads an array of at most limit elements, calling element with the
// reader positioned at each one. The limit is checked before an element is
// read, so nothing is ever decoded for the one that breaks it.
func (r *jsonReader) array(what string, limit int, element func() error) error {
	if r.peek() != '[' {
		return fmt.Errorf("%s is not an array", what)
	}
	r.pos++
	if err := r.enter(); err != nil {
		return err
	}
	defer func() { r.depth-- }()
	for n := 0; ; n++ {
		c := r.peek()
		if c == ']' && n == 0 {
			r.pos++
			return nil
		}
		if n > 0 {
			switch c {
			case ']':
				r.pos++
				return nil
			case ',':
				r.pos++
			default:
				return r.syntax("expected , or ] in %s", what)
			}
		}
		if n >= limit {
			return fmt.Errorf("%s has %w (more than %d)", what, errTooManyEntries, limit)
		}
		if err := element(); err != nil {
			return err
		}
	}
}

// str reads a string value of at most limit bytes (as encoded, which is
// never less than its decoded length).
func (r *jsonReader) str(what string, limit int) (string, error) {
	if r.peek() != '"' {
		return "", fmt.Errorf("%s is not a string", what)
	}
	start := r.pos + 1
	end, escaped, err := r.scanString(limit)
	if err != nil {
		if errors.Is(err, errStringTooLong) {
			return "", fmt.Errorf("%s is longer than %d bytes", what, limit)
		}
		return "", err
	}
	raw := r.data[start:end]
	r.pos = end + 1
	if !escaped {
		return string(raw), nil
	}
	return unescapeJSON(raw)
}

var errStringTooLong = errors.New("string too long")

// scanString validates the string starting at r.pos (its opening quote) and
// returns the index of its closing quote. It allocates nothing.
func (r *jsonReader) scanString(limit int) (end int, escaped bool, err error) {
	start := r.pos + 1
	for i := start; i < len(r.data); {
		c := r.data[i]
		if limit >= 0 && i-start > limit {
			return 0, false, errStringTooLong
		}
		switch {
		case c == '"':
			return i, escaped, nil
		case c == '\\':
			escaped = true
			if i+1 >= len(r.data) {
				return 0, false, r.syntax("unterminated string")
			}
			switch r.data[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(r.data) {
					return 0, false, r.syntax("truncated \\u escape")
				}
				if _, err := strconv.ParseUint(string(r.data[i+2:i+6]), 16, 16); err != nil || !isHex4(r.data[i+2:i+6]) {
					return 0, false, r.syntax("invalid \\u escape")
				}
				i += 6
			default:
				return 0, false, r.syntax("invalid escape sequence")
			}
		case c < 0x20:
			return 0, false, r.syntax("control character in a string")
		case c < utf8.RuneSelf:
			i++
		default:
			rn, size := utf8.DecodeRune(r.data[i:])
			if rn == utf8.RuneError && size == 1 {
				return 0, false, r.syntax("a string is not valid UTF-8")
			}
			i += size
		}
	}
	return 0, false, r.syntax("unterminated string")
}

func isHex4(b []byte) bool {
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// unescapeJSON decodes the escape sequences of an already validated string
// body. A surrogate that is not half of a valid pair is an error.
func unescapeJSON(raw []byte) (string, error) {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		c := raw[i]
		if c != '\\' {
			b.WriteByte(c)
			i++
			continue
		}
		switch raw[i+1] {
		case '"', '\\', '/':
			b.WriteByte(raw[i+1])
			i += 2
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		default: // 'u', validated
			u, _ := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
			rn := rune(u)
			i += 6
			if rn >= 0xD800 && rn <= 0xDBFF {
				if i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
					lo, _ := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
					if lo >= 0xDC00 && lo <= 0xDFFF {
						b.WriteRune(0x10000 + (rn-0xD800)<<10 + (rune(lo) - 0xDC00))
						i += 6
						continue
					}
				}
				return "", fmt.Errorf("%w: a string has an unpaired surrogate escape", errJSONSyntax)
			}
			if rn >= 0xDC00 && rn <= 0xDFFF {
				return "", fmt.Errorf("%w: a string has an unpaired surrogate escape", errJSONSyntax)
			}
			b.WriteRune(rn)
		}
	}
	return b.String(), nil
}

// integer reads a JSON number that is an integer written without fraction
// or exponent, and fits an int64.
func (r *jsonReader) integer(what string) (int64, error) {
	c := r.peek()
	if c != '-' && (c < '0' || c > '9') {
		return 0, fmt.Errorf("%s is not a number", what)
	}
	start := r.pos
	if err := r.scanNumber(); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(string(r.data[start:r.pos]), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s is not an integer (or does not fit 64 bits)", what)
	}
	return n, nil
}

// scanNumber consumes a number of the JSON grammar.
func (r *jsonReader) scanNumber() error {
	digits := func() int {
		n := 0
		for r.pos < len(r.data) && r.data[r.pos] >= '0' && r.data[r.pos] <= '9' {
			r.pos++
			n++
		}
		return n
	}
	if r.pos < len(r.data) && r.data[r.pos] == '-' {
		r.pos++
	}
	intStart := r.pos
	if digits() == 0 {
		return r.syntax("invalid number")
	}
	if r.data[intStart] == '0' && r.pos-intStart > 1 {
		return r.syntax("number with a leading zero")
	}
	if r.pos < len(r.data) && r.data[r.pos] == '.' {
		r.pos++
		if digits() == 0 {
			return r.syntax("invalid number")
		}
	}
	if r.pos < len(r.data) && (r.data[r.pos] == 'e' || r.data[r.pos] == 'E') {
		r.pos++
		if r.pos < len(r.data) && (r.data[r.pos] == '+' || r.data[r.pos] == '-') {
			r.pos++
		}
		if digits() == 0 {
			return r.syntax("invalid number")
		}
	}
	return nil
}

// skip consumes one value of any type without decoding it: the grammar and
// the depth limit are checked, nothing is allocated.
func (r *jsonReader) skip() error {
	switch c := r.peek(); {
	case c == '{':
		r.pos++
		if err := r.enter(); err != nil {
			return err
		}
		defer func() { r.depth-- }()
		for first := true; ; first = false {
			c := r.peek()
			if c == '}' && first {
				r.pos++
				return nil
			}
			if !first {
				if c == '}' {
					r.pos++
					return nil
				}
				if c != ',' {
					return r.syntax("expected , or }")
				}
				r.pos++
			}
			if r.peek() != '"' {
				return r.syntax("expected a key")
			}
			if err := r.skipString(); err != nil {
				return err
			}
			if r.peek() != ':' {
				return r.syntax("expected :")
			}
			r.pos++
			if err := r.skip(); err != nil {
				return err
			}
		}
	case c == '[':
		r.pos++
		if err := r.enter(); err != nil {
			return err
		}
		defer func() { r.depth-- }()
		for first := true; ; first = false {
			c := r.peek()
			if c == ']' && first {
				r.pos++
				return nil
			}
			if !first {
				if c == ']' {
					r.pos++
					return nil
				}
				if c != ',' {
					return r.syntax("expected , or ]")
				}
				r.pos++
			}
			if err := r.skip(); err != nil {
				return err
			}
		}
	case c == '"':
		return r.skipString()
	case c == '-' || (c >= '0' && c <= '9'):
		return r.scanNumber()
	case c == 't' && r.literal("true"), c == 'f' && r.literal("false"), c == 'n' && r.literal("null"):
		return nil
	case c == 0:
		return r.syntax("unexpected end of the document")
	default:
		return r.syntax("unexpected character %q", c)
	}
}

func (r *jsonReader) skipString() error {
	end, _, err := r.scanString(-1)
	if err != nil {
		return err
	}
	r.pos = end + 1
	return nil
}

// jsonEscapedLen returns how many bytes encoding/json writes for s inside a
// string (with its default HTML escaping), without the quotes. It lets the
// size of a document about to be marshalled be bounded before any of it is
// built: characters such as "<" grow sixfold.
func jsonEscapedLen(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t' || r == '\b' || r == '\f':
			n += 2
		case r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
			n += 6
		default:
			n += utf8.RuneLen(r)
		}
	}
	return n
}
