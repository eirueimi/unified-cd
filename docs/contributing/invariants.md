# Invariants

Rules in this codebase that are load-bearing, easy to break by accident, and
whose violation is **silent** — no error, and often a *success* report.

Each entry says what the rule is, why it exists, and what actually broke when
it was violated. The "what broke" is the useful part: it is how you recognise
the same mistake in a new shape.

Read this before changing agent or controller internals. It is not exhaustive —
add to it when you find the next one.

---

## Execution semantics

### An error in an `if:` condition fails the step; it never runs it

`dsl.EvalCondition` returns `(false, nil, err)` on a compile or evaluation
error, and the orchestrator reports the step **Failed** (honouring
`continueOnError`) without running it, with the error in the run's own log.
It used to return `true` ("fail-safe: run the step"), which meant **anything
that made a condition *error* turned a closed gate into an open one** — the
reason this invariant exists. Do not reintroduce a path where an unevaluable
condition runs the step, and do not downgrade it to a silent Skipped (that would
hide a broken gate).

*What broke:* CEL raises `no such key` for an undefined map key. So
`if: params.deploy == "yes"` with `deploy` misspelled did not skip the step and
did not fail the run — it **ran the step** (under the old fail-open contract). A deploy gate failed open. The same
trap existed for `secrets`. Both now read an undefined key as the empty string
and write a System line into the run's log.

`steps` still uses CEL's default map semantics, deliberately: it is
`map(string, dyn)`, so defaulting a missing step to `""` would only move the
error to the `.outputs` access. That error now fails the step.

**If you add anything to the CEL environment, decide explicitly what an
undefined reference does.** Erroring fails the step (loud, but it breaks the
run); reading empty keeps the gate shut.

### `finally:` is a second, separate pipeline invocation

`internal/agent/orchestrator.go` calls `RunPipeline` twice: once for the main
DAG, once for `finally:`. **Anything implemented or validated only on the main
path is accepted by the parser and silently ignored in `finally:`** — no step
status, no run status, no log line.

*What broke:* a `finally:` step's `post:`/`cache:` hooks silently never
drained — fixed first, on its own. The audit that followed, looking for more
of the same class of bug, found four more separate features that did nothing
in `finally:`: `retry:` degrading to one attempt on a cancelled run, a
failing step reporting `Cancelled` instead of `Failed`, outputs never
promoted to run outputs, and the phase having no time ceiling at all. Five
instances of the same failure mode in total.

**When you add a step-level feature, check it on both paths.**

### `context.WithoutCancel` strips the deadline, not just the cancellation

A context from `context.WithoutCancel` has a nil `Done()` channel. Any
`select` on `<-ctx.Done()` therefore blocks forever, and any deadline the
parent carried is gone.

*What broke:* the `finally:` phase ran on `WithoutCancel(ctx)` to survive
cancellation — which is correct — and thereby also lost the job's
`spec.timeoutMinutes`. A `call:` step in `finally:` with no per-step timeout
held an agent slot **indefinitely**, and could not self-heal: the reaper keys
on agent liveness, and the agent kept heartbeating.

The rule that came out of it: **every post-DAG phase that *executes* something
carries a budget; only the controller report does not.** The report is
deliberately unbounded — an agent that gave up on `FinishRun` is still claiming
and heartbeating, so no reaper would recover the run.

### `CloseScopes` runs once, after every `EnsureScope` has returned

It is called from a single `defer` in `RunClaim`, after the whole pipeline has
returned. Its `ctx` is the teardown phase's own budget window — a
`context.WithTimeout` over `context.WithoutCancel`.

**Implementations must thread that context through, not re-strip it.** A
`WaitGroup` join, which cannot take a context, must be raced against
`ctx.Done()` instead.

*What broke:* `k8sBackend.CloseScopes` re-stripped the deadline and then
blocked on a context-unaware join, so the teardown ceiling four pages of
documentation told operators to size against existed only on the host backend.

---

## Logs and secrets

### The masker matches per line, so a flush must never split a line

`secrets.Masker.Mask` is substring replacement applied to one log line. If a
value is split across two lines, neither fragment matches, and both ship
unmasked.

*What broke:* `LogPusher.Write` flushed as soon as the buffer crossed 4 KiB,
without regard for newlines. A step's stdout arrives from a pipe in chunks
unrelated to line boundaries, so a chunk boundary landing inside a secret split
it in two:

```text
[0] ...xxxxxxxxSUPER-SECRET
[1] -TOKEN-abcdefghijklmnop
```

