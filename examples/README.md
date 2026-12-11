# Examples

Runnable, self-contained examples for unified-cd. Each file applies cleanly on its own and its
trigger works without applying any other file first (`jobs/volumes.yaml` also needs volumes
declared with `resources/agentvolume.yaml`, and the jobs in `jobs/k8s/` that name `golang` need
`resources/podtemplate.yaml`; see Notes).

## Layout

- `jobs/` — one feature per file (parameters, parallel steps, matrix, concurrency, `call:`
  composition, `uses:` git templates, artifacts, cache, secrets, approvals, webhooks, …).
  - `jobs/k8s/` — jobs that run on a k8s-agent (real Pods).
  - `jobs/team-a/` — a job carrying `annotations.path: team-a`, showing the path-namespaced
    layout an AppSource derives from directory structure.
- `config/` — sample controller / agent / k8s-agent configuration files.
- `resources/` — non-job resources (`AppSource`, `GitCredential`, `AgentVolume`, `PodTemplate`).

## Applying

Apply a single file:

```bash
unified-cli apply -f examples/jobs/hello.yaml
unified-cli run trigger hello-docker
```

Or apply every job at once — the resource names in `examples/jobs/*.yaml` are unique, so a bulk
apply registers them all without one clobbering another:

```bash
unified-cli apply -f examples/jobs/            # applies every file in the directory
```

(The `build` job in `jobs/team-a/` does not collide with the top-level examples: it is
path-namespaced via `annotations.path: team-a`. The canonical parameterized build lives in
`jobs/params.yaml`; the `call:` and webhook examples use their own `build-service` and
`image-build` jobs so all names stay distinct.)

## Notes

- Several examples run steps in the default runner container (isolated). Add `native: true` to a
  job to run its steps directly on the agent host instead (needed for `native-build.yaml`, which
  targets a host toolchain).
- A job's workspace is empty at the start of every run and discarded at the end, on host agents
  and k8s-agents alike. `jobs/volumes.yaml` shows the only way to keep files between runs: a
  named volume declared on the controller (`kind: AgentVolume`, see
  `resources/agentvolume.yaml`) and mounted with `spec.volumes`. It runs only on an agent that
  receives those volumes; with none declared, the run stays Queued.
- `jobs/k8s/pod-named.yaml`, `jobs/k8s/pod-multi-container.yaml` and `jobs/k8s/pod-reuse.yaml` select the `golang` pod
  template by name. It is a `kind: PodTemplate` on the controller (`resources/podtemplate.yaml`);
  apply that file first, or the run fails at creation with `PodTemplate "golang" is not declared`.
  The template sets a `serviceAccountName`, so the Kubernetes agent must allow it in its
  `podTemplatePolicy` (see `config/k8s-agent.yaml`).
- `jobs/host-compatible.yaml` declares a `PodTemplate` with `nodeSelector`, `tolerations` and `resources.requests`, and a job that sets `podTemplate.hostCompatible: true`. A Kubernetes agent honours those settings; a host agent drops them and logs each one to the run log. Remove the flag and select a Kubernetes agent if they must take effect.
- `call:` examples (`call-job.yaml`) hold an agent slot while waiting on the jobs they call, so a
  single-agent fleet must allow ≥2 concurrent runs (`--max-concurrent 2`) or provide a second
  agent — otherwise the child runs stay Queued and the parent waits. `agent-routing.yaml` pins its
  child to a specific host by hostname, which needs the same headroom.
