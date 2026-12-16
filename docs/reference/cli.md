# CLI Reference

Complete reference for the `unified-cli` command-line tool.

## Global Flags

These flags apply to all subcommands.

```
unified-cli [GLOBAL FLAGS] <subcommand>

  --config  string   Config file path (default: ~/.config/unified-cd/config.yaml)
  --server  string   Controller server URL (env: UNIFIED_SERVER)
  --token   string   Bearer token: the PAT the CLI sends (env: UNIFIED_TOKEN)
```

`UNIFIED_TOKEN` is the CLI's variable. The controller does not read it (it is ignored there with an error log).

**Resolution order** (highest priority first): `--flag` > environment variable > config file.
See [Configuration precedence](#configuration-precedence) below for details.

## Output formats

Read commands accept `-o, --output table|json|yaml` (default `table`, the
human-readable output described below, unchanged). `json` and `yaml` print the
controller's response itself (the same fields as the REST API, indented JSON or
YAML), so scripts can use `jq` or `yq` instead of parsing the table. An unknown
value is refused before any request is made:
`unsupported output format "x" (use table, yaml or json)`. The `(no ...)` text of an
empty table is not printed in `json` / `yaml`; an empty list prints as `[]` (also when the
controller answers `null`).

Commands with `-o`: `jobs list`, `jobs get`, `run list`, `run list-active`,
`run show`, `run outputs`, `run approvals`, `agent list`, `agent get`,
`agent runs`, `agent enrollment list`, `agent enrollment-policy get`,
`agent enrollment-policy list`, `agent identity get`, `token list`,
`secret list`, `webhook list`, `schedule list`, `appsource list`,
`appsource get`, `gitcredential list`, `podtemplate list`, `podtemplate get`,
`account list`, `serviceaccount list`, `artifact list`, `audit list`,
`jobs schedulability`, `whoami`, and
`authz show` / `authz explain`. Commands that already print a document
(`jobs show-yaml`, `run show-yaml`, `export`) and the write commands have no `-o`.
`run trigger` has its own, unrelated `--output KEY` flag.

`run show` makes two requests, so its `json` / `yaml` output is one object that
combines them: `{"run": <the run>, "steps": [<step report>, ...]}`. `steps` is
`[]` when the run has none.

`secret list` prints only `id`, `name` and `createdAt`, never a value, in every
format. `appsource list` / `appsource get` strip credentials from `repoURL`
in every format. `enrollment` and `token` listings never contain token values.

---

## Configuration precedence

Values are resolved in this order (highest wins):

1. Command-line flags (`--server`, `--token`)
2. Environment variables (`UNIFIED_SERVER`, `UNIFIED_TOKEN`)
3. Config file `~/.config/unified-cd/config.yaml` (written by `login`)

```bash
# Config file has server: http://localhost:8080
# The env var points at a bad port, but the flag wins, so this succeeds:
UNIFIED_SERVER=http://localhost:9 unified-cli --server http://localhost:8080 jobs list
# => (lists jobs — the --server flag beat both UNIFIED_SERVER and the config file)
```

---

## version

Print the unified-cli version (stamped at build time from the git tag; `dev`
for un-stamped local builds).

```bash
unified-cli version
```

---

## apply

Apply a YAML resource definition to the controller. Creates or updates the resource.

```
unified-cli apply -f <file> [--dry-run]

  -f, --file  string   Path to YAML file (required)
      --dry-run        Validate the YAML locally without applying it to the server
```

**Supported resource kinds:** `Job`, `Schedule`, `WebhookReceiver`, `GitCredential`, `AppSource`, `Vars`, `AgentVolume`, `PodTemplate`

Multi-document YAML (separated by `---`) is supported — all resources in the file are applied.
The CLI splits the file and sends one resource per request. Empty documents (a bare `---`, a
leading or trailing separator, or a comment-only document) are skipped, but still count in the
1-based document number shown in error messages; a file with no non-empty document fails with
`no YAML documents found in <file>`. The REST apply endpoints accept exactly one document per
request, see [Multi-document YAML](../operator-manual/migrations/2026-12-15-multi-document-yaml.md).

With `--dry-run` each document is parsed and validated locally (no server call,
no changes) and reported as valid, or the command exits non-zero on the first
error — useful as a lint gate in pull-request CI.

```bash
# Apply a single resource
unified-cli apply -f job.yaml

# Apply multiple resources in one file
unified-cli apply -f all-resources.yaml

# Validate without applying (e.g. in PR CI)
unified-cli apply -f job.yaml --dry-run

# Apply from stdin
cat job.yaml | unified-cli apply -f -
```

---

## jobs

Manage registered jobs.

### jobs list

```
unified-cli jobs list [-o table|json|yaml]
```

Lists all registered jobs.

```
hello          (2026-06-01)
build          (2026-06-15)
ci-pipeline    (2026-06-20)
```

### jobs get

```
unified-cli jobs get <name> [-o table|json|yaml]
```

Shows details of a job, including its input parameter definitions.

```
Name:        build
ID:          08c1779c-812f-4d68-9971-25ff3467637e
APIVersion:  unified-cd/v1
Updated:     2026-06-15 10:00:00
Inputs:
  image                (string, required)  container image name
  tag                  (string, default=latest)
```

### jobs show-yaml

```
unified-cli jobs show-yaml <name>
```

Prints the job's YAML definition as stored on the controller.

```bash
unified-cli jobs show-yaml build > build.yaml
```

### jobs schedulability

```
unified-cli jobs schedulability <name> [-o table|json|yaml]
```

Checks whether any registered agent can run the job, and if not, why. Use it
when a run stays `Queued`. It calls `GET /api/v1/jobs/<name>/schedulability`,
the same check behind the Web UI's "can't be scheduled" banner, and needs the
`job.read` permission.

The result is computed from the job definition and the agents' registered
capabilities, labels, and volumes. It says nothing about whether a matching
agent is busy, and labels or volume names that contain parameters
(`{{ ... }}`) are only resolved when a run is triggered, so they are not
checked (the output says so). The exit status is `0` when the job is
schedulable and non-zero when it is not, or when the request fails. With
`-o json` / `-o yaml` the exit status is the same.

```
$ unified-cli jobs schedulability build
Job build: NOT schedulable
Reason:        no registered agent provides capability pod
Capabilities:  pod
Agent labels:  (none)
Volumes:       (none)
Error: job build is not schedulable
```

