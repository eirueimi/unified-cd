# Migrating: multi-document YAML is rejected where only one document is read

YAML streams separated by `---` hold several documents, but two places read only the **first**
document and silently dropped the rest. Both now reject a stream with more than one non-empty
document, so nothing is dropped without notice. Empty documents (a leading or trailing `---`,
a bare `---`, a comment-only document) never count.

| Where | Before | After |
|---|---|---|
| A `uses: git://...` template file with two or more documents | Only the first document was used; the others were ignored | Run creation fails: `template file has 2 YAML documents; a uses: target must contain exactly one JobTemplate` |
| `POST` to `/api/v1/jobs`, `/schedules`, `/webhooks`, `/appsources`, `/vars`, `/agent-volumes` or `/pod-templates` with two or more documents in `yaml` | Only the first document was applied | HTTP 400: `invalid yaml: request YAML has 2 documents; send one resource per request (unified-cli apply -f splits a multi-document file)` |
| `unified-cli apply -f` with a bare `---` or comment-only document | The empty document was sent as a request and failed (the CLI only skipped a completely empty document) | Skipped, like any empty document; document numbers in errors still count it |

## What to change

- **Templates:** split the file so each `uses:` target holds one JobTemplate, and re-pin the
  `@tag` or `@sha` in callers (pinned refs keep fetching the old multi-document content).
- **API clients:** send one resource per request, or call `unified-cli apply -f <file>`, which
  already splits a multi-document file.
- **`unified-cli apply -f`** and **AppSource** sync are unchanged for multi-document files: each
  document is applied on its own.

See also the troubleshooting entries
[for templates](../../troubleshooting/templates-and-uses.md#uses-run-fails-with-template-file-has-n-yaml-documents) and
[for apply requests](../../troubleshooting/controller-and-database.md#apply-fails-with-request-yaml-has-n-documents).
