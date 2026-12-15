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

// SingleDocument returns the bytes of the one non-empty document of a
// "---"-separated YAML stream, together with the number of non-empty documents
// found. Empty documents (any number of bare "---" separators, comment-only
// documents) are ignored wherever they appear, so "---\n---\nkind: X" yields
// the "kind: X" document. When n is 0 the returned bytes are nil; when n > 1
// they are nil too and the caller decides how to report it. A syntax error in
// any document is returned as an error.
func SingleDocument(data []byte) (doc []byte, n int, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var first *yaml.Node
	for {
		var node yaml.Node
		if err := dec.Decode(&node); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, n, err
		}
		if IsEmptyDocumentNode(&node) {
			continue
		}
		n++
		if first == nil {
			first = node.Content[0]
		}
	}
	if n != 1 {
		return nil, n, nil
	}
	out, err := yaml.Marshal(first)
	if err != nil {
		return nil, n, err
	}
	return out, n, nil
}