Both shipped unmasked, and concatenating the stored log reconstructs the
secret. Size-triggered flushes now ship only complete lines, with a hard
ceiling for the pathological no-newline case.

**Any new flush trigger must respect line boundaries.**

### Log batches must never overtake one another

The controller assigns `seq` **on arrival**. If a newer batch lands while an
older one is still queued, the stored order stops matching the emission order —
permanently, for every reader, with no marker and no duplicates to make it
visible.

`flushPendingLocked` therefore retries oldest-first and **stops at the first
failure**, accepting head-of-line blocking as the price of the ordering
guarantee. The current buffer is then queued *behind* the backlog rather than
sent.

---

## Credentials and identity

### The two token audiences must stay different

Agent enrollment verifies a projected ServiceAccount token with audience
`unified-cd-agent-enrollment`. The job Pod sidecar's presign requests carry one with
audience `unified-cd-store-credentials` (the name predates presigned URLs).

**If these were ever the same, any job Pod's token would enroll an agent.**

This is asserted from two layers and in both directions, and the Pod-spec test
pins the literal string rather than the constant, so renaming the constant
cannot quietly make them equal.

### `S3Config.Creds == nil` must fall back to a static key pair

The controller and the host agent construct `objectstore.S3Config` literals
without `Creds`. That nil-fallback in `NewS3ObjectStore` is the only thing
keeping them unchanged while the Kubernetes sidecar grows refreshable
credentials.

**If a change to the object-store seam requires touching
`cmd/controller/main.go` or `cmd/unified-cd-agent/main.go`, the seam is in the
wrong place.** Stop and reconsider rather than changing them.

### Credential-file change detection cannot use size

*What broke:* the file credential provider compared mtime and size. An S3
access key ID is always 20 characters and a secret always 40, so a real
rotation never changes the size — leaving mtime alone carrying the signal, and
mtime is quantised. A rotation landing inside one filesystem tick was invisible,
so a rotated credential silently never reached the client. It now compares a
SHA-256 of the contents.

### A payload-mapped webhook param must be constrained

`validateWebhookPayloadMappedParams` requires `pattern:`, `unvalidated: true`,
or `choices:` on any param whose value is templated from a webhook payload,
because param values are interpolated into step shell text.

**When adding a new way to constrain a param, wire it into that gate.** If you
do not, an author using the new mechanism is told to add a redundant
`pattern:`, and the path of least resistance becomes `unvalidated: true` — the
feature then makes security worse.

---

### Every route is classified, or it is refused

Every route the router registers has exactly one row in `routeTable`
(`internal/controller/authz_routes.go`): a permission and a scope for a human
route, or `public`, `self` or `agent` for the rest.
`TestEveryRegisteredRouteIsClassified` walks the router with `chi.Walk` and
fails with `POST /api/v1/foo has no permission: classify it in the route
table`; `TestEveryRouteTableEntryIsRegistered` fails for a row whose route no
longer exists. At runtime `authorize` answers `403 forbidden: unclassified
route` for a route that slipped past, rather than letting any authenticated
human in. The `/jobs/*` wildcard has one row per method; its variants (the job,
`/yaml`, `/schedulability`) are told apart by `parseJobWildcard`, the same
function the handler uses, so the permission and the handler cannot disagree
about which job a path names.

*What this prevents:* the old model gated each route with a
role check made where the route was registered, so a route added
without the check was silently open to any authenticated human (artifact
download was exactly that). If you add a route, add its row first; if you add a
permission, it goes in `internal/authz/catalogue.go` and the bundles, and the
table-driven enforcement tests then require a refusal for a caller who holds
every *other* permission.

### The Web UI hides; the server decides

