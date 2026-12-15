package dsl

import (
	"strings"
	"testing"
)

func TestSingleDocument_Count(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"empty", "", 0},
		{"one", "a: 1\n", 1},
		{"leading separator", "---\na: 1\n", 1},
		{"trailing separator", "a: 1\n---\n", 1},
		{"bare separators", "---\n---\n", 0},
		{"comment only", "# c\n", 0},
		{"comment-only extra", "a: 1\n---\n# c\n", 1},
		{"two", "a: 1\n---\nb: 2\n", 2},
		{"three with empties", "---\na: 1\n---\n---\nb: 2\n---\nc: 3\n", 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, got, err := SingleDocument([]byte(c.in))
			if err != nil || got != c.want {
				t.Fatalf("got (%d, %v), want %d", got, err, c.want)
			}
		})
	}
	if _, _, err := SingleDocument([]byte("a: [\n")); err == nil {
		t.Fatal("syntax error must be reported")
	}
}

func TestSingleDocument_ReturnsTheNonEmptyDocument(t *testing.T) {
	for name, in := range map[string]string{
		"leading bare separators": "---\n---\nkind: X\n",
		"comment-only first":      "# only a comment\n---\nkind: X\n",
		"empties around":          "---\n# c\n---\nkind: X\n---\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			doc, n, err := SingleDocument([]byte(in))
			if err != nil || n != 1 || !strings.HasSuffix(string(doc), "kind: X\n") {
				t.Fatalf("got (%q, %d, %v)", doc, n, err)
			}
		})
	}
}
