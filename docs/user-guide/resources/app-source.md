# AppSource

## AppSource

GitOps-style automatic synchronization of resource definitions from a Git repository.
When applied, the controller periodically clones the repository and upserts the supported resource kinds found at the specified path.

```yaml
apiVersion: unified-cd/v1
kind: AppSource
metadata:
  name: <string>                  # required
  annotations:                    # optional
    <key>: <value>
spec:
  repoURL: <string>               # required — Git repository URL (https://, http://, ssh://, or scp-like git@host:path)
  targetRevision: <string>        # required — branch, tag, or commit SHA (must start alphanumeric)
  path: <string>                  # required — directory path inside the repo
  syncPolicy:
    interval: <duration>          # polling interval (default: 5m, minimum: 1m)
    prune: <bool>                 # delete resources from DB when removed from the repo (default: false)
```

### Fields

| Field | Type | Required | Description |
|---|---|---|---|
| `metadata.name` | string | Yes | Unique AppSource name |
| `metadata.annotations` | map[string]string | No | Arbitrary key/value metadata |
| `spec.repoURL` | string | Yes | Git repository URL |
| `spec.targetRevision` | string | Yes | Branch name, tag, or full commit SHA |
| `spec.path` | string | Yes | Directory within the repo to scan for `.yaml`/`.yml` files (recursive) |
| `spec.syncPolicy.interval` | string | No | How often to check for changes (e.g. `5m`, `1h`). Default: `5m`, minimum: `1m` |
| `spec.syncPolicy.prune` | bool | No | If `true`, resources that are removed from the repo are deleted from the controller. Default: `false` |
| `spec.syncPolicy.allowManualOverride` | bool | No | If `true`, disables managed-resource protection for this AppSource's resources (direct apply/delete is allowed). Default: `false` |

### Git field constraints

`spec.repoURL`, `spec.targetRevision`, and `spec.path` flow into a `git`
subprocess argv, so they are restricted to prevent git option injection and
unsupported/dangerous transports. Validation runs twice: once at apply time
(`unified-cli apply` / REST API writes), and again by the AppSource
reconciler every time it reads a spec back out of the store before using it
to build a `git` command — so rows written before this validation existed,
or inserted directly against the store, are still caught before they ever
reach a git-exec site.

- **`spec.repoURL`** must use `https://`, `http://`, `ssh://`, or the
  scp-like `git@host:` form. A schemeless URL, a `-`-leading URL, or a
  `file://`/`ext::` transport is rejected:
  - `repo URL %q must not start with '-'`
  - `repo URL %q must use https://, http://, ssh://, or scp-like user@host: form`

  For the scp-like form, the host component must also start alphanumeric —
  a dash-leading host (e.g. `git@-x:...`) is rejected so it can't smuggle an
  ssh option such as `-oProxyCommand=...`.

  **No embedded credentials.** `spec.repoURL` must not carry a secret. Any
  userinfo on an `http://` or `https://` URL (`https://user:pass@host/...`,
  `https://token@host/...`) and any password on an `ssh://` URL
  (`ssh://git:pass@host/...`) is rejected with a `400`:
  `repo URL must not embed credentials (userinfo is only allowed as a bare user name on ssh:// and scp-like URLs); store the token or key in a GitCredential for the host instead`.
  A bare user name without a password stays valid for SSH
  (`ssh://git@host/org/repo.git`, `git@host:org/repo.git`). Put the token or key
  in a [GitCredential](git-credential.md) for the host instead. As defense in
  depth, the API, CLI (`get`, `list`, `export`) and Web UI also strip userinfo
  from every `repoURL` and URL-bearing error they show, and on startup the
  controller rewrites any previously stored credential-bearing URL (see the
  [migration guide](../../operator-manual/migrations/2026-10-29-appsource-url-credentials.md)).

- **`spec.targetRevision`** must match the ref charset `[A-Za-z0-9._/+-]`
  and start with an alphanumeric character. This allows branch names, tag
  names, and full commit SHAs, but rejects relative-ref syntax (`HEAD~1`,
  `@{upstream}`) and anything `-`-leading (which could be parsed as a git
  option):
  - `git ref %q contains invalid characters (must start alphanumeric; allowed: A-Z a-z 0-9 . _ / + -)`

- **`spec.path`** must not start with `-`:
  - `spec.path %q must not start with '-'`