A Web UI control may be hidden or disabled from the caller's grants, but it is
never the only thing protecting an action. Every state-changing call the UI
makes is listed in `web/src/lib/ui-actions.json`, and
`TestUIActionInventoryIsEnforced` proves each one is a classified route whose
server check refuses a caller without the permission. See
[Frontend Development](frontend-development.md#permissions-in-the-ui).

## Metrics

### The registry is private, so nothing is registered for you

`metrics.New()` builds a `prometheus.NewRegistry()` rather than using
`prometheus.DefaultRegisterer` — correct, because several `Server` instances
coexist in one test binary and the global registry would panic on duplicate
registration. But a private registry starts **empty**.

*What broke:* the Go and process collectors are auto-registered only on the
default registry. Choosing a private one silently cost every `go_*` and
`process_*` series, so a goroutine leak, a memory climb toward an OOMKill, and
GC pressure behind a latency regression were all invisible. `metrics.New()`
now registers them explicitly on the private registry — every constructor,
including `NewForController`, goes through it, so there is nowhere else to
forget them.

### A pass-level "success" can hide every item failing

Several background workers iterate a batch and swallow per-item failures so one
bad item cannot abort the sweep — the log archiver logs a run it could not
archive and returns `nil`.

*What broke:* a pass in which **every single item failed** reported success.
Items are therefore counted separately by result;
`rate(unifiedcd_background_task_items_total{result="error"}[15m])` is the query
that distinguishes "nothing to archive" from "nothing archivable".

---

## Structure and generation

### Hand-maintained lists drift — eight times so far

The most repeated defect in this codebase: a list someone must remember to
update, and a new field or kind that silently falls off it.

*What broke, most sharply:* the `uses:` inlining keep-list dropped `Approval`,
so **a shared template's human approval gate vanished on inlining and the step
reported Succeeded**.

Prefer deriving a list, or guarding it by reflection, over correcting it by
hand. Working precedents:

- `internal/gittemplate/inline_fields_test.go` — reflection over struct fields;
  fails when a new field has no recorded policy.
- `internal/schemakinds` — root kinds derived from the generated schema, used
  by both `docgen` and `export`'s completeness guard.
- `cmd/schemagen`'s `TestSchemaIsUpToDate` — regenerates in memory and diffs.

### A guard is not trusted until it has been seen to fail

*What broke:* `TestMetricsEndToEndWiring` re-performed main.go's registration
calls instead of calling them, so deleting a registration from main.go left it
green — and the controller did in fact ship with no runtime metrics while that
test passed.

**Break the thing, watch the guard fail, restore it, and say you did.**

### Generated files are committed, and `omitempty` decides schema `required`

`schemagen` derives JSON-Schema `required` from the struct tag: no
`omitempty`, not a pointer, therefore required.

*What broke:* `spec.params` was tagged `yaml:"params"`, so the schema required
it, and **21 of 26 shipped example manifests failed their own schema** — every
real Job showed as invalid in editors with YAML validation.

A field the store round-trips through JSON also needs a `json:` tag; the yaml
tag alone does not survive the trip.

### The shim binaries are not byte-reproducible across platforms

Same source, three environments, three different binaries — verified. Only the
host OS mattered; checkout path, GOROOT location and CPU count did not.

Also, `core.filemode` is `false` in this repo (it is developed on Windows) and
the committed blobs are mode `100644`, while a Linux build produces `100755`.

*What broke:* a byte-exact `git diff` CI guard failed on the very PR that
introduced it, for both reasons at once. It was withdrawn. Drift is now caught
by hashing the shim's **source**, which does not depend on build reproducibility
at all.

---

## Kubernetes specifics

### `rest.Config.Timeout` is deliberately not set

The same `rest.Config` drives `remotecommand.NewSPDYExecutor` for exec streams
and `GetLogs(Follow: true)`. Because it becomes `http.Client.Timeout` — a cap
on the whole request including the body read — any value that bounds teardown
would also kill running steps and follow-mode log reads.

**Bound at the call sites instead.** This reasoning is recorded at the code so
nobody "fixes" it.

### Durable-run ownership is never cached

The controller's `claimed_by` cache (`agentRunGuard`) assumes a run's owner never changes. A
takeover changes it, so a durable run is never put in the cache.

*What would break:* a stale entry keeps answering "owned" for the previous agent, so a zombie
agent (paused, then resumed after a takeover) would pass the owner guard and could write to the
run next to the agent that now drives it. Never cache anything derived from `claimed_by` of a
run whose `durable` flag is set; read it from the database.

### A durable step command starts once per exec key

`ucd-sh exec-detached` creates `/.ucd/steps/<execKey>` with `mkdir` and launches the command only
if it created the directory. For a nonce-named directory, one that already exists is an error for a
new start; only a resume, which expects it, attaches to it, and only if it is owned by the exec
user with mode `0700` (otherwise it is refused).
The exec key is the hash of the run, step, variant and attempt followed by a random 128-bit nonce
the agent draws for each new attempt. The agent journals the key with the attempt's intent
**before** it starts the step, so a takeover agent re-attaches to the same directory (it runs
`exec-detached --attach-only` first and starts the step only if the directory is absent). The
nonce keeps any other process in the Pod from creating a later step's directory ahead of time and
forging its `exit` file. The name is unguessable before the step starts. Once it exists, any container of the Pod can learn
it by listing the world-readable `/.ucd/steps`, and `/proc/<pid>/cmdline` shows it to every process
in the same PID namespace (the same container, or the whole Pod with `shareProcessNamespace`), so the
ownership and mode check, not the name, is what vouches for a directory found at attach time; the
guards never rely on the name being secret. That
check stops other users only: a process running as the step's exec user, or as root, that can see
the exec's command line can still pre-create a directory that passes it (all containers of a claim
Pod share one trust domain). A new attempt never gets a nonce-less key. An intent journaled by v0.29.0
holds the plain hash: a successor attaches to that directory, or starts under that name when it is
absent (the start is still `mkdir`-exclusive for nonce names; for a plain name the shim keeps the
v0.29.0 meaning of "exists = already started", so an old agent re-driving its own run still
works). The exec key is always read back from the journal (`Journal.RecordedExecKey`), never
regenerated, because the outputs re-read after a takeover attaches to it. A key that is not exactly
32 lowercase hex characters, optionally followed by `-` and 32 more (`agent.ValidExecKey`), is never
joined into a path: the step fails. Its shape alone selects the shim's legacy behaviour, so a
journal that holds a malformed key is an error, not a reason to start under a new name. The init
container makes `/.ucd` root-owned `0755` after installing `ucd-sh` and creating `/.ucd/steps`
(only when it runs as root), so a job running as a non-root user cannot replace the shim or swap the
steps directory by path. A job running as uid 0, or with CAP_DAC_OVERRIDE, CAP_FOWNER or CAP_CHOWN, bypasses
this and can still replace `/.ucd/ucd-sh` or swap `/.ucd/steps`; in a pooled Pod a replaced shim
carries over into later runs. The lock is a guard against non-root jobs, not a boundary against root
in a job container. Nothing at runtime may create entries directly in `/.ucd` as another user. The shim also refuses a
symlink at `/.ucd/steps` or at a step directory and never chmods through one. `ucd-sh exec-detached`
exit codes: 0 started or attached, 1 error, 2 usage, 3 attach-only and absent, 4 a nonce-named
directory already exists and is the caller's (a resume attaches; a new start fails), 5 a nonce-named
directory exists but is not owned by the caller's euid with mode 0700 (refused).

