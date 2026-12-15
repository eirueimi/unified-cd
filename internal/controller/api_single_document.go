package controller

import (
	"fmt"
	"net/http"

	"github.com/eirueimi/unified-cd/internal/dsl"
)

// requireSingleDocument rejects a REST apply request whose YAML holds more than
// one non-empty document. The parsers decode only the first document, so extra
// ones would be dropped silently. It writes a 400 and returns false on
// rejection. A syntax error is left for the typed parser to report.
func requireSingleDocument(w http.ResponseWriter, yamlText string) bool {
	n, err := dsl.CountDocuments([]byte(yamlText))
	if err == nil && n > 1 {
		http.Error(w, fmt.Sprintf("invalid yaml: request YAML has %d documents; send one resource per request (unified-cli apply -f splits a multi-document file)", n), http.StatusBadRequest)
		return false
	}
	return true
}
