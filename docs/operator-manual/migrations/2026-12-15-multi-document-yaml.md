# Migrating: multi-document YAML is rejected where only one document is read

YAML streams separated by `---` hold several documents, but three places read only the **first**
document and silently dropped the rest. Two now reject a stream with more than one non-empty
document, so nothing is dropped without notice; the third (AppSource sync) now applies every
document. Empty documents (any number of leading, trailing
or repeated `---` separators, comment-only documents) are ignored wherever they appear and never
count. A `uses:` file or REST request with no non-empty document is also an error:
`template file contains no YAML document; a uses: target must contain exactly one JobTemplate`
and `invalid yaml: request YAML contains no YAML document`.

| Where | Before | After |
|---|---|---|
| A `uses: git://...` template file with two or more documents | Only the first document was used; the others were ignored | Run creation fails: `template file has 2 YAML documents; a uses: target must contain exactly one JobTemplate` |
| `POST` to `/api/v1/jobs`, `/schedules`, `/webhooks`, `/appsources`, `/vars`, `/agent-volumes` or `/pod-templates` with two or more documents in `yaml` | Only the first document was applied | HTTP 400: `invalid yaml: request YAML has 2 documents; send one resource per request (unified-cli apply -f splits a multi-document file)` |
| `POST` to the same endpoints with a YAML syntax error in any document (for example `A --- B --- <broken>`) | The syntax error was ignored when it was after the first document; only the first document was applied | HTTP 400: `invalid yaml: yaml: ...` (the parser's message); nothing is applied |
| AppSource sync of a file with several documents | Only the first document of each file was applied; documents 2..N were ignored, whatever their kind | Every document is applied. A file with a YAML syntax error in any document is skipped whole, and the resources it provided last time are kept, not pruned, until it parses again |
| `unified-cli apply -f` with a bare `---` or comment-only document | Each such document was sent to `/api/v1/jobs` as a `null` document (checked: a trailing `---` caused 1 extra request, a bare `---` between documents 1 extra, a comment-only document 1 extra, and a file holding only `---` sent 1 request and did not report `no YAML documents found`). The server's job parser rejects it with `unsupported apiVersion "" (want "unified-cd/v1")`, which stops the apply at that document | Skipped, like any empty document; document numbers in errors still count it; a file with no non-empty document fails with `no YAML documents found in <file>` |

## What to change

- **Templates:** split the file so each `uses:` target holds one JobTemplate, and re-pin the
  `@tag` or `@sha` in callers (pinned refs keep fetching the old multi-document content).
- **API clients:** send one resource per request, or call `unified-cli apply -f <file>`, which
  already splits a multi-document file.
- **`unified-cli apply -f`** is unchanged for multi-document files: each document is applied on
  its own.
- **AppSource repositories: check before upgrading.** Documents 2..N of a file that were ignored
  until now become live on the first sync after the upgrade, of any kind (a Job, a Schedule, a
  WebhookReceiver, a nested AppSource, a PodTemplate, ...). Look for multi-document files in every
  synced path, for example `grep -rnx -e '---' <checkout>/<spec.path>` (a line that is exactly
  `---`; a single leading `---` is harmless), and remove or move any document you do not want applied.
  If a file has a YAML syntax error in any document, the whole file is skipped with the log line
  `appsource reconciler: invalid YAML stream, skipping whole file`. Resources that file provided
  before are kept (even with `syncPolicy.prune: true`) and the log shows
  `appsource reconciler: pruning skipped because a file with an invalid YAML stream was skipped`;
  fix the file and the next sync resumes normal pruning.

See also the troubleshooting entries
[for templates](../../troubleshooting/templates-and-uses.md#uses-run-fails-with-template-file-has-n-yaml-documents) and
[for apply requests](../../troubleshooting/controller-and-database.md#apply-fails-with-request-yaml-has-n-documents).