*What this rules out:* starting the command a second time to "recover" a start whose outcome is
unknown. If the directory exists but the command was never launched, the attempt fails with
`step start was interrupted before the command was launched`; a new attempt gets a new key.
Anything that runs a user command in a job or scope Pod must go through this path.

### A value that leaves the agent is never a secret value (all runs)

An expanded `call:` parameter, `cache:` key, path and `restoreKeys` entry, and `matrix`/`foreach` dimension
value are persisted outside the run's secret store in the clear: the child run's params, display name and
metrics; `audit_logs.resource` and the cache `.meta` object (`OriginalKey`); step-report names and variants,
step outputs and metric labels. The agent therefore refuses one that contains a secret value of the run
(`Masker.Detects`, exact forms) at the point of expansion, before it is logged, sent to the controller or
used: `refuseSecret` in `internal/agent/secretrefuse.go`, called from `ExecuteCallStepKeyed`,
`cacheRestore` and `expandStepJ`. A matrix dimension is checked on its whole expanded expression before the
foreach split and the `/` validation (`dsl.EvalMatrixChecked`), because splitting breaks a secret that holds
whitespace or a comma into fragments the masker does not know, and the separator error echoes the value. This covers the host agent and the Kubernetes agent (they share the
orchestrator), durable or not, and a call with or without an idempotency key. The step, or the `matrix`
expansion, fails with an error that names the field (`call param "<name>"`, `cache key`, `cache path`,
`cache restoreKeys`, the matrix dimension) and never the value. Refuse, do not mask: a masked key or
parameter would silently change meaning. The check is agent-side only; the controller cannot tell a secret
from any other string.

Direct `{{ .Secrets.* }}` references in these fields are rejected statically (`checkStepNoSecretExpansions`,
`internal/dsl/secret_expansion.go`: `Job.Validate`, `JobTemplate.Validate`, the git resolver's resolved-spec
check and `buildClaimResponse` for jobs stored earlier), because the controller collects `secretsNeeded`
from `run:` and `env:` only: such a secret is not fetched (unless a `run:` or `env:` also references it) and the field would render empty. The runtime
refusal covers what the static check cannot see, a secret that reaches the field through a step output.

*What this rules out:* a new place where the agent expands a template into something it sends to the
controller or an object store must call `refuseSecret` on the expanded value first. The journal guard below
is the second line, not a substitute.

