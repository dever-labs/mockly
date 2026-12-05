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
	newRef, err := pack.ParseReference(ref)
	if err != nil {
		return err
	}

	var doc yaml.Node
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: top level is not a mapping", path)
	}

	packs := mappingValue(root, "packs")
	if packs == nil {
		packs = &yaml.Node{Kind: yaml.SequenceNode}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "packs"}, packs)
	}
	if packs.Kind != yaml.SequenceNode {
		return fmt.Errorf("%s: packs: is not a list", path)
	}

	for _, entry := range packs.Content {
		refNode := mappingValue(entry, "ref")
		if refNode == nil {
			continue
		}
		existing, err := pack.ParseReference(refNode.Value)
		if err == nil && existing.RepositoryRef() == newRef.RepositoryRef() {
			refNode.Value = ref
			return writeYAML(path, &doc)
		}
	}
	packs.Content = append(packs.Content, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "ref"},
		{Kind: yaml.ScalarNode, Value: ref},
	}})
	return writeYAML(path, &doc)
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

func writeYAML(path string, doc *yaml.Node) error {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}