### Managed-resource protection

Resources synced by an AppSource (listed in its managed resources) are
protected from direct modification: `unified-cli apply` and REST API
writes/deletes targeting them are rejected with **409 Conflict**, keeping Git
the source of truth. The error names the managing AppSource and its repoURL.

To edit such a resource, change it in the Git repository and let the AppSource
sync it. To intentionally allow manual overrides (e.g. during an incident),
set on the AppSource:

```yaml
spec:
  syncPolicy:
    allowManualOverride: true
```

Notes:

- Matching is exact on `{kind, qualified name}`.
- An AppSource that manages **itself** (app-of-apps root) can always be
  re-applied directly, so a broken Git state stays repairable.
- The guard fails closed: if the controller cannot check the management state
  (DB error), the write is rejected.
- The permission check runs **before** the guard. A caller without `job.configure`
  (or `job.delete`) on the job's folder gets a `403`/`404` and never sees the
  managing AppSource's name or repository URL; a caller with the permission
  gets the `409`.

### Folder grants do not apply to synced jobs

Per-folder permissions (`oidc.permissions.folders`, see
[Authorization](../../operator-manual/authorization.md)) govern what people do
through unified-cd's own API and Web UI. They do **not** police what an
AppSource writes: the reconciler upserts synced jobs as the system, into
whatever folders the repository layout produces (a job's folder is the
directory of its file relative to `spec.path`, and those directory names are
not validated), and no folder grant is consulted. Anyone who can push to the
AppSource's repository can therefore place jobs in **any** folder. The Git
host governs who may write which directory: use branch protection,
CODEOWNERS and review rules there. Once synced, the jobs are visible and
actionable through the API only to callers whose folder grants cover them.

### Migrating manually-applied resources to Git

1. `unified-cli export -o ./exported --unmanaged-only`
2. Commit the directory to a Git repository.
3. Apply an AppSource whose `path` points at the exported directory.
4. On the first sync each resource is upserted under its existing name and
   recorded as managed — no manual deletion is needed, and from then on the
   resources are protected from direct writes. Within a sync, Jobs and
   GitCredentials are applied before Schedules and WebhookReceivers, so a
   Schedule or WebhookReceiver that references a Job by name resolves
   correctly on the very first sync regardless of file path order.

### Sync behavior