A job in a folder is addressed by its full name (`team-a/build`). See
[Job stays Queued / unschedulable warning](../troubleshooting/runs-and-scheduling.md#job-stays-queued-unschedulable-warning)
for what each reason means.

### jobs delete

```
unified-cli jobs delete <name>
```

Deletes a job and all its run history (steps, logs, artifacts).

```bash
unified-cli jobs delete old-job
# => job "old-job" deleted
```

---

## run

Trigger and manage job runs.

### run trigger

```
unified-cli run trigger <job-name> [--param key=value ...] [--param-file FILE] [--wait] [--follow] [--timeout DURATION] [--output KEY ...]

  --param   string     Input parameter in key=value format (repeatable)
  --param-file FILE    File of key=value lines to use as params (--param overrides on conflict)
  --wait               Block until the run finishes; exit non-zero if it did not succeed
  --follow             Stream step logs while waiting (implies --wait)
  --timeout DURATION   Max time to wait, e.g. 30m (default: no timeout)
  --output KEY         After a successful wait, print this run output's value (repeatable; implies --wait)
```

Triggers a run of the specified job and prints the run ID. With `--wait` (or
`--follow`), the command then blocks until the run reaches a terminal state and
maps the outcome to its exit code, so it fits directly in a CI pipeline.

`--param-file` loads parameters from a `key=value` file (blank lines and `#`
comments are skipped); explicit `--param` flags override file values on conflict.

`--output KEY` prints a run-level output's value to stdout after the run
succeeds — handy for scripting (`URL=$(unified-cli run trigger deploy --output url)`).
When `--output` is used the run ID is written to stderr instead of stdout, so
stdout carries only the captured value(s).

**Exit codes (when waiting):** `0` succeeded · `1` failed · `2` cancelled ·
`124` wait timed out.

```bash
# Trigger with parameters
unified-cli run trigger build --param image=myapp --param tag=v1.0

# Capture the run ID
RUN_ID=$(unified-cli run trigger build --param image=myapp)

# CI one-liner: trigger, stream logs, and fail the step if the run fails
unified-cli run trigger build --param image=myapp --follow --timeout 30m

# Fire-and-wait without logs (just the exit code)
unified-cli run trigger deploy --wait
```

### run wait

```
unified-cli run wait <run-id> [--follow] [--timeout DURATION]

  --follow             Stream step logs while waiting
  --timeout DURATION   Max time to wait, e.g. 30m (default: no timeout)
```

Waits for an existing run to finish. Exit codes match `run trigger --wait`
(`0` succeeded · `1` failed · `2` cancelled · `124` timeout). Useful when the run
was started elsewhere (e.g. by a webhook or schedule) and you want to block on it.

```bash
RUN_ID=$(unified-cli run trigger build)
unified-cli run wait "$RUN_ID" --follow --timeout 20m
```

### run replay

```
unified-cli run replay <run-id>
```

Creates a new run from an existing run's **original spec snapshot** and params,
reproducing it exactly even if the job YAML has since been re-applied, and prints
the new run ID. This differs from the web UI's **Rerun** button, which re-triggers
with the job's *current* spec and the old params; the **Edit & rerun** button
does the same but first opens the run form so the params can be changed. Pipe the new ID to `run wait` to block on it.

```bash
NEW=$(unified-cli run replay run-abc123)
unified-cli run wait "$NEW" --follow
```

### run cancel

```
unified-cli run cancel <run-id>
```

Cancel a run that is Pending, Queued, or Running. The agent interrupts the
in-flight step (reported as `Cancelled`), `finally:` steps still execute,
and the run finishes as `Cancelled`.

```bash
unified-cli run cancel run-abc123
# => run "run-abc123" cancelled
```

### run list

```
unified-cli run list --job <job-name> [-o table|json|yaml]

  --job  string   Job name to list runs for (required)
  -o, --output  string   Output format: table (default), json or yaml
```

Lists recent runs for a job.

```
run-abc123   Succeeded   2026-06-20 10:00   manual
run-def456   Failed      2026-06-20 09:30   schedule:nightly-build
run-ghi789   Running     2026-06-20 11:00   webhook:github-push
```

### run list-active

```
unified-cli run list-active [-o table|json|yaml]
```

Lists all runs in Pending, Queued, or Running state across all jobs.

```
run-abc123   build    Running   2026-06-20 11:00   manual
run-def456   deploy   Queued    2026-06-20 11:01   webhook:github-push
```

### run show <run-id>

```
unified-cli run show <run-id> [-o table|json|yaml]
```

Shows the run's status, trigger source, timestamps, and input params, followed
by a per-step table (index, name, status, exit code). With `-o json` or
`-o yaml` it prints one object, `{"run": {...}, "steps": [...]}`, combining the
run and its step reports.

```
ID:          run-abc123
Job:         build
Status:      Succeeded
Triggered:   manual
Created:     2026-06-20 10:00:00
Updated:     2026-06-20 10:02:15
Params:
  image=myapp
  tag=v1.0
Steps:
  [0] checkout             Succeeded (exit 0)
  [1] build                Succeeded (exit 0)
  [2] deploy-gate          Approved
```

### run outputs

```
unified-cli run outputs <run-id> [-o table|json|yaml]
```

Shows run-level outputs reported by the job, one `key=value` per line
(sorted by key).

```bash
unified-cli run outputs run-abc123
# => imageDigest=sha256:abcd...
# => version=1.4.2
```

### run show-yaml

```
unified-cli run show-yaml <run-id>
```

Prints the YAML definition the run was executed with (the job spec snapshot
taken at trigger time).

```bash
unified-cli run show-yaml run-abc123 > run-spec.yaml
```

### run approvals

```
unified-cli run approvals <run-id> [-o table|json|yaml]
```

Lists the run's approval gates and their state
(`Pending` / `Approved` / `Rejected` / `TimedOut`).

```
[2]   deploy-gate   Approved   by alice at 2026-06-20 11:05:00
[4]   step[4]       Pending
```

Use [`approve` / `reject`](#approve-reject) (`unified-cli approve <run-id> <step-index>`)
to decide a pending gate.

### run delete

```
unified-cli run delete <run-id>
```

Deletes a run that has reached a terminal state (Succeeded, Failed, or Cancelled).

```bash
unified-cli run delete run-abc123
# => run "run-abc123" deleted
```

---

## approve / reject

Decide a pending approval gate on a run (see [`run approvals`](#run-approvals)
for listing pending gates).

```
unified-cli approve <run-id> <step-index> [--comment string]
unified-cli reject <run-id> <step-index> [--comment string]

  --comment  string   Optional comment recorded with the decision
```

```bash
unified-cli approve run-abc123 2
# => approved step 2 of run run-abc123

unified-cli reject run-abc123 2 --comment "needs a second review"
# => rejected step 2 of run run-abc123
```

---

## logs

Stream or retrieve logs for a run.

```
unified-cli logs [-f] [-t] [--step] [--only-step <step>]... [--tail <n>] <run-id>
unified-cli logs --grep <text> [-t] [--step] [--only-step <step>]... <run-id>
unified-cli logs --download <path|-> <run-id>

  -f, --follow       Follow log output until the run completes (polls every 300ms)
  -t, --timestamps   Prefix each line with its local HH:MM:SS timestamp
      --step         Prefix each line with its step name, e.g. [build]
      --only-step    Print only lines from the given step: a step name, a step
                     index, or System (the run-level stream). Repeatable and
                     comma-separated (--only-step build,test)
      --tail int     Print only the last N lines (N >= 1)
  -g, --grep text    Print only lines containing the text
      --download path  Save the run's complete log archive (ndjson) to path
                     ('-' writes to stdout) instead of printing the logs
```

`--timestamps` and `--step` combine as `HH:MM:SS [step] line`. With `--step`, the
run-level "System" stream is labelled `[System]` and each sidecar's own output is
labelled with its container name.

`--only-step` filters on the client, so it works against any controller. A name
matches every step with that name, including all matrix variants (they share one
index). A value that is not a step name is treated as a step index if it is a
non-negative integer, or as `System` (case-insensitive). An unknown name fails
with the list of available steps. With `-f` on a run that has not reported its
steps yet, the CLI keeps polling until the name appears and fails only if the run
finishes without it. It combines with `-t`, `--step` and `-f`.

`--tail` asks the controller for the size of the log and prints only the last
N lines, so a huge run does not have to be downloaded in full. It honours
`--only-step` (the last N lines of those steps), `-t` and `--step`. With `-f` it
prints the last N lines and then keeps following from there. Unlike the plain
output, `--tail` with `--only-step` fails at once on a name that matches no
step, even with `-f`, because the step list has to be known before the first
request. It also works for runs whose database log rows were trimmed to the
archive (`--log-trim-days`), where the controller serves the lines from the
archive; if the archive cannot be read, the command fails with the controller's
message (`log archive unavailable: ...`).

`--grep` runs the search on the controller and prints the matching lines in the
usual format, in log order. The match is a case-insensitive substring match on
the line text: there are no regular expressions, and `%` and `_` are ordinary
characters. At most 1000 matching lines are returned; when there are more, the
number found is reported on stderr (`showing the first 1000 of N matching
lines`). Nothing matching prints nothing and exits with status 0. `--grep`
combines with `-t`, `--step` and `--only-step` (only those steps are searched)
but not with `-f` or `--tail`.

`--download` saves the log archive the controller writes to the object store
after a run finishes (about 30 seconds later, and only when an object store is
configured) as newline-delimited JSON, one log line per line. It is the whole
log, unfiltered, so it cannot be combined with the other flags. If the run has
no archive yet (or does not exist) the command fails with `no log archive for
run <id> yet`; use plain `unified-cli logs` until it appears. The file is
written to a temporary file first, so a failed download leaves nothing behind.

```bash
# Print all available logs and exit
unified-cli logs run-abc123

# Only the last 100 lines, then keep following
unified-cli logs --tail 100 run-abc123
unified-cli logs --tail 100 -f run-abc123

# Find the lines mentioning "timeout" with their step, only in the "test" step
unified-cli logs --grep timeout --step run-abc123
unified-cli logs --grep timeout --only-step test run-abc123

# Keep the full log of a finished run
unified-cli logs --download run-abc123.ndjson run-abc123
unified-cli logs --download - run-abc123 | jq -r .line

# Follow live output until completion
unified-cli logs -f run-abc123

# Follow with timestamps and per-line step names (steps interleave)
unified-cli logs -f -t --step run-abc123

# Only the output of the "build" step (or steps 0 and 2, plus run-level lines)
unified-cli logs --only-step build run-abc123
unified-cli logs --only-step 0,2 --only-step System run-abc123

# Common pattern: trigger then follow
RUN_ID=$(unified-cli run trigger build --param image=myapp)
unified-cli logs -f "$RUN_ID"
```

Secret values that appear in output are automatically masked as `***`.

---

## secret

Manage encrypted secrets stored on the controller.

### secret set

```
unified-cli secret set <name> [value]

  -f, --file  string   Read value from file instead of argument or stdin
```

Creates or updates a secret (idempotent).

```bash
# Value as argument
unified-cli secret set DB_PASSWORD "mysecret"

# Value from file (SSH keys, certificates, multiline values)
unified-cli secret set DEPLOY_KEY -f ~/.ssh/id_rsa

# Value from stdin (avoids shell history)
echo -n "mysecret" | unified-cli secret set DB_PASSWORD

# Interactive (hidden input)
read -s SECRET && echo -n "$SECRET" | unified-cli secret set DB_PASSWORD
```

**Naming rules:** alphanumerics, underscores, and hyphens; must start with a letter or `_`.
Hyphenated names (e.g. `slack-webhook-url`) work with both `{{ secrets.NAME }}` and
`{{ .Secrets.NAME }}` template syntax — see [Secrets Management Guide](../user-guide/secrets.md).

### secret list

```
unified-cli secret list [-o table|json|yaml]
```

Lists secret names and creation dates. Values are never shown, in any output format.

```
DATABASE_URL    (2026-06-01)
DEPLOY_KEY      (2026-06-01)
API_KEY_PROD    (2026-06-10)
```

### secret delete

```
unified-cli secret delete <name>
```

```bash
unified-cli secret delete OLD_SECRET
# => secret "OLD_SECRET" deleted
```

---

## gitcredential

Manage Git credentials used for `git://` template URIs and AppSource repos.
There is no `set`/`create` subcommand — GitCredentials are created/updated with
`apply -f` (`kind: GitCredential`); the commands below operate on existing ones.

### gitcredential list

```
unified-cli gitcredential list [-o table|json|yaml]
```

```bash
unified-cli gitcredential list
# => github-bot   host=github.com secretRef=deploy-key type=sshKey controllerUse=true
# => gh-app       host=github.com secretRef=github-app-key type=githubApp appId=123456 installationId=7890123 controllerUse=true jobAccess=folders:team-a repos:acme/app,acme/infra-* perms:contents=write
```

Each line shows the host, the secret reference and the credential type. For a
`githubApp` credential it adds `appId`, `installationId` (`auto` when the
installation is looked up from the repository owner) and `apiURL` (only when
set). Every line shows `controllerUse`; `jobAccess` appears only when the
credential defines it, and `knownHosts=pinned` when SSH host keys are pinned.
The secret value and the private key are never printed.

`apply -f` validates a `kind: GitCredential` document client-side with the same
rules as the controller (including `githubApp`, `controllerUse` and
`jobAccess`) before sending it, and `export` writes the new fields back out.
The client-side check is strict: unknown keys and a missing or wrong
`apiVersion` are refused before anything is sent, so a GitCredential YAML that an
older CLI applied loosely may now need fixing.

Use a CLI that matches the controller for GitCredentials. A CLI older than the
GitHub App feature drops `controllerUse`, `githubApp` and `jobAccess` on `apply`
and `export`: re-applying through it resets `controllerUse` to `true`, and its
export loses those fields. A current CLI talking to an older controller (one
that sends no `controllerUse`) treats the credential as `controllerUse=true`, as
that controller does.

### gitcredential delete

```
unified-cli gitcredential delete <name>
```

```bash
unified-cli gitcredential delete github-bot
# => gitcredential deleted: github-bot
```

---

## schedule

Manage [Schedules](../user-guide/resources/schedule.md#schedule). Create/update a schedule with
`apply -f` (`kind: Schedule`); the commands below operate on existing ones.

### schedule list

```
unified-cli schedule list [-o table|json|yaml]
```

Lists all registered schedules.

```
nightly-build    cron=0 2 * * * job=build
weekly-report    cron=0 9 * * 1 job=report
```

### schedule delete

```
unified-cli schedule delete <name>
```

```bash
unified-cli schedule delete nightly-build
# => schedule deleted: nightly-build
```

---

## token

Manage Personal Access Tokens (PATs) for authentication.

### token create

```
unified-cli token create <name> [--account name] [--expires-in duration] [--role role] [--permission name]... [--enroll-label label]...

  --account     string   Create the token for this service account (default: your own account).
                         Naming another account requires token.manage or serviceaccount.token; naming your own service account does not. Refused for "admin" from another account.
  --expires-in  string   Token expiry duration (e.g. "720h", "8760h"). Defaults to tokens.defaultLifetime (2160h); refused above tokens.maxLifetime (8760h); PATs of the built-in admin account are capped at 720h.
  --role        string   Role ceiling for the token: admin, developer, or viewer.
                         Must not exceed your own global role; it is refused, never reduced.
  --permission  string   Permission ceiling, e.g. job.read. Repeatable. You must hold each one
                         (globally or on at least one folder). Cannot be combined with --role.
  --enroll-label string  Label bound for an enrollment-only token. Repeatable. Requires
                         --permission agent.enroll; the enrollment tokens the PAT creates may carry
                         only these labels. Entries must be non-empty and unique.
```

Generates a new PAT. The token value is shown only once. Every PAT belongs to an **account**:
yours (a human account created at your first SSO sign-in, or the service account you authenticate
as), or the service account named with `--account`. Every PAT expires: `--expires-in`, or
`tokens.defaultLifetime` (2160h) when omitted. A PAT may create PATs only for its own account (this is
how a CI token rotates itself, provided its service account holds `token.create`); creating one for another account needs `token.manage` or `serviceaccount.token`.

A PAT's permissions are always its account's permissions under the current config, intersected with the
ceiling; with neither `--role` nor `--permission` there is no ceiling (the token carries everything its
account has).
`--role` no longer reduces your request to your own role: a role above your own global role is refused with a `400`, so a script
discovers the problem at creation instead of at a later `403`. A user who holds only folder grants
has no global role and uses `--permission`. See [Authorization: Personal access tokens](../operator-manual/authorization.md#personal-access-tokens).

Names starting with `env:` or `system:` are reserved and rejected
(`token name "env:..." is reserved`).

Refusals, printed as `server error: <message>` (the HTTP status in parentheses):

| Message | Status | Cause |
|---|---|---|
| `cannot grant role "developer": it exceeds your global role "viewer"; use --permission to grant folder permissions you hold` | 400 | `--role` above your global role. With no global role the tail reads `it exceeds your global role (none)`. |
| `cannot grant permission "secret.write": you do not hold it` | 400 | A `--permission` you hold neither globally nor on any folder |
| `unknown role "x"` / `unknown permission "x"` | 400 | A misspelled `--role` / `--permission` |
| `role and permissions are mutually exclusive` | 400 | `--role` together with `--permission` |
| `permissions must not be empty` | 400 | An API request with `"permissions": []` |
| `expiresIn exceeds tokens.maxLifetime (<max>)` | 400 | `--expires-in` above `tokens.maxLifetime` (for example `8760h0m0s`); lower it, or set `tokens.maxLifetime: 0` on the controller |
| `expiresIn exceeds the 720h limit for the built-in admin account` | 400 | `--expires-in` above 720h for a PAT of the built-in `admin` account |
| `invalid expiresIn: ...` / `invalid expiresIn: must be positive` | 400 | An unparsable or non-positive `--expires-in` |
| `unknown service account "<sa>"` | 400 | `--account` names no enabled service account (check `unified-cli serviceaccount list` and the controller's `serviceAccounts`) |
| `PATs for the built-in admin account can only be obtained through the initial token or the recovery command` | 400 | `--account admin` from another account |
| `creating a token for another account requires the token.manage or serviceaccount.token permission` | 403 | `--account` without either permission |
| `cannot create a token: your identity has no account; log in again, then retry` | 403 | The caller has no account record (log in again) |
| `enrollLabels requires the agent.enroll permission` | 400 | `--enroll-label` without `--permission agent.enroll` |
| `enrollLabels must not contain empty entries` | 400 | A blank `--enroll-label` |
| `enrollLabels must not contain duplicates` | 400 | The same `--enroll-label` twice |
| `enrollLabels must be a subset of the creating token's enrollLabels` | 403 | You do not hold `agent.manage` and asked for a label outside your own enrollment-label bound (a creator with no bound can grant no labels) |
| `token name "env:x" is reserved` | 400 | A name starting with `env:` or `system:` |
| `cannot create a token: your OIDC token carries no "groups" claim; log in again so the token includes it, then retry` | 403 | Your CLI login's id_token has no roles claim while the config has group-keyed grants (log in again with a current CLI, which requests the roles-claim scope the server advertises) (`groups` is the configured `oidc.rolesClaim`) |
| `forbidden: missing permission "token.create"` | 403 | You do not hold `token.create` (add it in `oidc.permissions.global` for a folder-only user) |

Against a controller that predates `--permission`, the server ignores the field and would create a
full-role token. The CLI detects this (the response carries no `permissions`), revokes the
token immediately without printing it, and fails with
`the server does not support --permission (it ignored the requested permissions); the token was revoked; upgrade the controller`.
If the revoke itself fails, the error prints the token ID and tells you to revoke it manually
(`unified-cd token delete <id>`); the process exits non-zero either way.
If the server instead returns permissions that were not requested, the token is revoked too
(`the server returned permissions that were not requested; the token was revoked`). When you create
a token with a PAT, the server may return fewer permissions than requested (the ones you hold); the
CLI keeps that token and prints `warning: the token was narrowed to the permissions you hold: <list>` to stderr.

Against a controller that predates `--enroll-label`, the response carries no `enrollLabels`, so the CLI
revokes the token without printing it and fails with
`the server does not support --enroll-label; the token was revoked; upgrade the controller`.

```bash
unified-cli token create ci-bot
# => Token created (shown only once):
# =>
# =>   exc_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
# =>
# => Name: ci-bot  ID: 08c1779c-812f-4d68-9971-25ff3467637e  Role: developer
#    (Role is empty for an SSO user's token that has no --role ceiling)

# With expiry
unified-cli token create deploy-bot --expires-in 8760h

# With an explicit role ceiling (cannot exceed the caller's own global role)
unified-cli token create viewer-bot --role viewer

# With a permission ceiling (each one must be held by the caller)
unified-cli token create ci-trigger --permission job.read --permission run.trigger
# => Name: ci-trigger  ID: 5d0e...  Role:
# => Permissions: job.read, run.trigger

# An enrollment-only token bound to two labels (see Authorization: Enrollment-only PATs)
unified-cli token create provisioner --permission agent.enroll --enroll-label kind:linux --enroll-label pool:build
# => Name: provisioner  ID: 9b1e...  Role:
# => Permissions: agent.enroll
# => Enroll labels: kind:linux, pool:build
```

Use the printed token as a bearer token in CLI, API calls, or agent configuration.

### token list

```
unified-cli token list [-o table|json|yaml]
```

Lists the tokens you may see (IDs, names, account, ceiling and expiry only; values are never retrievable): your own
tokens with `token.create`, every token with `token.manage` (admin). Columns:

| Column | Meaning |
|---|---|
| `ID` | The PAT id (use it with `token delete`) |
| `NAME` | The name given at creation (not unique) |
| `ACCOUNT` | The account the PAT belongs to: the person's email (or `sub`) for a human account, `sa:<name>` for a service account |
| `CEILING` | The role, or the comma-separated permission list for a permission-ceiling token, followed by `enroll-labels=<labels>` for a token with an enrollment label bound |
| `EXPIRES` | The expiry date, or `never` for a PAT created before lifetimes were bounded (every new PAT has an expiry) |
| `CREATED` | The creation date, followed by ` by <actorId>` (`pat:<id>`, `oidc:<sub>`, `bootstrap`, `recovery`, or `break-glass` on rows from before accounts) when recorded |

The same id appears as `createdBy` in `GET /api/v1/tokens`.

```
ID                                    NAME       ACCOUNT        CEILING    EXPIRES     CREATED
a7c3fec8-1922-4278-b7ca-1ec489839a61  bootstrap  sa:admin                  2026-08-03  2026-07-04 by bootstrap
08c1779c-812f-4d68-9971-25ff3467637e  ci-bot     sa:ci-deploy   developer  2027-07-04  2026-07-04 by pat:3b1e7c52-...
```

An empty `CEILING` means the PAT carries everything its account has.

### token delete

```
unified-cli token delete <id>
```

Revokes a token immediately. With `token.create` you can revoke only your own tokens; any other id,
including another account's token, answers `server error: token not found`. `token.manage`
(admin) revokes any token.

```bash
unified-cli token delete 08c1779c-812f-4d68-9971-25ff3467637e
# => token "08c1779c-812f-4d68-9971-25ff3467637e" revoked
```

---

## bootstrap

Exchange the one-time initial admin token for an admin PAT. It needs the server URL but no credentials: the request carries no `Authorization` header.

```
unified-cli bootstrap [--initial-token value | --initial-token-file path] [--name name]

  --initial-token       string   The initial admin token (default: $UNIFIED_INITIAL_ADMIN_TOKEN)
  --initial-token-file  string   Read the initial admin token from this file
  --name                string   Name of the PAT (default "bootstrap")
```

`--initial-token` and `--initial-token-file` are mutually exclusive. The PAT belongs to the built-in `admin` account, is valid for 30 days and is printed on stdout (nothing else is printed there, so `export UNIFIED_TOKEN="$(unified-cli bootstrap)"` works).

```bash
export UNIFIED_SERVER=https://cd.example.com
unified-cli bootstrap --initial-token-file /etc/unified-cd/initial-admin-token
```

Refusals are printed as `server error: <message>`:

| Message | Status | Cause |
|---|---|---|
| `invalid or already used initial token` | 401 | A wrong value, or the token was already exchanged (the two are not distinguished) |
| `too many bootstrap attempts` | 429 | More than 5 attempts per minute from one client address; wait and retry |
| `the built-in admin account is disabled; enable it or use the recovery command` | 409 | `serviceAccounts.admin.enabled` is `false` and no recovery lease is running; the token is not consumed |
| `token name "env:x" is reserved` | 400 | `--name` starts with `env:` or `system:` |

If the exchange consumed the token but the PAT could not be created, or the PAT was lost, use [`<controller binary> admin recover`](#controller-admin-recover). See [Authorization: Built-in admin account and recovery](../operator-manual/authorization.md#built-in-admin-account-and-recovery).

---

## account

List accounts, and disable or enable human accounts. Needs the `account.manage` permission (admin bundle); other callers get `403 forbidden: missing permission "account.manage"`.

### account list

```
unified-cli account list [--kind human|service] [-o table|json|yaml]
```

Prints `ID KIND NAME EMAIL DISABLED LAST SEEN ISSUER` (`-o json` / `-o yaml` print the accounts as the controller returns them). ISSUER is the OIDC issuer a human account is bound to (`-` for a service account). See [Switching identity providers](../operator-manual/authentication.md#switching-identity-providers). A human account's name is its email (or `sub`); a service account's name is its name in `serviceAccounts`.

### account delete

```
unified-cli account delete <id>
```

Deletes a human account together with its sessions and PATs; this cannot be undone. Service accounts (declared in `serviceAccounts`) and the account the request is made as are refused (`400`). The person's next SSO login creates a new account. **Deleting is not a ban:** deleting a disabled account removes the block, and a person the IdP still admits signs in again and gets a new, enabled account. To keep someone out, keep the account disabled (or remove them from the IdP or from the permissions) instead of deleting it. The audit row of the delete (`account.delete`) records the deleted account's id, `sub`, email, issuer, whether it was disabled, and how many PATs and sessions went with it. On a replica other than the one that handled the request, a bearer id_token already cached for the deleted account can still be accepted for up to 1 minute, while a refused one can keep being refused for up to 1 minute; PATs and sessions stop at once everywhere. Use it when an old IdP's account must not be inherited by a different person with the same `sub`; see [Switching identity providers](../operator-manual/authentication.md#switching-identity-providers). Needs `account.manage`; audited as `account.delete`.

### account disable / enable

```
unified-cli account disable <id>
unified-cli account enable <id>
```

Disabling a human account refuses all of its PATs and sessions at once (`forbidden: account disabled`) and refuses a new SSO sign-in. It takes effect immediately on the replica that handled the request; other replicas refuse the person's CLI id_token within 1 minute (sessions and PATs are refused immediately everywhere). `enable` reverses it.

Service accounts cannot be toggled here: `server error: service accounts are enabled and disabled in serviceAccounts`. Remove the entry from the controller config (or set `serviceAccounts.admin.enabled: false` for the built-in `admin`) and restart.

```bash
unified-cli account list --kind human
unified-cli account disable 6f0c1d2e-...
# => account 6f0c1d2e-... disabled
```

## serviceaccount

```
unified-cli serviceaccount list [-o table|json|yaml]
```

An alias for `account list --kind service`. Create a service account's PAT with [`token create --account <name>`](#token-create).

---

## controller admin recover

This is a command of the controller binary, not of `unified-cli`. The binary is called `controller` in the release archives (`controller.exe` on Windows) and in the container image (`/controller`), and `bin/unified-cd-controller` when you build with `make build`; this page writes `<controller binary>` for whichever applies. It prints a short-lived PAT of the built-in `admin` account straight from the database, for when nobody can sign in. Running the controller with no subcommand still starts the server.

```
<controller binary> admin recover [-f config] [--dsn dsn] [--ttl duration] [--enable-admin]

  -f              string   Controller config file (YAML); same effective configuration as the server (env and config file)
  --dsn           string   PostgreSQL DSN (env: UNIFIED_DB_DSN)
  --ttl           duration Lifetime of the PAT (default 1h, maximum 24h)
  --enable-admin           Enable the built-in admin account until the PAT expires, even if the configuration disables it
```

- It connects to the database with the controller's normal configuration; reaching the database is the gate. It never starts the HTTP server. Run it with the same configuration as the server: the same `-f` file and the same environment (database DSN, `serviceAccounts`, `tokens`). A different config can pick a different database or a different `admin.enabled` decision.
- The PAT goes to stdout; a line with its expiry goes to stderr. It writes an audit row with actor `recovery`.
- `--enable-admin` stores a lease equal to the PAT's expiry and replaces any existing lease. While the lease runs, every previously minted, unexpired `admin` PAT works again, not only the new one. Without it, a configuration that sets `serviceAccounts.admin.enabled: false` makes the command refuse: `the built-in admin account is disabled in the configuration; pass --enable-admin`. The config stays the long-term authority: after the PAT expires, `admin` is disabled again.
- `--ttl` above 24h is refused: `--ttl must not exceed 24h`.

Run it where the controller runs:

```bash
# release archive (use ./bin/unified-cd-controller after make build)
./controller admin recover -f /etc/unified-cd/controller.yaml
# Docker Compose
docker compose -f deployments/docker/docker-compose.yaml exec controller /controller admin recover
# Kubernetes
kubectl -n unified-cd exec deploy/unified-cd-controller -- /controller admin recover -f /etc/unified-cd/controller-config.yaml
```

The controller's `--token` and `--allow-default-token` flags are deprecated and ignored.

---

## artifact

List and download artifacts uploaded by a run's steps (via `uploadArtifact`).
Artifacts are stored on the controller as tar+zstd archives; `artifact download`
fetches and extracts the archive for you.

### artifact list

```
unified-cli artifact list <run-id> [-o table|json|yaml]
```

Lists artifact names produced by the run.

```bash
unified-cli artifact list run-abc123
# => cli-art
```

### artifact download

```
unified-cli artifact download <run-id> <name> [--dest DIR]

  --dest  string   Destination directory (default: current directory)
```

Downloads the named artifact and extracts its tar+zstd archive into `--dest`
(or the current directory if `--dest` is omitted).

If the controller is configured with `objectStore.artifactDownload: redirect`, it answers with a redirect to a
presigned object-store URL and the CLI follows it. The CLI sends the `Authorization` header only to the
controller's own host: it drops it on any redirect to a different host (including a subdomain of the
controller's), and the presigned URL carries its own short-lived credentials.

```bash
# Extract into the current directory
unified-cli artifact download run-abc123 cli-art
# => extracted cli-art of run run-abc123 to .

# Extract into a specific directory
unified-cli artifact download run-abc123 cli-art --dest ./out
# => extracted cli-art of run run-abc123 to ./out
```

---

## export

Export all resources (Jobs, Schedules, WebhookReceivers, GitCredentials,
Vars, AgentVolumes, PodTemplates, AppSources) as one YAML file per resource:

```bash
unified-cli export -o ./exported/
```

- Jobs are written at their qualified path (`team-a/build` → `team-a/build.yaml`)
  so the output directory can be committed to Git and pointed at by an
  AppSource `path` directly — re-importing reproduces the same names.
- Non-Job kinds go under `schedules/`, `webhookreceivers/`,
  `gitcredentials/`, `vars/`, `agent-volumes/`, `pod-templates/`, `appsources/`.
- `--unmanaged-only` exports only resources not already managed by an
  AppSource (useful for migrating manually-applied resources to Git).
- `--force` allows writing into a non-empty directory.
- Secret **values** are never exported (they are not retrievable via the API);
  re-create them with `unified-cli secret set` after a restore.
- Output is regenerated from the stored spec: comments and key order of the
  originally applied YAML are not preserved.

---

## appsource

Manage GitOps [AppSources](../user-guide/resources/app-source.md#appsource). Create/update an AppSource
with `apply`; the commands below operate on existing ones.

### appsource sync

```
unified-cli appsource sync <name>
```

Forces a re-sync: resets the AppSource's `lastCommit` so the next reconciler
tick (≤30s) re-syncs from Git. Returns immediately — it does not wait for the
sync to finish. This is the CLI equivalent of `POST /api/v1/appsources/<name>/sync`.

```bash
unified-cli appsource sync my-pipelines
# => appsource sync scheduled: my-pipelines
```

### appsource list

```
unified-cli appsource list [-o table|json|yaml]
```

```bash
unified-cli appsource list
# => my-pipelines   repo=https://github.com/acme/pipelines rev=main lastCommit=abc1234
```

### appsource get

```
unified-cli appsource get <name> [-o table|json|yaml]
```

Shows repoURL, targetRevision, path, last synced commit, and last sync time.

### appsource delete

```
unified-cli appsource delete <name>
```

Removes the AppSource. Jobs it previously synced are left in place (they are not
pruned by deletion).

---

## podtemplate

Manage PodTemplates, the named pod templates that jobs reference by name.
Create/update one with `apply -f` (`kind: PodTemplate`); the commands below
operate on existing ones.

### podtemplate list

```
unified-cli podtemplate list [-o table|json|yaml]
```

Lists registered PodTemplates with their class (`portable` or
`kubernetes-only`) and last update time.

```
NAME   CLASS            UPDATED
build  portable         2026-12-01 10:00:00
gpu    kubernetes-only  2026-12-02 09:30:00
```

### podtemplate get

```
unified-cli podtemplate get <name> [-o table|json|yaml]
```

With `-o json` or `-o yaml` it prints the controller's PodTemplate record
(`name`, `spec`, `class`, `reason`, `usedByJobs`) instead of the manifest
document.

Prints the PodTemplate as a `kind: PodTemplate` YAML document, followed by
comment lines giving its class and reason, and how many applied jobs name it:

```
# class: kubernetes-only (<reason>)
# used by 2 job(s)
```

### podtemplate delete

```
unified-cli podtemplate delete <name> [--yes]
```

Deletes a PodTemplate. If applied jobs still name it, the command exits
non-zero without deleting, because each such job's next run would fail:

```
PodTemplate "gpu" is named by 2 applied job(s); their next run will fail with: PodTemplate "gpu" is not declared. Re-run with --yes to delete it anyway
```

Pass `--yes` to delete it anyway. After a successful delete the command prints how many applied
jobs named the template:

```
pod template deleted: gpu (it was named by 2 applied job(s))
```

---

## webhook

Manage [WebhookReceivers](../user-guide/resources/webhook-receiver.md#webhookreceiver). Create/update a
receiver with `apply -f` (`kind: WebhookReceiver`); the commands below
operate on existing ones.

### webhook list

```
unified-cli webhook list [-o table|json|yaml]
```

Lists registered webhook receivers.

```
github-push    (2026-06-01)
gitlab-push    (2026-07-01)
```

### webhook delete

```
unified-cli webhook delete <name>
```

Deletes a webhook receiver. Payloads sent to its `/webhook/<name>` URL will
return 404 afterwards.

```bash
unified-cli webhook delete github-push
# => webhook receiver "github-push" deleted
```

---

## audit

View the audit log. Requires the `audit.read` permission (admin bundle only); other callers get `403 forbidden: missing permission "audit.read"`.

### audit list

```
unified-cli audit list [--limit int] [--offset int] [-o table|json|yaml]

  --limit       int     Max number of entries to show (server default: 100)
  --offset      int     Skip this many of the newest entries (default: 0)
  -o, --output  string  Output format: table (default), json or yaml
```

`--offset` pages back through history: `--limit 100 --offset 100` is the second
page of 100 entries.

Prints a table of time, actor, action, resource, status, permission,
grantedBy, and actorId, newest first. `permission` is the permission that was
checked and `grantedBy` the grant that allowed it; both show `-` when not
recorded, and `grantedBy` is `-` on a denied request. `actor` is only a display
name (PAT names are not unique); `actorId` (`pat:<id>`, `oidc:<sub>`,
`bootstrap`, `recovery`, `agent:<id>`; `break-glass` on old rows) is the stable identity and is `-` for rows written
before it was recorded. See [Audit log](../operator-manual/audit.md#actor-identity).

```bash
unified-cli audit list --limit 5
# => 2026-07-04T09:12:00Z   bootstrap   token.create   token/ci-bot    200   token.create   sa:admin              pat:3b1e7c52-...
# => 2026-07-04T09:10:41Z   ci-bot      run.cancel     run/run-abc123  200   run.cancel     sa:ci-deploy        pat:9d04f6a1-...

# the next page back in time
unified-cli audit list --limit 5 --offset 5
```

---

## authz

Inspect the authorization policy. Requires the `authz.read` permission, which
only the `admin` bundle holds (it can also be granted on its own in
`oidc.permissions.global`); other callers get
`403 forbidden: missing permission "authz.read"`.

### authz show

```
unified-cli authz show [-o table|yaml|json]
```

Prints the policy as the controller resolved it at startup, never the raw
config file: the built-in role bundles, every `roleMap` / `userMap` entry and
`defaultRole` with the role it resolves to (a value that is not a known role is
marked `ignored` for `roleMap`, where it never matches, and `denies login` for `userMap` or `defaultRole`, where the user is denied), and every `oidc.permissions` entry in file order with the
grant as written and its expansion at that scope. It contains no secrets and no
per-user data. The default `-o table` has the sections `BUNDLES`, `LEGACY`, `GLOBAL`
and `FOLDER <name>` with the columns `SUBJECT  NAME  GRANT  PERMISSIONS`; `-o json` and
`-o yaml` print the server's answer. Any other format is refused before a request is
made: `unsupported output format "x" (use table, yaml or json)`. Without OIDC only the
bundles are listed. Entries keep their file order, with group entries before user entries
within a scope; the `roleMap` / `userMap` entries are sorted by key.

### authz explain

```
unified-cli authz explain (--user string | --group string...) [--job string | --folder string] [-o table|yaml|json]

  --user    string   User to explain; matched as both email and sub
  --group   string   Group of the identity (repeatable); when given it is used as the group list
  --job     string   Explain at this job (it need not exist)
  --folder  string   Explain at this folder, as a job directly inside it would be
```

Prints the permissions the identity holds at the scope and every grant that
gives each one (joined with `; `), using the same `grantedBy` strings as the
audit log. Without `--group`, the groups of the user's latest browser login are
used (`groups (login)`); with none stored the group list is empty
(`groups (none)`). `--job` and `--folder` are mutually exclusive; with neither
the scope is global. `explain` describes an identity, not a token: a PAT's
ceiling is not applied. `--user` is matched exactly. When it is the `sub` or the stored email of a known
account, the account's stored email and its verified flag are used, the same rule a login applies: an email
key of `userMap` or `permissions.*.users` matches case-insensitively only when the IdP reported that email
as verified (`email_verified` true). For a user without an account the email is matched exactly.

```bash
unified-cli authz explain --user dev@example.com --group my-org:team-a --job team-a/build
# => identity       dev@example.com
# => groups (request)  my-org:team-a
# => scope          job team-a/build
# => global role    -
# => login allowed  true
# =>
# => PERMISSION   GRANTED BY
# => job.read     folder:team-a (groups["my-org:team-a"])
# => job.configure  folder:team-a (groups["my-org:team-a"])
# => ...
```

At least one of `--user` / `--group` is required (`user or groups is required`), and
`--job` / `--folder` cannot be combined (`job and folder are mutually exclusive`). A
`--folder` is validated like a config folder key. The table also prints `global role`
(the legacy `roleMap` / `userMap` / `defaultRole` result, `-` if it denies) and
`login allowed`, the login rule from [Authorization](../operator-manual/authorization.md#how-a-callers-permissions-are-resolved).
Within a scope, group grants are listed before user grants.

The same data is available as `GET /api/v1/authz/policy` and
`POST /api/v1/authz/explain` (body `{"user", "groups", "job", "folder"}`).
Allowed calls are not written to the audit log; denied calls are.

---

## whoami

```
unified-cli whoami [-o table|json|yaml]
```

Asks the controller (`GET /api/v1/auth/me`) who the current credentials are
and what they may do. It works for any authenticated caller (PAT, OIDC bearer
token, or session) and needs no particular permission. Use it to check which
server and identity the CLI is using, or to see why a command was refused with
`403 forbidden: missing permission "..."`. The token itself is never printed.

```
$ unified-cli whoami
Server:       https://cd.example.com
Name:         alice@example.com
Auth method:  session
Role:         -
Email:        alice@example.com
Subject:      5f2c1a0e-0000-4000-8000-000000000001
Account ID:   9b2f7c1d-0000-4000-8000-000000000010

SCOPE	PERMISSIONS
global	job.read, run.read
folder team-a	job.apply, run.trigger
```

`Auth method` is how the token was recognised: `pat`, `oidc` (an id_token
bearer) or `session`. `Role` is the legacy global role (`admin`, `developer`,
`viewer`) and is `-` for a caller admitted only by permission grants. The
`global` row lists permissions that apply everywhere, and each `folder` row
lists permissions that apply only to jobs under that folder. See
[Authorization](../operator-manual/authorization.md).

---

## login

Authenticate using OIDC (SSO) and save the token to the config file (the `--config`
path when given; existing `headers` and `headerCommands` in the file are kept). The default is the device
flow; `--browser` uses the controller's browser SSO instead.
The server is `--server`, else `UNIFIED_SERVER`, else the `server` field of the config file
(so a plain `unified-cli login` re-logs in to the server saved by an earlier login); with none of
them, `login` fails with `server URL is not set; use --server flag, set UNIFIED_SERVER, or set
'server' in config file`.
Extra headers (`-H` / `--header`, `$UNIFIED_HEADER`, `headers` in the config file) are sent to the
server `login` uses (never to another server named in the config file) and never to the identity
provider.
`headerCommands` from the config file apply to `login` as well (see [Header commands](#header-commands)):
the first request to the server's host and port runs the command, so a login through an
authenticating proxy works. The command's output goes only to that host and port; an identity provider on
a different host or port never receives it.
For every command, extra headers go only to the server's host and port; a server URL
without a port means the scheme's default port (443 for `https`, 80 for `http`), so
another service on the same host and a different port never receives them.

```
unified-cli login [--server <url>] [--browser]

  --server     string   Controller server URL (default: $UNIFIED_SERVER, then
                        the config file's `server`)
  --browser             Log in through the controller's browser SSO with a loopback callback
                        instead of the device flow
  --issuer     string   OIDC issuer URL (auto-discovered from server if omitted)
  --client-id  string   OIDC device flow client ID (auto-discovered if omitted)
```

`--browser` needs a browser on the same machine as the CLI: the IdP's redirect goes to a listener on the CLI's `127.0.0.1` port. Over SSH, or from WSL when the browser is on the Windows side and WSL does not forward localhost, the redirect never arrives and the CLI ends with `timed out after 5m0s waiting for the browser login`; use the default device flow there (see [Authentication](../operator-manual/authentication.md#cli-login-with-the-browser-browser)).

`--browser` cannot be combined with `--issuer` or `--client-id`. It requires a
controller with browser SSO enabled (`oidc.clientSecret` set); otherwise it fails with
`browser login is not configured on this server`, and a controller that predates this
feature gives `this server does not support browser login for the CLI; upgrade the
controller or use the device flow`. The CLI opens your browser (the URL is also
printed) and waits up to 5 minutes. The browser first shows a confirmation page
("Sign in unified-cli on this computer (port N)?") that you must accept with
Continue; this guards against a start link planted by another local program. If the
login is refused (no role, or the IdP reports an error), the CLI stops with
`browser login was refused: <code>`. When the controller holds
`oidc.deviceClientSecret`, the device flow goes through the controller's relay, so
no secret is needed on the CLI, and `--issuer` / `--client-id` are then rejected
(`--issuer and --client-id cannot be used when the server relays the device flow`).
A login with `--issuer` or `--client-id` stores no refresh token. If the identity
provider's discovery has no device authorization endpoint (the direct path, or the
controller's relay), the device flow stops with `this identity provider does not
advertise a device authorization endpoint, so the device login is not available; use
"unified-cli login --browser" instead`; a provider that is merely unreachable still
fails as before (`device authentication error: server returned 502` via the relay,
`OIDC provider discovery error: ...` on the direct path). For `--browser`, the controller also sends
a PKCE S256 challenge to the identity provider and redeems the IdP code with the
matching verifier, so IdP clients that require PKCE work. A `--issuer` ending in `/`
(Auth0) is accepted: the slash is dropped when the discovery URL is built.

```bash
unified-cli login --server http://unified-cd.example.com
# => Open the following URL in your browser:
# =>   https://...
# =>
# => Waiting (user code: XXXX-XXXX)...
# =>
# => Logged in. Token saved to ~/.config/unified-cd/config.yaml
# => Expires: 2026-07-05T14:12:38Z
```

On success, the verifiable id_token (JWT) is written to the `token` field of
`~/.config/unified-cd/config.yaml`, and its expiry (the token's `exp`) is printed to
stdout. If the IdP issued a refresh token, it is saved too and the CLI refreshes the
id_token automatically: before each command, and before each request of a long-running
command such as `run trigger --wait` or `logs -f`, a token that expires within 60
seconds is refreshed first (at most once per 30 seconds, so a token the IdP issues with a very short lifetime does not
cause a refresh on every request). A `GET` or `HEAD` without a body that still gets `401` is refreshed and retried
once; a `POST`, `PUT`, `PATCH` or `DELETE` is never retried. The CLI never refreshes a token that comes from `--token` /
`UNIFIED_TOKEN` or a personal access token, nor when `--server` / `UNIFIED_SERVER` differs from the server stored in the
config. Refreshes read the config file first, so a running command picks up a login done in another terminal at its next
refresh and continues as that identity. A
failed refresh prints `token refresh failed: <reason>; run "unified-cli login" again`
once to stderr and the command still runs (with the old token). If the IdP issued no refresh token, `login`
prints `the identity provider issued no refresh token; you will need to log in again
when the token expires` (Dex default lifetime: about 24 hours; Google's is expected to be about 1 hour, not verified);
re-run `login` when the token expires. If the server has no SSO configured, `login`
instead prompts for an existing PAT (see [`token create`](#token-create)) and stores
that instead.

See the [Authentication Guide](../operator-manual/authentication.md) for full SSO setup details.

---

## logout

Revoke the stored refresh token and clear the saved login.

```
unified-cli logout
```

When a refresh token is stored and the server advertises a `revocation_endpoint`, the
CLI asks the IdP to revoke it (directly, or through the controller for relayed and
browser logins). It then clears `token`, `refreshToken`, `tokenExpiry`, `loginClient`
and `loginRelay` from the config file and keeps `server`, `headers` and `headerCommands`. If the
revocation fails, it prints `warning: could not revoke the refresh token: <reason>` and
still clears the local tokens. When a refresh token was stored but the server advertises
no `revocation_endpoint`, it prints `warning: the identity provider has no revocation endpoint; the refresh token stays valid until it expires`.
After a PAT login it only clears the token.

```bash
unified-cli logout
# => Logged out.
```

---

## agent

Manage agents: issue enrollment credentials, and list, inspect, and monitor
registered agents. The agent itself runs as a separate binary
(`unified-cd-agent`), started directly or as a hand-configured system
service — see [Agent Identity and Enrollment](../operator-manual/agents.md#agent-identity-and-enrollment)
and [Configuration Reference: Agent](configuration.md#agent) for how to run
it. `--id` is optional; it defaults to the identity bound to a valid enrollment
token or persisted credential. `--credential-file` always defaults to
`$HOME/.unified-cd/<agent-id>/credential.json`. A valid explicit enrollment
token supplies the effective ID before local discovery. Without a token or
`--id`, the agent discovers exactly one ID-scoped default credential; if
multiple exist, select one explicitly with `--id` or `--credential-file`.
The former shared `$HOME/.unified-cd/credential.json` path is ignored unless
explicitly selected with `--credential-file`. See [the migration guide](../operator-manual/migrations/agent-id-scoped-credentials.md)
for existing installations.

An explicit VM `--agent-id` must use lowercase ASCII letters and digits with
internal `.`, `_`, or `-`, start and end with a letter or digit, and avoid
Windows reserved names such as `con` and `com1`. This applies to IDs issued for
the literal default credential directory. A legacy non-portable ID remains
usable when its credential is selected with an explicit `--credential-file`.

### agent list, get, runs

```
unified-cli agent list [-o table|json|yaml]
unified-cli agent get <agent-id> [-o table|json|yaml]
unified-cli agent runs <agent-id> [-o table|json|yaml]
```

List registered agents, show one agent (hostname, OS, labels, version, last
seen), or list the recent runs an agent claimed.

### agent enrollment, identity, and enrollment-policy

Administrators create or revoke VM enrollment credentials; viewers may list
metadata without plaintext values:

```bash
unified-cli agent enrollment create --agent-id worker-01 \
  --label kind:linux \
  --output-file /var/lib/unified-cd-agent/enrollment.token
unified-cli agent enrollment list [-o table|json|yaml]
unified-cli agent enrollment revoke <enrollment-id>
```

A caller with only `agent.enroll` (an [enrollment-only PAT](../operator-manual/authorization.md#enrollment-only-pats)) cannot pass `--agent-id`, and every `--label` must be one of the PAT's enrollment labels; otherwise the command fails with `403` followed by the controller's reason, for example `label "pool:gpu" is not in this token's enrollment labels`. See [Provisioning many VMs](../operator-manual/agents.md#provisioning-many-vms-an-enrollment-only-pat).

`enrollment create` prints the exact `unified-cd-agent --server ... --id ...
--enrollment-token-file ...` (or, without `--output-file`, `--enrollment-token
<value>`) command to run on the target host once the token is in place —
there is no separate install step. The agent refuses a non-loopback `http://`
`--server`; add `--allow-insecure-http` to that command if the controller has no TLS. An enrolled agent's labels come from
`--label` on `enrollment create` and are fixed for that agent's lifetime; the
agent process's own `--labels` flag is ignored for every agent. Capabilities
are not set at enrollment: the agent auto-detects and self-reports them
(`native` when a native shell is found and not disabled, plus `container` when it can reach a container runtime) on
every registration — see [Capabilities and routing](../operator-manual/agents.md#capabilities-and-routing).

By default (no `--output-file`), `enrollment create` prints the token to
stdout once and embeds it inline in the suggested run command via
`--enrollment-token <value>` — convenient, but the token is then visible in
shell history and `ps`. `--output-file <path>` instead writes the token to a
new owner-only (`0600`) file and suggests `--enrollment-token-file <path>`;
prefer this on shared hosts. `--quiet` prints *only* the raw token (no other
output) and is mutually exclusive with `--output-file`, for piping straight
into the agent:

```bash
unified-cli agent enrollment create --agent-id agent-1 --label kind:linux --quiet \
  | unified-cd-agent --server https://ci.example.com --enrollment-token -
```

`--id` is optional on `unified-cd-agent`: when omitted (as above), the agent
adopts the identity bound to the enrollment token / persisted credential
instead of requiring it up front; when supplied, it is asserted against that
resolved identity.

On the agent side, `--enrollment-token-file <path>` and `--enrollment-token
<value>` (also settable via `UNIFIED_AGENT_ENROLLMENT_TOKEN`, or
`--enrollment-token -` to read the value from stdin, as above) are mutually
exclusive; the agent exits with an error if both are set.

Manage an identity with `agent identity get|enable|disable|revoke-credentials
<agent-id>` (`agent identity get` accepts `-o table|json|yaml`). Use `agent enrollment-policy create|update|get|list|delete` for
workload enrollment policies (`get` and `list` accept `-o json|yaml`; their default
prints the response as one line of JSON). `--provider` selects the identity provider
(`kubernetes`, `aws`, `gcp` or `azure`; default `kubernetes`). Create/update
accepts, for every provider, repeatable `--allowed-label` and
`--required-label`, `--access-token-ttl` (5 minutes to 4 hours), `--enabled`,
and `--agent-id-template`. The template is fixed per provider, so the default
is the only accepted value: `k8s:{cluster}:{namespace}:{podUID}`,
`aws:{account}:{instanceId}`, `gcp:{project}:{instanceId}` or
`azure:{subscription}:{resourceGroup}:{vmName}`. The provider-specific flags
are:

| Provider | Required flags | Optional flags |
|---|---|---|
| `kubernetes` | `--cluster`, repeatable `--namespace` and `--service-account` | |
| `aws` | `--audience`, repeatable `--account-id` and `--role-name` | repeatable `--sts-region` (for example `eu-west-1`) |
| `gcp` | `--audience`, repeatable `--project-id` and `--service-account` (a service account email) | |
| `azure` | `--tenant-id`, `--audience`, repeatable `--subscription-id` and `--managed-identity-object-id` | repeatable `--resource-group` |

```bash
unified-cli agent enrollment-policy create aws-ci --provider aws \
  --audience unified-cd --account-id 123456789012 --role-name ci-agent \
  --required-label kind:linux
```

For the cloud providers, the IAM-side setup and the matching agent flags are in
[Cloud VM enrollment](../operator-manual/agents.md#cloud-vm-enrollment-aws-gcp-azure);
each cloud provider was verified only against simulated responses in this release.

A flag that belongs to another provider is ignored without an error. The `kubernetes` flags are
checked by the CLI; for the other providers the controller rejects a policy
with a missing field (`400 invalid enrollment policy: ...`, for example `aws
enrollment policy requires audience, accountIds and roleNames`). The
`--sts-region` values must look like an AWS region name. The same policies are
available over `/api/v1/agent-enrollment-policies`. A policy never accepts
kubeconfig contents or cloud credentials. Capabilities are not part of the
policy: each enrolled agent auto-detects and self-reports its own
capabilities on registration.

### agent list

```
unified-cli agent list
```

Lists all registered agents and their status.

```
agent-1    ci-worker-01   linux   kind:linux,env:ci   2026-06-20 10:55
agent-2    ci-worker-02   linux   kind:linux,env:ci   2026-06-20 10:54
k8s-1      k8s-node-1     linux   kind:kubernetes     2026-06-20 10:55
```

### agent get

```
unified-cli agent get <agent-id>
```

Shows details of a registered agent.

```
ID:         agent-1
Hostname:   ci-worker-01
OS:         linux
Labels:     kind:linux,env:ci
Version:    1.2.3
LastSeenAt: 2026-06-20 10:55:12
Env:
  REGION=us-east
```

### agent runs

```
unified-cli agent runs <agent-id>
```

Lists recent runs claimed by the agent (most recent 50).

```
run-abc123   build    Succeeded   2026-06-20 10:00   manual
run-def456   deploy   Running    2026-06-20 11:00   schedule:nightly
```

---

## Configuration File

There are two separate config files — do not confuse them.

**CLI config** — `~/.config/unified-cd/config.yaml`, written by [`login`](#login)
(or hand-edited). Read by every `unified-cli` invocation via the global
`--config`/`--server`/`--token` flags.

```yaml
server: http://localhost:8080
token: exc_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx   # a PAT
```

`token` holds either a manually-configured bearer token or the id_token written by
`login` (OIDC device flow, `--browser` or PAT prompt) — both use the same field. After
an SSO login the file also holds `tokenExpiry` (RFC 3339), `loginClient`
(`device` or `browser`) and `loginRelay`, and `refreshToken` when the IdP issued one
(a login with `--issuer` / `--client-id` stores no `refreshToken` and no `loginClient`).
They are written with mode `0600` and cleared by `logout`. The CLI takes a lock file
`<config>.lock` next to the config while it refreshes. There is no `agentId` field in
this file.

Override the path with `--config /path/to/config.yaml`.

### Extra headers and header commands

A controller behind an authenticating proxy (Google IAP, Cloudflare Access) needs a credential of
its own on every request. Extra headers are set with `headers` in the config file, `-H` /
`--header` and `$UNIFIED_HEADER` (fixed values), and with `headerCommands` (values produced by a
command, config file only):

```yaml
server: https://unified-cd.example.com
headers:
  - "CF-Access-Client-Id: <id>.access"
headerCommands:
  - header: Proxy-Authorization
    command: ["gcloud", "auth", "print-identity-token", "--audiences=<IAP OAuth client ID>"]
    prefix: "Bearer "     # optional, prepended to the output
    ttl: 10m              # optional, default 5m; used when the output is not a JWT
    timeout: 30s          # optional, default 30s
```

#### Header commands

| Field | Required | Meaning |
|---|---|---|
| `header` | yes | The header to set. Must be a valid header name, must not repeat in another entry, and must not be `Authorization`, `Host`, `Content-Length`, `Transfer-Encoding` or `Connection`. If a static `headers` entry has the same name, the command wins. |
| `command` | yes | The program and its arguments, run directly with no shell. For a shell, write `["sh", "-c", "..."]` yourself, or on Windows `["powershell", "-NoProfile", "-Command", "..."]` or `["cmd", "/c", "..."]`. On Windows `gcloud` resolves to `gcloud.cmd` through PATHEXT, so `["gcloud", ...]` works directly. |
| `prefix` | no | Prepended to the trimmed output, for example `"Bearer "`. Must not contain CR, LF or NUL. |
| `ttl` | no | How long a non-JWT output is cached. Default `5m`; must not be negative, and 0 or unset uses the default. |
| `timeout` | no | Maximum run time of the command. Default `30s`; must not be negative, and 0 or unset uses the default. |

Rules:

- The command runs lazily, on the first request to the server that needs the value, never at
  startup. `--help`, `version` and other offline commands do not run it.
- stdout is trimmed. It must be non-empty and contain no CR, LF or NUL. stdin is inherited: the CLI
  passes its own stdin to the command, so a command that reads stdin can consume piped input (for
  example `echo $PAT | unified-cli login`, or the git credential helper). Prefer commands that do not
  read stdin; `gcloud` does not. A command such as `gcloud` can still prompt on a terminal, and stderr is passed through to your terminal.
  stdout is never logged. A failure (non-zero exit, timeout, bad output) fails the request with an
  error that names the header and the command's first word only, never its output.
- If the output is a JWT, it is cached until 5 minutes before its `exp` (10 seconds before, if that is
  already past), and at least 30 seconds. The JWT is decoded, not verified. Otherwise it is cached
  for `ttl`. The cache is in memory for one process; nothing is written to disk.
- Header values (static and command) go only to the server's host and port.
- After a 401 the command is run again and the request is replayed once, but only if the cached
  value is older than 60 seconds. A fresher value is assumed good and the 401 is returned as is.
- `headerCommands` is config-file only; there is no flag or environment variable. The file holds
  commands that mint credentials, so keep it private (`login` writes it with mode `0600`).

See [Controller behind an authenticating proxy](../operator-manual/authenticating-proxy.md) for
worked examples.

**Agent runtime config** — an optional YAML file (e.g. `unified-agent.yaml`)
passed to the `unified-cd-agent` binary with `-f`, hand-written by whoever
deploys the agent. Read by the `unified-cd-agent` process, not by any
`unified-cli` command above. See [Configuration Reference: Agent Config
File](configuration.md#agent-config-file) for the full field list, flag/env
equivalents, and defaults — including `credentialFile`, which defaults to
`$HOME/.unified-cd/<agent-id>/credential.json` when left unset.

---

## Resource Kinds Accepted by apply

| Kind | Description |
|---|---|
| `Job` | Job definition (steps, params, concurrency, etc.) |
| `Schedule` | Cron-based trigger for a job |
| `WebhookReceiver` | Webhook endpoint configuration |
| `GitCredential` | Git authentication for private repos / template URIs |
| `AppSource` | GitOps-style sync of job definitions from a Git repository |
| `PodTemplate` | Named Kubernetes pod template that jobs reference by name |

All resources use `apiVersion: unified-cd/v1`.
