package config

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// UnknownKey is a mapping key in a config file that no config field reads
// — usually a misspelling ("reponse:") or a setting put at the wrong level
// (a "delay:" under a Redis mock's response: instead of on the mock). The
// YAML decoder drops such keys without a word, so Load collects them (see
// Config.UnknownKeys) for the caller to report.
type UnknownKey struct {
	// File is the config file the key was read from, Line and Column its
	// position there.
	File         string
	Line, Column int
	// Path is where the key sits, in the dotted form the docs use:
	// "protocols.redis.mocks[0].response.delay".
	Path string
	// Suggestion is a known key at the same level spelled almost the same,
	// if there is one.
	Suggestion string
}

func (k UnknownKey) String() string {
	msg := fmt.Sprintf("%s:%d: unknown key %q is ignored", k.File, k.Line, k.Path)
	if k.Suggestion != "" {
		msg += fmt.Sprintf(" (did you mean %q?)", k.Suggestion)
	}
	return msg
}

// UnknownKeys returns the keys Load found in the config files (the main file
// and every file merged into it) that no config field reads, in load order.
// They are not an error: Mockly ignores them, as it always has, and callers
// report them as warnings — `mockly pack` refuses them, as a published pack
// can't be fixed after the fact.
func (c *Config) UnknownKeys() []UnknownKey {
	return c.unknownKeys
}

var (
	unmarshalerType = reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()
	httpBodyType    = reflect.TypeOf(HTTPBody{})
)

// findUnknownKeys walks the YAML document in data alongside the Config type,
// the way yaml.v3 decodes it, and returns every mapping key that would be
// dropped. data must already have been decoded into a Config without error;
// a document that doesn't parse reports nothing.
func findUnknownKeys(data []byte, file string) []UnknownKey {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	w := &unknownKeyWalker{file: file, aliases: map[*yaml.Node]bool{}}
	w.walk(&doc, reflect.TypeOf(Config{}), "")
	return w.found
}

type unknownKeyWalker struct {
	file  string
	found []UnknownKey
	// aliases holds the alias targets being walked, so an anchor that
	// contains an alias to itself can't recurse forever.
	aliases map[*yaml.Node]bool
}

func (w *unknownKeyWalker) walk(n *yaml.Node, t reflect.Type, path string) {
	switch n.Kind {
	case yaml.DocumentNode:
		for _, c := range n.Content {
			w.walk(c, t, path)
		}
		return
	case yaml.AliasNode:
		if n.Alias == nil || w.aliases[n.Alias] {
			return
		}
		w.aliases[n.Alias] = true
		w.walk(n.Alias, t, path)
		delete(w.aliases, n.Alias)
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	// A type that decodes itself decides its own keys. HTTPBody's mapping
	// form reads file: and dir: only; the others (Duration, PackSpec, which
	// already rejects unknown keys) take no mapping to check.
	if reflect.PointerTo(t).Implements(unmarshalerType) {
		if t == httpBodyType && n.Kind == yaml.MappingNode {
			w.checkMapping(n, path, map[string]reflect.Type{"file": nil, "dir": nil}, false)
		}
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		if n.Kind == yaml.MappingNode {
			fields, anyKey := yamlFields(t)
			w.checkMapping(n, path, fields, anyKey)
		}
	case reflect.Slice, reflect.Array:
		if n.Kind == yaml.SequenceNode {
			for i, c := range n.Content {
				w.walk(c, t.Elem(), fmt.Sprintf("%s[%d]", path, i))
			}
		}
	case reflect.Map:
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				w.walk(n.Content[i+1], t.Elem(), joinKeyPath(path, n.Content[i].Value))
			}
		}
	}
	// Scalars and interface{} fields (free-form values) have no keys to check.
}

// checkMapping reports the keys of mapping n that fields doesn't name and
// walks the values of those it does. A nil field type is a known key whose
// value is not checked further.
func (w *unknownKeyWalker) checkMapping(n *yaml.Node, path string, fields map[string]reflect.Type, anyKey bool) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, val := n.Content[i], n.Content[i+1]
		if key.Kind == yaml.ScalarNode && key.Tag == "!!merge" {
			// "<<: *defaults" merges the keys of the anchored mapping(s).
			switch val.Kind {
			case yaml.SequenceNode:
				for _, c := range val.Content {
					w.checkMappingNode(c, path, fields, anyKey)
				}
			default:
				w.checkMappingNode(val, path, fields, anyKey)
			}
			continue
		}
		ft, ok := fields[key.Value]
		if !ok {
			// A top-level "x-..." key holds anchors for the rest of the
			// file, the docker-compose way ("x-defaults: &defaults").
			if path == "" && strings.HasPrefix(key.Value, "x-") {
				continue
			}
			if !anyKey {
				w.found = append(w.found, UnknownKey{
					File: w.file, Line: key.Line, Column: key.Column,
					Path:       joinKeyPath(path, key.Value),
					Suggestion: closestKey(key.Value, fields),
				})
			}
			continue
		}
		if ft != nil {
			w.walk(val, ft, joinKeyPath(path, key.Value))
		}
	}
}

// checkMappingNode is checkMapping for a merge key's value, which may be an
// alias of the mapping rather than the mapping itself.
func (w *unknownKeyWalker) checkMappingNode(n *yaml.Node, path string, fields map[string]reflect.Type, anyKey bool) {
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil || w.aliases[n.Alias] {
			return
		}
		w.aliases[n.Alias] = true
		defer delete(w.aliases, n.Alias)
		n = n.Alias
	}
	if n.Kind == yaml.MappingNode {
		w.checkMapping(n, path, fields, anyKey)
	}
}

// yamlFields returns the keys yaml.v3 decodes into struct type t, with the
// type each one decodes into, following yaml.v3's rules: the tag's name (or
// the lowercased field name), no "-" fields, no unexported ones, and the
// fields of ",inline" structs as if they were t's own. anyKey is true when t
// has an ",inline" map, which takes every other key.
func yamlFields(t reflect.Type) (fields map[string]reflect.Type, anyKey bool) {
	fields = map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("yaml")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if strings.Contains(","+opts+",", ",inline,") {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch ft.Kind() {
			case reflect.Map:
				anyKey = true
			case reflect.Struct:
				inner, innerAny := yamlFields(ft)
				for k, v := range inner {
					fields[k] = v
				}
				anyKey = anyKey || innerAny
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	return fields, anyKey
}

func joinKeyPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// closestKey returns the known key nearest to key by edit distance, when it
// is close enough to be a likely misspelling; "" otherwise.
func closestKey(key string, fields map[string]reflect.Type) string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic on ties
	best, bestDist := "", 3
	if len(key) <= 4 {
		bestDist = 2
	}
	for _, name := range names {
		if d := editDistance(strings.ToLower(key), name); d < bestDist {
			best, bestDist = name, d
		}
	}
	return best
}

// editDistance is the edit distance between a and b, counting an insertion,
// a deletion, a substitution and a swap of two adjacent letters ("prot" for
// "port") as one edit each.
func editDistance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}
