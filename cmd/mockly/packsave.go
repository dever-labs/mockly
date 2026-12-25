package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	yaml "gopkg.in/yaml.v3"

	"github.com/dever-labs/mockly/internal/pack"
)

// savePackRef adds ref to the packs: list of the mockly.yaml at path (creating
// the list, or the file, if needed). If a pack with the same
// host/namespace/name is already declared, its ref is replaced instead (like
// `npm install --save` bumping an existing dependency). It edits the YAML node
// tree rather than round-tripping through the config struct, so comments and
// unrelated keys are preserved.
func savePackRef(path, ref string) error {
	data, err := addPackRefs(path, []string{ref})
	if err != nil {
		return err
	}
	return pack.WriteFileAtomic(path, data)
}

// addPackRefs returns the content of the mockly.yaml at path with refs saved
// to its packs: list, as savePackRef describes, without writing anything — so
// a caller can find out that the file can't be edited before it commits to
// other changes.
func addPackRefs(path string, refs []string) ([]byte, error) {
	var doc yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: top level is not a mapping", path)
	}

	packs := mappingValue(root, "packs")
	if packs == nil {
		packs = &yaml.Node{Kind: yaml.SequenceNode}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "packs"}, packs)
	}
	// A bare "packs:" key parses as a null scalar; it means an empty list.
	// Converted in place so any comment on the key stays attached.
	if packs.Kind == yaml.ScalarNode && packs.Tag == "!!null" {
		packs.Kind, packs.Tag, packs.Value, packs.Style = yaml.SequenceNode, "!!seq", "", 0
	}
	if packs.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s: packs: is not a list", path)
	}
	// An empty "packs: []" would otherwise grow into a one-line flow list.
	if len(packs.Content) == 0 {
		packs.Style &^= yaml.FlowStyle
	}

	for _, ref := range refs {
		if err := setPackRef(packs, ref); err != nil {
			return nil, err
		}
	}
	return encodeYAML(&doc)
}

// setPackRef replaces the ref of the packs: entry for the same
// host/namespace/name, or appends a new entry.
func setPackRef(packs *yaml.Node, ref string) error {
	newRef, err := pack.ParseReference(ref)
	if err != nil {
		return err
	}
	for _, entry := range packs.Content {
		refNode := mappingValue(entry, "ref")
		if refNode == nil {
			continue
		}
		existing, err := pack.ParseReference(refNode.Value)
		if err == nil && existing.RepositoryRef() == newRef.RepositoryRef() {
			refNode.Value = ref
			return nil
		}
	}
	packs.Content = append(packs.Content, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "ref"},
		{Kind: yaml.ScalarNode, Value: ref},
	}})
	return nil
}

// mappingValue returns the value node for key in a mapping node, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func encodeYAML(doc *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
