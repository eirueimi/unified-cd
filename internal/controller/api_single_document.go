package controller

import (
	"fmt"
	"net/http"

	"github.com/eirueimi/unified-cd/internal/dsl"
)

// requireSingleDocument returns the one non-empty YAML document of a REST apply
// request, ignoring empty documents (bare ---, comment-only). The parsers decode
// only the first document, so a request with more than one non-empty document
// is rejected with 400 instead of silently dropping the rest; so is one with
// none. A syntax error is left for the typed parser to report on the original
// text. It writes the 400 itself and returns ok=false on rejection.
func requireSingleDocument(w http.ResponseWriter, yamlText string) (doc string, ok bool) {
	b, n, err := dsl.SingleDocument([]byte(yamlText))
	switch {
	case err != nil:
		return yamlText, true
	case n == 0:
		http.Error(w, "invalid yaml: request YAML contains no YAML document", http.StatusBadRequest)
		return "", false
	case n > 1:
		http.Error(w, fmt.Sprintf("invalid yaml: request YAML has %d documents; send one resource per request (unified-cli apply -f splits a multi-document file)", n), http.StatusBadRequest)
		return "", false
	}
	return string(b), true
}