1. The controller clones or fetches the repository at every `interval`.
2. All `.yaml`/`.yml` files under `path` are scanned recursively.
3. AppSource syncs `Job`, `Schedule`, `WebhookReceiver`, `GitCredential`, `AppSource`, `Vars`, `AgentVolume`, and `PodTemplate` documents found (recursively) under `spec.path`. A file may hold several documents separated by `---`, as with `unified-cli apply -f`; each document is applied as its own resource, and empty documents (a leading or trailing `---`, or a comment-only document) are ignored. Documents of other kinds, or documents that fail to parse or validate, are skipped on their own with a warning that names the file and the 1-based document number; the rest of the file and the rest of the sync continue. A file that is not valid YAML (a syntax error in any document) is skipped whole: none of its documents are applied, including those before the error, and one warning names the file and the failing document. Resources that such a file provided on an earlier sync are kept: while any file is skipped this way the sync prunes nothing, even with `prune: true`, and logs `appsource reconciler: pruning skipped because a file with an invalid YAML stream was skipped`. Fix the file and pruning resumes on the next sync.
4. Documents are applied in two passes — GitCredentials and Jobs first, then Schedules, WebhookReceivers, AppSources, Vars, AgentVolumes, and PodTemplates — so cross-references (e.g. a Schedule's `job`) resolve on the first sync, even when the Schedule appears before its Job in the same file. Within each pass, documents are processed in sorted path order, then in document order within a file. If two documents declare the same kind and name, the first in that order wins and the rest are skipped with a warning. All documents of a file take the file's directory, so a `Job` in `team-a/ci.yaml` is qualified as `team-a/<name>` regardless of its position in the file.
5. If `prune: true`, resources that were previously managed by this AppSource but no longer appear in the repo are deleted (except while a file is skipped for a YAML syntax error, see step 3). Pruning a nested `AppSource` removes only that AppSource; the resources it managed are left in place (non-cascading, matching Argo CD's default).

Do not manage the same resource from two AppSources — the last sync wins.

!!! warning "Anyone who can push to the repository can use every secret"
    The reconciler applies the repository's contents as the system, with no permission check of its own. A person who can push to the synced path can therefore add a Job that references any secret by name and sends it anywhere, or a GitCredential that binds an existing secret to a host of their choosing. This is the same reach anyone who can create a job already has, because secret names are global (see [Authorization](../../operator-manual/authorization.md)). Protect the synced path with the Git host's branch protection and review rules, and run separate deployments if teams must not see each other's secrets.

!!! warning "Anyone who can push to the repository can create PodTemplates"
    A `PodTemplate` document is applied as the system too, so `podtemplate.write` is not consulted. A person who can push to the synced path can create or change a [PodTemplate](pod-template.md), including one that sets `serviceAccountName`, and any job can name any template. The only control left after that is the Kubernetes agent's `podTemplatePolicy`, which refuses what the agent's operator has not allowed (see [Pod template policy](../../operator-manual/kubernetes-integration.md#pod-template-policy)). Protect the directory that holds your templates with branch protection or CODEOWNERS, and keep `podTemplatePolicy.allowServiceAccounts` as short as you can.

**Private repositories:** authentication is resolved automatically by matching the host of `spec.repoURL` against a registered [GitCredential](git-credential.md#gitcredential) (`spec.host`). There is no per-AppSource credential field — register a `GitCredential` for the repo's host and it applies to every AppSource (and `git://` template) using that host. A credential with `controllerUse: false` is skipped; among the remaining credentials for the host, the most recently updated one wins (see [`controllerUse`](git-credential.md#controlleruse)). A `githubApp` credential needs an `https://` `repoURL`: with an SSH or scp-form URL the sync fails with `GitCredential "<name>" (githubApp) needs an https repoURL`. It fetches with a `contents: read` token for that one repository (see [GitHub App credentials](git-credential.md#github-app-credentials)).

`secretRef` fields (on `GitCredential`/`WebhookReceiver`) reference a `StoredSecret` by name. Secret values are never stored in Git; create them with `unified-cli secret set` before syncing.

**Git operation limits:** each controller-side git operation (the `ls-remote` that checks for a new commit, and the fetch) is bounded by a timeout (`--git-timeout` / `UNIFIED_GIT_TIMEOUT`, default `5m`) and a repository size limit (`--git-max-repo-bytes` / `UNIFIED_GIT_MAX_REPO_BYTES`, default 1 GiB). When either trips, git is killed, the AppSource is marked `Failed` with the reason in `lastError` (for example `git operation timed out after 5m0s`), and the reconciler continues with the next AppSource; the failing one is retried on the next pass. See the [configuration reference](../../reference/configuration.md).

`spec.syncPolicy.interval` has a minimum of `1m`; values below that are rejected.

### Triggering a sync out of band

AppSource is poll-driven, but two mechanisms let you force a sync between ticks
(both reset `lastCommit` so the next reconciler tick re-syncs; neither waits for
the sync to complete):

```bash
# 1. Manual sync via the CLI (requires the bearer token)
unified-cli appsource sync my-pipelines

#    …or the equivalent raw API call
curl -X POST http://localhost:8080/api/v1/appsources/my-pipelines/sync \
  -H "Authorization: Bearer $TOKEN"
```

2. **Push-driven sync via a webhook** — point a Git provider's webhook at a
   [WebhookReceiver](webhook-receiver.md#webhookreceiver) whose `trigger.appSource` names this
   AppSource. This needs no admin token (it is authenticated by signature) and
   is the recommended way to make GitOps sync react to pushes instead of waiting
   for the poll interval.

### Examples

```yaml
---
# Public repository, track main branch
apiVersion: unified-cd/v1
kind: AppSource
metadata:
  name: team-pipelines
spec:
  repoURL: https://github.com/my-org/cd-definitions
  targetRevision: main
  path: jobs/
  syncPolicy:
    interval: 5m
    prune: false

---
# Private repository — auth resolved via a GitCredential whose spec.host matches github.com
apiVersion: unified-cd/v1
kind: AppSource
metadata:
  name: private-pipelines
spec:
  repoURL: https://github.com/my-org/private-ci
  targetRevision: production
  path: pipelines/
  syncPolicy:
    interval: 10m
    prune: true                   # delete jobs removed from the repo
```
