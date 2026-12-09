# Job Structure

## Job Structure

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: <string>                  # unique job name (required)
  labels:                         # optional key-value labels
    key: value
spec:
  params: { ... }                 # input/output parameter declarations
  agentSelector: [ ... ]          # required agent label filters
  concurrency: { ... }            # concurrency control
  description: <string>           # optional: human-readable summary of the job
  timeoutMinutes: 60              # job-level timeout in minutes
  native: false                   # true = host-process job, no containers at all (see isolation-and-containers.md)
  volumes: [ ... ]                # named volumes (kind: AgentVolume): the only data that survives between runs (see volumes.md)
  cleanWorkspace: false           # true = empty a volume mounted at "." before this run (see volumes.md)
  podTemplate: { ... }            # sidecar containers for an isolated job, inline or a named kind: PodTemplate (both agents honor this)
  steps:
    - name: <string>              # step name (required, unique within job)
      if: <expression>            # run condition
      env: { KEY: VALUE }         # environment variables
      run: <shell script>         # shell command
      outputs: { key: expr }      # capture output values
      call: { ... }               # call another registered job
      uses: { ... }               # inline a git template
      cache: { ... }              # cache a directory
      uploadArtifact: { ... }     # upload a file as an artifact
      downloadArtifact: { ... }   # download a previously uploaded artifact
      post: { ... }               # post-run cleanup hook
      container: <string>         # exec into a named podTemplate container instead of the primary
      continueOnError: false      # don't fail the run if this step fails
      timeoutMinutes: 10          # step-level timeout in minutes
      retry: { attempts: 3, backoff: 30s }  # retry a run: step on failure (run: only)
    - parallel:                   # OR: a group of steps that run concurrently
        - name: <string>          # (see "Concurrent Steps (parallel)")
          run: <shell script>
```

---

## Metadata

| Field | Type | Required | Description |
|---|---|---|---|
| `metadata.name` | string | Yes | Unique job identifier. Used in CLI, API, and when calling this job from another job. |
| `metadata.labels` | map[string]string | No | Arbitrary labels. Not used for routing; reserved for future filtering. |

Labels and annotations are recorded on each run when it is created and are exposed to steps as `UNIFIED_JOB_LABELS_JSON`, `UNIFIED_JOB_ANNOTATIONS_JSON` and `.Job.Labels` / `.Job.Annotations`. See [Run Metadata](run-metadata.md).

A job can also publish its own Prometheus metrics with `spec.metrics` and per-step `metrics:`. See [Custom Metrics](custom-metrics.md).

### Hierarchical grouping (annotations.path)

A job's position in the Web UI tree comes from `metadata.annotations.path`.
Jobs synced by an AppSource get this set automatically from their directory
(relative to the AppSource `spec.path`), so `jobs/team-a/build.yaml` shows as
`build` under a `team-a` folder. The stored, unique job name is the *qualified*
name `team-a/build` — trigger it with `unified-cli run trigger team-a/build`.
Jobs applied directly with no `path` appear at the tree root.

**Upgrade note:** if you're upgrading from a version predating hierarchical
grouping, only jobs at the AppSource root (no subdirectory) keep their old
name unchanged. Jobs that previously synced from a subdirectory (e.g.
`jobs/team-a/build.yaml`, previously stored as `build`) are re-keyed to their
qualified name (`team-a/build`) on the next sync — this is a one-time
prune/re-create of those jobs. Re-point any Schedules or WebhookReceivers
that reference the old flat name before or right after upgrading.

---

## Workspace, volumes and `cleanWorkspace`

Every run gets a workspace that is **empty when it starts and discarded when it ends**, on host
and Kubernetes agents alike. Nothing a run writes there is visible to the next run. To keep data
between runs, mount a named volume that an operator declares on the controller (`kind: AgentVolume`):

```yaml
spec:
  volumes:
    - name: go-cache            # declared by a kind: AgentVolume, not here
      mountPath: .ucd-cache/go  # relative to the workspace; "." makes the volume the workspace
  cleanWorkspace: false         # true empties a volume mounted at "." before this run
```

`spec.volumes` *(optional, list)* — each entry is `name` (a string, a list of candidates, or a
template), `as` (the handle behind `$UNIFIED_VOLUME_<AS>`; required for a list or a template) and
`mountPath`. It is rejected on a `detached` job and with `podTemplate.reuse: true`. Whether a volume
exists is the agent's business: applying a job that names an unknown volume succeeds and its runs
stay `Queued`.

`spec.cleanWorkspace` *(optional, bool)* — empties a volume that serves as the workspace
(`mountPath: "."`) before the run. An ordinary workspace is always emptied and needs no flag; this
exists because a volume is never wiped otherwise, and because `native: true` jobs cannot set
`podTemplate.cleanWorkspace`. It is the only deliberate way unified-cd destroys a volume's data.
`podTemplate.cleanWorkspace` is equivalent and the two are ORed.

The full contract (modes, mount paths, the environment variable, archives, scheduling) is in
[Volumes: Keeping Data Between Runs](volumes.md).

---

## Job-level Timeout

```yaml
spec:
  timeoutMinutes: 120
```

If the job has not completed within `timeoutMinutes`, the entire run is cancelled.
Individual steps can also have their own `timeoutMinutes` (step-level timeout is independent).

---

## Job Description

```yaml
spec:
  description: Build and deploy the application
```

`spec.description` *(optional, string)* — a human-readable summary of the job, shown in the WebUI job list and job detail pages. Plain text.

---

## Run Display Name

```yaml
spec:
  displayName: "deploy {{ .Params.env }} @ {{ .Params.ref }}"
```

`spec.displayName` *(optional, string, templated)* — a human-readable label for this job's runs, shown in the WebUI run list and run detail page in place of the run's truncated ID. Interpolated with the run's own resolved params at run-creation time (see [Expressions and Conditions](expressions.md)).

A run whose job has no `displayName:` falls back to the truncated run ID, exactly as every run rendered before this field existed. Referencing a param that wasn't declared/passed expands to an empty string rather than failing (consistent with `{{ .Params.NAME }}` everywhere else); a malformed template (bad syntax) fails the run trigger with an error instead of creating a run with a broken label. The interpolated value is capped at 200 characters (longer values are truncated with a trailing `…`) and is not searchable/filterable in this release.

---

