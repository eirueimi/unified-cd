package dsl

import (
	"bytes"
	"errors"
	"io"

	"gopkg.in/yaml.v3"
)

// IsEmptyDocumentNode reports whether a decoded YAML document carries no
// content: nothing at all, or only an implicit null (a bare "---" or a
// comment-only document decodes as an empty null scalar).
func IsEmptyDocumentNode(node *yaml.Node) bool {
	if node.Kind == 0 || len(node.Content) == 0 {
		return true
	}
	c := node.Content[0]
	return c.Kind == yaml.ScalarNode && c.Tag == "!!null" && c.Value == ""
}

// CountDocuments returns the number of non-empty documents in a
// "---"-separated YAML stream. Empty documents (leading or trailing "---",
// comment-only documents) are not counted. A syntax error in any document is
// returned as an error.
func CountDocuments(data []byte) (int, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	n := 0
	for {
		var node yaml.Node
		if err := dec.Decode(&node); err != nil {
			if errors.Is(err, io.EOF) {
				return n, nil
			}
			return n, err
		}
		if !IsEmptyDocumentNode(&node) {
			n++
		}
	}
}
