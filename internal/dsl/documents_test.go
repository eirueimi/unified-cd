package dsl

import "testing"

func TestCountDocuments(t *testing.T) {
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
			got, err := CountDocuments([]byte(c.in))
			if err != nil || got != c.want {
				t.Fatalf("got (%d, %v), want %d", got, err, c.want)
			}
		})
	}
	if _, err := CountDocuments([]byte("a: [\n")); err == nil {
		t.Fatal("syntax error must be reported")
	}
}