*Limit (masking is exact-form):* the masker registers the raw value, its standard base64 form, its
`url.QueryEscape` form and, for a multi-line value, each trimmed line of at least four bytes. A derived form
(a fragment, the base64 of `user:pass`, base64url, hex, a token minted from the secret) is neither masked in
logs and outputs nor refused here. Short secrets can also cause a false refusal (a secret `42` matches the key
`node-v42`).

### The run journal never holds a secret value

A value that a job template or a step output computes and the journal replays as data (a `cache:` key and
path, `matrix` variant values) must not hold a secret. On a durable run this is the second line behind the
agent-side refusal above, which fires first for these values. `Journal.append` refuses such a payload with
`*JournalSecretError`: nothing is appended, `isJournalFault` fails the run once, and the message names the
journal key but never the value. Refuse, do not mask or hash: either would break replay.

The rule is per payload type, not per row. Every payload type implements `JournalPayload`
(`JournalSecretStrings()`, `internal/agent/journal_payloads.go`) and lists exactly the strings that derive
from templates or step outputs. Agent-generated fields (clocks, deadlines, exec keys, pod names and UIDs,
ids, counters) and static job-definition text (step and output names, which the claim row already stores)
are never listed: a short or numeric secret would match a timestamp or a hash and fail runs at random. A new
payload type whose value comes from a template must list it; a type that does not implement the interface is
checked in full (every decoded string and object key, so JSON escaping cannot hide a value), so forgetting
the method fails closed. The check uses the run's secret masker (`Journal.SetMasker`, called as soon as the
secrets are fetched).

Free-text diagnostics (an attempt's or hook's error text, an `if:` error and warnings, a result row's error)
are display-only. They are masked with the run masker where they are produced, and `JournalDo` masks every
result row's error, but they are never refused: a retry, a `continueOnError` step and a `post:` hook must
behave as on a host agent.

Rows written before the masker exists (`run/start`, `run/pod-ready`, `run/workspace-cleared`, an early
`close/enter`) are secret-free by construction: they come from the claim, which the controller stores
without secret values, and from agent-generated values. The Kubernetes agent's `scope/...` rows hold only a
generated pod name and list nothing, so they are never refused.

### Nothing is journaled after the agent's own lifecycle ends

When the agent's drain timeout or shutdown cancels its run context, or its identity is revoked
(`Unauthorized`), the run's journal handle is stopped (`Journal.Stopped()`): the agent writes no
failure, no step result and no cleanup for its durable runs, and the teardown that would delete
the job Pod, release the pool slot or release volume locks is skipped. An `Unauthorized` reply is
turned into the stop inside the journaled call that saw it (`leaveIfRevokedJ`), before `JournalDo`
writes the call's result, so the 401 is never recorded as that effect's outcome for a successor to
replay. A revoked agent also stops claiming and `Run` returns `ErrIdentityRevoked`.

`isIdentityRevoked` must recognise every shape a 401 takes, and only by type: a `StatusError`
(`apierrors.IsUnauthorized`) or the websocket executor's `UpgradeFailureError`. The SPDY executor
the agent uses (`remotecommand.NewSPDYExecutor`) returns a plain `unable to upgrade connection:
Unauthorized`; `Executor.execArgv` converts exactly that transport error, by its innermost
message, into an Unauthorized `StatusError` (`classifyExecErr`) before anything else wraps it.
Never match the phrase in an arbitrary error: errors built from the shim's stderr (`ucd-sh status`,
`exec-detached`) carry text a step controls (it can write its own pid and exit files), and a match
there would let a job make every agent of its takeover group stop and exit in turn. Missing a real
shape turns a step started after the agent's Pod was deleted into a failed run. As a backstop, the
step execs that go through `explainPodLoss` (`RunDefault`, `RunNamedContainer`, `RunInScope`,
`RunPostHook`) also treat an `Unauthorized` pod lookup after a failed exec as agent loss; the
sidecar cache and artifact execs, the workspace clear and the step-directory cleanup rely on their
own error being classified.

*What would break:* a dying agent that reports "step failed" or deletes the Pod turns a run that
a successor could have continued into a failed run. Every new code path that reports a result
or tears something down for a durable run must check `j.Stopped()` first.

### `envFrom.secretRef` cannot cross namespaces, and is snapshotted

A Secret consumed through `envFrom` is read once at container creation and
never updates, and `LocalObjectReference` has no namespace field.

*What broke:* the documentation said to create the artifact Secret "in the
agent's namespace", but job Pods run in a different namespace. Following it
produced `CreateContainerConfigError` and a five-minute unexplained timeout,
because the Pod-start wait only polled phase and never read the container's
waiting reason.
