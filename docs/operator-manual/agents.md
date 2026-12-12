# Agent Labels and Routing

This document covers `agentSelector` and agent-side label configuration,
which controls which agent executes a given Job, plus the agent's workspace
lifecycle and its registration/liveness semantics with the controller.

## Agent identity and enrollment

New agents authenticate as a controller-issued per-agent principal, not with a
fleet-wide token. Create a VM's one-time enrollment credential as an
administrator, put it in a private file, and configure the agent with
`credentialFile` and `enrollmentTokenFile`. Its access credential is
short-lived; the rotating refresh credential remains in the protected file.

`--id` is optional: the agent adopts its canonical ID from a valid enrollment
token or persisted credential rather than requiring one up front. A valid
explicit enrollment token is authoritative: its enrollment response supplies
the effective ID before the agent looks for a local credential. When `--id` is
supplied, it is asserted — the agent errors out if the enrollment response or
persisted credential disagrees with it, which is useful for catching
copy-paste mistakes.

`credentialFile` is optional. Its default is always
`$HOME/.unified-cd/<agent-id>/credential.json`; the agent creates the
owner-only directory when it persists a credential. With no `--id`, a valid
enrollment token supplies `<agent-id>` and the new credential is saved under
that returned ID. With neither a token nor `--id`, the agent discovers and
uses exactly one ID-scoped default credential. If more than one exists, start
the intended agent with `--id` or `--credential-file`; it does not choose one
arbitrarily. The former shared `$HOME/.unified-cd/credential.json` path is
ignored by default and is used only when explicitly passed with
`--credential-file`. A process never removes another ID's credential.

See [Migrating to ID-scoped agent credentials](migrations/agent-id-scoped-credentials.md)
when upgrading a host that has the former shared credential path.

`unified-cli agent enrollment create` prints the ready-to-run
`unified-cd-agent` command for the new agent; run it directly, or wrap it in
a hand-written service definition — see [Running the agent as a
service](#running-the-agent-as-a-service) below.

`--agent-id` is optional: omit it and the controller auto-generates a canonical
ID (`agent-XXXXXXXX`), returned in the command output — handy for ephemeral or
autoscaling agents. Pass an explicit `--agent-id` when you want a stable,
human-meaningful name. Several auto-generated agents can share a host because
each persisted credential is scoped to its returned ID. For an ID-less,
token-less restart with multiple local credentials, select the intended one
with `--id` or `--credential-file`.

An explicit VM `--agent-id` must be a portable canonical directory name:
lowercase ASCII letters and digits with internal `.`, `_`, or `-`, starting
and ending with a letter or digit. Windows reserved names such as `con`,
`nul.json`, `com1`, and `lpt9.log` are rejected. This single syntax keeps the
literal `$HOME/.unified-cd/<agent-id>/credential.json` layout injective across
case-insensitive and Unicode-normalizing filesystems. Existing credentials
with another ID syntax remain usable only through an explicit
`--credential-file`; they are not implicit default-path candidates.

The token can be supplied either as a file (`--enrollment-token-file`, the
more secure default — nothing sensitive touches shell history or `ps`) or
inline (`--enrollment-token <value>` / `UNIFIED_AGENT_ENROLLMENT_TOKEN`, or
`--enrollment-token -` to read it from stdin). `enrollment create --quiet`
prints only the raw token, so it pipes straight into the agent without ever
hitting a file or the terminal:

```bash
unified-cli agent enrollment create --agent-id agent-1 --label kind:linux --quiet \
  | unified-cd-agent --server https://ci.example.com --enrollment-token -
```

Only one of the file and inline/env/stdin forms may be set at a time; the
agent exits with an error if both are given.

The `--server` URL must be `https://`. A plain `http://` URL is accepted only for a loopback
host (`localhost`, `127.0.0.1`, `::1`) unless you pass `--allow-insecure-http` (env
`UNIFIED_ALLOW_INSECURE_HTTP`, config `allowInsecureHTTP: true`); without it the agent exits with
`invalid --server ... uses plain http`. The opt-in is meant for a trusted network such as a
compose bridge, because the enrollment token and the agent's credentials are sent to this URL.
See [Migrating: host agents require https](migrations/2026-11-09-agent-require-https.md).

Supplying a **new** enrollment token to an agent that is already enrolled
(has a valid persisted credential) re-enrolls it: the token is exchanged
again, and any authorized labels attached to that token take effect. If the
token has expired or was already consumed (the controller rejects it with
`401`), the agent logs a WARN and keeps running on its existing credential
instead of failing startup — it only refuses to start when it has neither a
usable credential nor a usable token.

Because of this, leaving a **consumed** enrollment token in place (file or env)
makes every later restart log that one WARN before falling back to the
credential. Once the agent has enrolled and written its credential file, you can
remove the enrollment token to keep restarts quiet; re-add a fresh token only
when you want to re-enroll (e.g. to change authorized labels).

Kubernetes agents instead prove their projected ServiceAccount token against a
controller enrollment policy. The controller derives their ID from the verified
cluster, namespace, and Pod UID and assigns their permitted labels. A
requested label is therefore only a request, never a way to gain scheduling
authority. Capabilities are never assigned by the policy: each agent
auto-detects and self-reports its own capabilities — see [Capabilities and
routing](#capabilities-and-routing).

Agents on AWS, GCP and Azure VMs can do the same with their cloud identity; see
[Cloud VM enrollment](#cloud-vm-enrollment-aws-gcp-azure).

After a full controller database loss, host agents must be re-enrolled with a new
one-time token while Kubernetes agents recover on their own (cloud VM agents
also recover once their policy is re-created); see [Agent recovery
contract](operations.md#agent-recovery-contract).

### Provisioning many VMs: an enrollment-only PAT

A script that provisions hosts outside AWS, GCP and Azure (or any host that cannot use a cloud identity) needs to create enrollment tokens, but it should not hold `agent.manage` (which can also revoke credentials, disable identities and edit enrollment policies). Give it an [enrollment-only PAT](authorization.md#enrollment-only-pats) instead: a PAT whose only permission is `agent.enroll`, bound to the labels its agents may carry.

```bash
unified-cli token create provisioner   --permission agent.enroll   --enroll-label kind:linux --enroll-label pool:build
```

With that token, `unified-cli agent enrollment create --label kind:linux --quiet` creates a one-time enrollment token. The controller applies two rules to a caller that holds `agent.enroll` but not `agent.manage`:

- **Labels stay inside the bound.** Every `--label` must exactly match an entry in the PAT's enrollment labels (no trimming, case-sensitive). Otherwise the request is refused with `403 label "<label>" is not in this token's enrollment labels`. A PAT created without `--enroll-label` has no labels to offer, so it can only create enrollment tokens with no `--label`.
- **The agent ID is generated.** Passing `--agent-id` is refused with `403 agentId cannot be set with agent.enroll; it is generated`. The controller mints a random `agent-XXXXXXXX` ID and returns it in the response.

A caller with `agent.manage` is not affected: it may set any agent ID and any labels. The audit log's `resource` for each `agent.enrollment.create` entry is the enrollment token ID, the agent ID and the requested labels, for example `enr-123 agent=agent-1a2b3c4d labels=kind:linux,pool:build`.

## Cloud VM enrollment (AWS, GCP, Azure)

!!! warning "Verified only against simulated responses"
    In this release each cloud provider (AWS, GCP and Azure) was verified only against simulated responses: local JWKS servers for GCP and Azure tokens and a fake STS endpoint for AWS. It has not been run against a real cloud account. Treat it as new: try it on a non-production controller first, and report any difference from the behaviour described here.

A VM in AWS, GCP or Azure can enroll itself with the identity its cloud gives it, with no enrollment token and no provisioner PAT. The agent proves who it is, the controller checks the proof against an [enrollment policy](../reference/cli.md#agent-enrollment-identity-and-enrollment-policy), derives the agent ID from the verified identity, and returns a short-lived access credential. This is the same model as Kubernetes workload enrollment, and it uses the same `POST /api/v1/agents/enroll` endpoint.

How it works:

1. The agent reads a proof from the instance metadata service: a signed `sts:GetCallerIdentity` request (AWS), an instance identity token (GCP) or a managed-identity access token (Azure).
2. The controller verifies the proof, then requires the verified identity to match the policy: account, project or subscription, together with a role, service account or managed identity.
3. The agent ID comes from the verified identity, never from the request:

    | Provider | Agent ID |
    |---|---|
    | AWS | `aws:<account>:<instance-id>` |
    | GCP | `gcp:<project>:<instance-id>` |
    | Azure | `azure:<subscription>:<resource-group>:<vm-name>` (lowercased) |

4. Labels follow the Kubernetes rule: the policy's required labels are always applied, a label the agent requests with `--labels` is applied only if the policy lists it with `--allowed-label`, and any other requested label rejects the enrollment.
5. The agent receives an access credential only, valid for the policy's `--access-token-ttl` (5 minutes to 4 hours, default 1 hour). There is no refresh credential and nothing long-lived is written to disk. The agent proves its identity again about 15 minutes before the credential expires.

An explicit VM `--agent-id` cannot collide with a cloud agent ID, because explicit IDs cannot contain `:`. A disabled identity (`unified-cli agent identity disable`) stays disabled: that VM keeps getting `403 agent identity disabled` when it enrolls again.

The controller holds no cloud credentials. Its only outbound calls are to the public JWKS endpoints of Google and Microsoft Entra and, for AWS, forwarding the agent's own signed `GetCallerIdentity` request to an STS endpoint.

### AWS

The VM needs an instance profile. The role's trust policy must allow only the EC2 service:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": { "Service": "ec2.amazonaws.com" },
    "Action": "sts:AssumeRole"
  }]
}
```

!!! danger "The session name is chosen by whoever assumes the role"
    The controller reads the instance ID from the session name in the caller's ARN (`arn:aws:sts::123456789012:assumed-role/ci-agent/i-0123456789abcdef0`). For an instance profile, EC2 sets that name. If the trust policy also lets other principals call `sts:AssumeRole`, any of them can choose an instance-ID-shaped session name and enroll as that agent ID. The controller rejects a session name that does not look like an instance ID (`i-` followed by 8 to 17 hex digits), but that is no substitute for a trust policy that names only `ec2.amazonaws.com`. Use a role dedicated to unified-cd agents.

The role needs no permissions: any authenticated caller may call `GetCallerIdentity`. Create the policy:

```bash
unified-cli agent enrollment-policy create aws-ci --provider aws \
  --audience unified-cd --account-id 123456789012 --role-name ci-agent \
  --required-label kind:linux
```

- `--role-name` is the role name only, not the path or the full ARN.
- `--audience` is any string you choose. The agent signs it into the request in the `x-unified-cd-audience` header, and the controller requires that header to be listed in the signature's `SignedHeaders`, so a request signed for another service is refused.
- `--sts-region` (repeatable) limits the STS endpoints the controller will call. The agent always signs for the regional endpoint `sts.<region>.amazonaws.com` of the region the instance metadata reports. With no `--sts-region`, any `sts.<region>.amazonaws.com` host is accepted. When `--sts-region` is set, the global host `sts.amazonaws.com` counts as `us-east-1`. The controller calls no other host.
- China-partition STS hosts (`*.amazonaws.com.cn`) are not supported.

Start the agent on the VM:

```bash
unified-cd-agent --server https://ci.example.com \
  --enrollment-provider aws --enrollment-policy aws-ci --enrollment-audience unified-cd \
  --labels kind:linux
```

The agent uses IMDSv2, so the instance metadata service must be reachable from the agent process.

### GCP

The VM runs as a service account. The agent asks the metadata server for an identity token for the audience, and the controller verifies it as a Google ID token (issuer `https://accounts.google.com`).

```bash
unified-cli agent enrollment-policy create gcp-ci --provider gcp \
  --audience unified-cd --project-id my-ci-project \
  --service-account ci-agent@my-ci-project.iam.gserviceaccount.com \
  --required-label kind:linux
```

`--project-id` and `--service-account` (the service account email) are both required. They are matched against the token's Compute Engine project and `email` claims, and the token must carry a verified email, a project ID and an instance ID.

```bash
unified-cd-agent --server https://ci.example.com \
  --enrollment-provider gcp --enrollment-policy gcp-ci --enrollment-audience unified-cd
```

### Azure

Use a VM with a **system-assigned** managed identity. The agent requests a managed-identity access token for a resource, and that resource is the audience. Register an application in Microsoft Entra ID whose **Application ID URI** is the audience value (for example `api://unified-cd`), and use the same value in the policy and on the agent. The controller verifies the token against the signing keys of the policy's tenant and accepts both the v1 (`https://sts.windows.net/<tenant>/`) and v2 (`https://login.microsoftonline.com/<tenant>/v2.0`) issuers.

```bash
unified-cli agent enrollment-policy create azure-ci --provider azure \
  --tenant-id 00000000-0000-0000-0000-000000000000 --audience api://unified-cd \
  --subscription-id 11111111-1111-1111-1111-111111111111 \
  --managed-identity-object-id 22222222-2222-2222-2222-222222222222 \
  --resource-group ci --required-label kind:linux
```

- `--tenant-id` must be a GUID; anything else is refused with `invalid tenantId "<value>"`.
- `--managed-identity-object-id` is the object (principal) ID of the VM's system-assigned identity.
- `--resource-group` is optional. When set, the VM must be in one of the listed groups. The comparison is case-insensitive, because Azure treats resource group names that way.
- The token's `aud` must equal `--audience` exactly. If the app registration issues v2 tokens, `aud` is the application (client) ID rather than the Application ID URI, so use the application ID as the audience in that case.
- Only a plain virtual machine is accepted: the token's `xms_mirid` claim must name a `Microsoft.Compute/virtualMachines` resource. Virtual machine scale set instances and user-assigned managed identities are rejected (see Limitations).

```bash
unified-cd-agent --server https://ci.example.com \
  --enrollment-provider azure --enrollment-policy azure-ci --enrollment-audience api://unified-cd
```

### Agent settings for cloud enrollment

| Flag | Environment variable | `agent.yaml` key |
|---|---|---|
| `--enrollment-provider` (`aws`, `gcp` or `azure`) | `UNIFIED_AGENT_ENROLLMENT_PROVIDER` | `enrollmentProvider` |
| `--enrollment-policy` | `UNIFIED_AGENT_ENROLLMENT_POLICY` | `enrollmentPolicy` |
| `--enrollment-audience` | `UNIFIED_AGENT_ENROLLMENT_AUDIENCE` | `enrollmentAudience` |

All three are required together. They cannot be combined with `--enrollment-token`, `--enrollment-token-file`, `--credential-file` or `--id`: the controller assigns the ID and nothing is persisted, so the agent exits at startup with an error that names the conflict. In this mode `--labels` is a request bounded by the policy, as for the Kubernetes agent. See [Configuration](../reference/configuration.md) for the full flag table and `examples/config/agent.yaml` for a commented example.

The agent proves its identity again 15 minutes (plus up to 5 minutes of random jitter) before its credential expires. A policy `--access-token-ttl` below about 30 minutes therefore makes the agent re-enroll on nearly every call; use 30 minutes or more.

The agent fetches instance metadata directly: it ignores `HTTP_PROXY` and `HTTPS_PROXY`, does not follow redirects, and allows each metadata request 5 seconds. That keeps the metadata credentials from being sent to any host but the metadata service.

### Security notes

- GCP and Azure proofs are bearer tokens valid for up to about an hour. Anyone who can read one from the VM can replay it within that time to act as that VM's agent ID. The audience binds a token to this controller. This is the same exposure as the projected ServiceAccount token on Kubernetes.
- The AWS proof can be replayed only while STS still accepts its signature (roughly 15 minutes), and its signed audience header binds it to this controller.
- A policy is rejected at creation unless it names an audience and the account, project or subscription together with the role, service account or managed identity (Azure also needs the tenant). There is no "any VM in my account" policy.
- Whatever the cause, the caller sees only `403 enrollment policy rejected`; the reason is in the controller log (`cloud enrollment rejected` for a missing, disabled or mismatched policy or a label outside the policy, `cloud enrollment verification failed` for a proof or subject mismatch), not in the audit log (see `TODO.md`). `503 <provider> identity unavailable` means the controller could not reach STS or the JWKS endpoint. See [Troubleshooting](../troubleshooting/agents-and-enrollment.md#cloud-vm-agent-returns-403-or-503-during-enrollment).
- Cloud policies live in the controller database, so after a full database loss they must be re-created; see [Agent recovery contract](operations.md#agent-recovery-contract).

### Limitations

- Azure virtual machine scale set instances and user-assigned managed identities are not supported. Several VMs share a user-assigned identity, so a unique agent ID cannot be derived from the token. Both are tracked in `TODO.md`.
- VM tags and labels are not a policy condition, because no cloud signs them into the identity proof.
- AWS China-partition STS hosts are not supported, and the AWS instance identity document is not used.
- Identities of VMs that no longer exist are not pruned (the same is true of Kubernetes pods); tracked in `TODO.md`.

## Running the agent as a service

There is no built-in "install as a service" command — enroll the agent
(above), then point your platform's own service manager at the
`unified-cd-agent` binary directly. Two minimal, hand-written examples:

**systemd** (`~/.config/systemd/user/unified-cd-agent.service`):

```ini
[Unit]
Description=unified-cd Agent (agent-1)
After=network.target

[Service]
Type=simple
ExecStart=/usr/local/bin/unified-cd-agent --server=https://ci.example.com --id=agent-1 --enrollment-token-file=/var/lib/unified-cd-agent/enrollment.token
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
```

Enable with:

```bash
systemctl --user daemon-reload
systemctl --user enable --now unified-cd-agent
```

**launchd** (`~/Library/LaunchAgents/dev.unified-cd.agent.plist`):

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>dev.unified-cd.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>/usr/local/bin/unified-cd-agent</string>
    <string>--server=https://ci.example.com</string>
    <string>--id=agent-1</string>
    <string>--enrollment-token-file=/var/lib/unified-cd-agent/enrollment.token</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
</dict>
</plist>
```

Load with `launchctl load ~/Library/LaunchAgents/dev.unified-cd.agent.plist`.

Both examples omit `--credential-file`: it defaults to
`$HOME/.unified-cd/<agent-id>/credential.json` when unset, so nothing needs to be
customized there for a fresh host. They also deliberately omit `--labels`:
an enrolled agent's labels are fixed at enrollment time (`unified-cli agent
enrollment create --label ...`), and the agent's own `--labels` flag is
ignored for every agent, so passing it to the service would have no effect.

On Windows, use Task Scheduler (or a wrapper such as NSSM or WinSW) to run
`unified-cd-agent.exe` with the same flags at logon/boot; there is no
first-party template for it.

## Agent Labels

Agents announce labels (tags) at startup. The controller uses them for `agentSelector` matching.

```bash
UNIFIED_AGENT_LABELS=kind:linux,pool:build ./bin/unified-cd-agent \
  --server https://controller.example.invalid \
  --credential-file /var/lib/unified-cd-agent/credentials.json \
  --enrollment-token-file /var/lib/unified-cd-agent/enrollment.token

# Or via the --labels flag
./bin/unified-cd-agent --labels kind:linux,pool:build ...
```

### Automatic hostname label

When registering an agent, the controller automatically appends `hostname:<agent-hostname>`
if no explicit `hostname:*` label is present. This lets you pin a job to a specific machine
via `agentSelector` without needing to configure `--labels`.

```yaml
spec:
  agentSelector:
    - hostname:ci-worker-03
```

If the client already supplies a `hostname:*` label, that value takes precedence and
no duplicate is added.

---

## agentSelector

`spec.agentSelector` in a Job is the list of labels that a qualifying agent must have.
The controller uses PostgreSQL's `<@` (contained-by) array operator to check
`agent_selector <@ labels` — i.e. the selector must be a subset of the agent's label
set (`internal/store/postgres.go`) — this is an **AND match** (no OR support).

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: build
spec:
  agentSelector:
    - kind:linux
    - pool:build
  steps:
    - name: build
      run: make build
```

### Parameter expansion

Each element of `agentSelector` supports `{{ .Params.X }}` expansion using the Run's input
parameters (defined in `spec.params.inputs`). The params available at run creation time
(whether triggered via API, webhook, `call:`, or the cron scheduler) are used for expansion.

```yaml
spec:
  params:
    inputs:
      - name: pool
        type: string
        required: true
  agentSelector:
    - "pool:{{ .Params.pool }}"
```

```bash
unified-cli run trigger build --param pool=build-arm64
# → agentSelector is expanded to ["pool:build-arm64"] at runtime;
#   only agents with that label can claim the run
```

All four run-trigger paths route runs identically: each resolves the Run's
params first, then expands `agentSelector` with those params before creating
the Run. Scheduled (cron) runs use the schedule's configured params (falling
back to each input's declared `default`) as the expansion context, the same
as any other trigger.

---

## Capabilities and routing

Alongside labels, every agent advertises a typed `capabilities` list —
`native`, `container`, `pod`, `securitycontext`, `podtemplate`, `hostcompat` or `durable` — describing what kind of step
execution it can actually perform. Unlike labels (author-chosen, free-form topology tags),
capabilities are auto-detected and self-reported by the agent at startup (and
on every subsequent registration) — there is no admin flag or enrollment
setting to configure them, so they cannot be mistyped or forgotten by a job
author:

| Capability | Meaning | Reported by |
|---|---|---|
| `native` | Can run a step as a plain host process | Standard agent (when a native shell is found at startup, unless native execution is disabled with `--disable-native`; see [Disabling native execution](#disabling-native-execution) and [Native shell not found](#native-shell-not-found)) |
| `container` | Can run a step inside an isolated container | Standard agent (when a container runtime — docker/podman/nerdctl — is detected), Kubernetes agent (always) |
| `pod` | Can build a Kubernetes Pod | Kubernetes agent (always) |
| `securitycontext` | Can honour a job's `securityContext` (`runAsUser`, `fsGroup`, ...) the way Kubernetes does | Standard agent, only when its startup probe passes (see [Job isolation notes](../reference/configuration.md#job-isolation-notes)). The controller adds it to every agent that advertises `pod`; the Kubernetes agent does not report it itself. |
| `podtemplate` | Understands this release's pod schema: a named [PodTemplate](../user-guide/resources/pod-template.md)'s controller snapshot, and pod `volumes` with container `volumeMounts` | Standard agent, whenever a container runtime is detected, and the Kubernetes agent (always). A job that names a PodTemplate, or whose pod declares `volumes` or `volumeMounts`, is routed only to agents that advertise it, so an agent that predates the resource (and would drop those fields) never claims it. |
| `hostcompat` | Drops the Kubernetes scheduling and sizing settings of a pod that sets [`podTemplate.hostCompatible`](../user-guide/resources/pod-template.md#running-a-kubernetes-shaped-template-on-a-host-agent) (and logs each one) | Standard agent, whenever a container runtime is detected. The controller adds it to every agent that advertises `pod`; the Kubernetes agent does not report it itself. A run needs it only when the job sets the flag and the flag changes the routing (the pod would be Kubernetes-only without it, including pods whose droppable keys are empty). |
| `durable` | Journals its runs in the controller so that another agent of the same takeover group can take a run over when this agent is lost (see [Durable runs and Spot nodes](kubernetes-integration.md#durable-runs-and-spot-nodes)). It never routes jobs: it only marks the run durable at claim time. | Kubernetes agent, only when it has an `agentName` and `durableRuns` is not `false`. The standard agent never reports it. An older controller rejects the registration with `unknown capability: durable`, so upgrade the controller first. |

The standard agent reports `["native"]`, or `["native", "container", "podtemplate", "hostcompat"]` once it
detects a container runtime at startup, plus `securitycontext` when its startup
probe shows that runtime honours a `securityContext`. The Kubernetes agent reports
`["pod", "container", "podtemplate"]`, plus `durable` when durable runs are on (it has an
`agentName` and `durableRuns` is not `false`).

With `--disable-native`, or when the agent finds no native shell at startup, the
standard agent leaves `native` out of that list (see
[Disabling native execution](#disabling-native-execution) and
[Native shell not found](#native-shell-not-found)).

The controller also **normalizes** every capability set it stores: `pod` implies
`securitycontext` and `hostcompat`. A Kubernetes agent, whether from before `securitycontext` existed or
current, reports only `["pod", "container"]` (or `["pod", "container", "podtemplate"]`); the controller records it with `securitycontext` and `hostcompat` added, so it claims the `securityContext` jobs it
always ran, during an upgrade as well as after, and a new Kubernetes agent is never rejected
by an older controller that does not know the name. A standard agent is never given the
capability this way: it has to earn it with the startup probe.

The standard agent logs what it registered as, so a host that came up without
`container` is visible in its own log:

```
INFO agent registered agentId=build-01 capabilities=[native]
```

When no runtime was found, a warning carrying the detection error comes first:

```
WARN no container runtime: this agent will not run isolated (container) jobs; restart the agent once a runtime is available agentId=build-01 error="no container runtime available (looked for [...])"
```

When a runtime was found but the startup probe failed, the registration line
lacks `securitycontext` and a warning names the check that failed:

```
WARN container runtime cannot honour securityContext (a file created in the workspace has group 54323, want 54321: setgid inheritance did not give it the fsGroup); jobs that set securityContext will not be routed to this agent agentId=build-01
```

Detection and the probe run once per agent process. A runtime installed,
started or put on `PATH` after the agent started is not picked up until the
agent is restarted.

### Automatic routing

At trigger time (a direct `POST /runs/trigger`, a webhook delivery, a
`call:` step's child run, or a fired Schedule (cron) trigger — all four go
through the same inference), the controller looks at the job's spec and
works out which capability a run of it needs:

- `spec.native: true` → `native`.
- `spec.podTemplate` is set and the merged pod (the named PodTemplate's snapshot, the job's
  `override` and any `uses:` contribution, or the inline `spec`) uses a feature the standard
  agent's claim pod can't honor at all — a pod-spec field beyond `containers`, `volumes` and
  `securityContext` (`serviceAccountName`, `nodeSelector`, `initContainers`, ...), a volume
  that is not a plain `emptyDir`, an `emptyDir` with a `sizeLimit` or `medium`, a
  `workspaceSizeLimit` on the template, or a container field outside the host-supported set
  (`envFrom`, `ports`, a `volumeMounts` entry for anything but an `emptyDir` volume, ...) →
  `pod`. See [PodTemplate](../user-guide/resources/pod-template.md#which-agent-runs-a-job-that-names-a-template).
- `spec.podTemplate` names a template (`podTemplate.name`) → the capability above **plus**
  `podtemplate`, so an agent that predates the resource never claims it. A pod routed to
  `container` that declares any pod `volumes` or container `volumeMounts` (an inline `emptyDir`, for
  example) needs `podtemplate` too, for the same reason: an agent from before this release drops them.
- `spec.podTemplate` sets `hostCompatible: true` and the pod would otherwise run on a host agent but
  for settings a host agent can drop (pod-level `nodeSelector`, `affinity`, `tolerations`,
  `serviceAccountName`, `priorityClassName`, `topologySpreadConstraints`; container
  `resources.requests`, and `resources.limits` entries other than string `cpu`/`memory`) → those
  settings no longer force `pod`, and the run needs `hostcompat` **plus** the capability it would
  otherwise need. A pod that also sets any other Kubernetes-only field is still `pod`, and a flagged
  pod with none of these keys does not need `hostcompat`. An empty or null droppable key drops nothing
  but still needs it, because an older host agent would refuse the run. The standard agent logs one
  run-log line per dropped setting (`<origin> sets <path>: ignored on host agent`; values are never printed).
- `spec.podTemplate` sets a `securityContext` (pod level, container level, or
  both) whose fields and values the standard agent honours — the identity fields
  `runAsUser`, `runAsGroup`, `runAsNonRoot`, `supplementalGroups`, `fsGroup`,
  `fsGroupChangePolicy` and `supplementalGroupsPolicy: Merge`, and the hardening
  fields `allowPrivilegeEscalation: false`, `capabilities.drop` (and
  `capabilities.add` limited to `NET_BIND_SERVICE`), `readOnlyRootFilesystem`,
  `privileged: false`, `procMount: Default` and `seccompProfile` /
  `appArmorProfile` of type `RuntimeDefault` — → `container`
  **and** `securitycontext`. Only an agent that advertises both can claim it: a
  standard agent whose startup probe passed, or a Kubernetes agent. A
  `securityContext` that uses anything else is pinned → `pod`: `sysctls`,
  `seLinuxOptions`, `windowsOptions`, `supplementalGroupsPolicy: Strict`,
  `seccompProfile` / `appArmorProfile` of type `Unconfined` or `Localhost`,
  `privileged: true`, `capabilities.add` of anything but `NET_BIND_SERVICE`,
  a `procMount` other than `Default`, and any key not listed.
  A `securityContext` mixing honoured and pinned values is pinned as a whole. See
  [Running as a non-root
  user](../user-guide/writing-jobs/isolation-and-containers.md#running-as-a-non-root-user).
- `spec.podTemplate` is set and a container's field is host-supported by
  *name* but uses a sub-field the host only partially honors: a
  `resources.requests` entry; a `resources.limits` key other than `cpu`/
  `memory` as a string (an extended resource such as `nvidia.com/gpu`,
  `resources.claims`, or a bare numeric `cpu`/`memory` value); or an `env`
  entry with no literal `value` (i.e. `valueFrom`) → `pod`. See [Kubernetes
  Pod
  Template](../user-guide/writing-jobs/isolation-and-containers.md#kubernetes-pod-template-podtemplate)
  and the [sub-field routing migration
  guide](migrations/podtemplate-subfield-routing.md).
- Everything else (the isolated default, or a host-runnable `podTemplate`
  without a `securityContext`) → `container`.

That inferred requirement travels with the run and gates claiming. It is
derived from the spec that will actually execute: a run whose `uses:` steps
resolve git templates is re-derived after resolution, because a template can
contribute pod-level fields (such as `volumes`) that make a run Kubernetes-only
which did not look that way as submitted. The requirement therefore gates
claiming: an agent
may only claim a run if its `capabilities` are a superset of the run's
required capability, **in addition to** the existing `agentSelector` label
match — both must pass. In practice this means:

- A `native: true` job is only ever claimed by a standard agent, never by a
  Kubernetes agent (which has no concept of running outside a Pod).
- A `podTemplate` job that only Kubernetes can satisfy (a template or override that sets
  `serviceAccountName`, `nodeSelector` or another pod-level field, a non-`emptyDir` volume,
  `resources.requests`, an unqualified `resources.limits`
  key, a non-literal `env` entry, etc.) is only claimed by a Kubernetes
  agent. `podTemplate.workspace.mountPath` and `reuse` are **not** among
  them — the standard agent honors the mount path and pools claim pods for `reuse` (see [Claim-pod
  pool](#claim-pod-pool-podtemplatereuse)), so neither forces Kubernetes; see [Kubernetes Pod
  Template](../user-guide/writing-jobs/isolation-and-containers.md#kubernetes-pod-template-podtemplate).
  (The `pvc` block under `workspace` that an earlier release also accepted has been removed;
  persistence is now a [named volume](#named-volumes).)
- A `podTemplate` job with `hostCompatible: true` has no Kubernetes preference: unless an
  `agentSelector` says otherwise, either kind of agent may claim it, and a host agent drops the
  settings listed above. A job that needs `serviceAccountName`, `nodeSelector` or the resource
  requests to take effect should select a Kubernetes agent (`agentSelector: [kind:kubernetes]`).
- A `podTemplate` job built entirely from features the standard agent's claim
  pod already supports in full (plain `name`/`image` containers, literal
  `env` values, `resources.limits` restricted to `cpu`/`memory` as strings)
  can be claimed by **either** agent type.
- A `podTemplate` job whose only special feature is a host-honoured
  `securityContext` can be claimed by a Kubernetes agent or by a standard agent
  that advertises `securitycontext`. A standard agent that failed its startup
  probe, or that predates the capability, never claims it, because it would
  silently drop the fields. A fleet with no Kubernetes agent used to leave such a
  job `Queued` forever; it now runs on a qualifying standard agent.
- A run keeps the routing computed when it was created. A run that is already
  `Queued` when the controller is upgraded stays `pod`-pinned; a replay
  recomputes it.

This is automatic — you don't need to hand-write an `agentSelector` just to
keep native jobs off Kubernetes or podTemplate jobs off the standard agent
the way earlier releases required.

**Volumes add a further condition.** A job that mounts [named
volumes](#named-volumes) (`spec.volumes`) is claimed only by an agent that
declares at least one candidate name for every entry, in addition to the
capability and label checks. That is not a capability string: the agent
advertises its volume names separately, as the `volumes` field of its
registration, which the controller matches against each run's
(template-expanded) volume names when the run is queued. Unlike capabilities,
which fall back to a legacy baseline for an agent that reports none (see
Legacy agents below), volumes have no such fallback: an agent that declares
no volumes covers none. A job naming a volume no suitable agent declares
stays `Queued` (see [Job stays Queued: no agent declares
volume](../troubleshooting/runs-and-scheduling.md#job-stays-queued-no-agent-declares-volume)).

**Legacy agents** (an agent binary from before capability routing, or any
agent whose record carries no `capabilities`) are treated as a standard host
agent that advertises `native` and `container`. They keep claiming `native`
and `container` runs by `agentSelector` labels, same as before this feature
shipped, so a rolling upgrade (some agents already on the new binary, some
not) does not strand the runs an old host agent could run correctly. They can
never claim a `pod` run: a record without capabilities can only belong to a
host agent, because the Kubernetes agent has always advertised `pod`, and a
host agent would drop the pod-level fields of a `pod` run (`nodeSelector`,
`volumes`, `initContainers`, `override`, a named template's pod-level fields) and still report
success. For the same reason they can never claim a `securitycontext` run:
the baseline does not include `securitycontext`. The same baseline applies to an
agent ID that has no record at all.

An agent's record can lose its capabilities after registration: a heartbeat
re-creates a minimal record when something deleted it (for example a
duplicate-ID instance deregistering at the end of a start-before-stop
rollout), and that record has none. Every agent therefore sends its
capability set with each claim poll, and the controller writes it back when
it is non-empty (an empty or missing set never clears what is stored). A
current Kubernetes agent is back to claiming `pod` runs on its next poll. An
agent built before this change sends no set on a claim, so in that situation
it stays on the legacy baseline until it restarts and re-registers; during a
rolling upgrade, upgrade the Kubernetes agents too.

An unknown capability string in an agent's registration request (anything
other than `native`, `container`, `pod`, `securitycontext`, `podtemplate`, `hostcompat` or `durable`) is rejected with
`400` — the agent is not recorded, rather than silently accepted with a
capability set that would never match anything. A controller that predates
`securitycontext` rejects a new standard agent's registration this way
(`400 unknown capability: securitycontext`), and a controller that predates
[PodTemplate](../user-guide/resources/pod-template.md) rejects a new standard or Kubernetes agent
with `400 unknown capability: podtemplate`. A controller that predates `hostcompat` rejects a new standard agent that has a container runtime with `400 unknown capability: hostcompat`. A 4xx is a permanent error, so the agent
logs `permanent error, giving up retry` (`status=400`) and exits; restart it after the
controller is upgraded (or let your service manager do so). Upgrade the controller first,
then the agents. The [host-agent securityContext migration
note](migrations/2026-10-23-host-security-context.md) covers which jobs change routing, the
startup probe and the `0777` workspace change.

A host agent from before `hostcompat` never claims a job that sets `hostCompatible` where the flag
changes the routing. While the host agents are being upgraded the run stays `Queued` with `no registered agent
provides capability hostcompat; upgrade the host agents to run jobs that set
podTemplate.hostCompatible`. Upgrade the controller first: a controller from before `hostcompat` rejects a
new host agent's registration with `400 unknown capability: hostcompat` (see above), and the agent exits.

**If no registered agent can satisfy a job's inferred capability and
selector**, the run stays `Queued` indefinitely rather than failing — see
[Job stays Queued / unschedulable
warning](../troubleshooting/runs-and-scheduling.md#job-stays-queued-unschedulable-warning) in the
Troubleshooting guide for how the Web UI surfaces this and how to fix it.

### Disabling native execution

A `native: true` job runs as a plain process on the agent host with the agent's own
privileges and no isolation. To keep a host agent from ever doing that, disable native
execution:

| Setting | Value |
|---|---|
| Flag | `--disable-native` |
| Environment | `UNIFIED_AGENT_DISABLE_NATIVE=true` |
| Config key | `disableNative: true` |

The default is off: native execution stays allowed, so existing agents are unchanged. When it
is on, the agent:

- **does not advertise `native`**, so the controller never routes a `native: true` job to it.
  It still advertises `container` when a runtime is detected, and isolated jobs run as usual.
  A `native: true` job with no other agent that advertises `native` stays `Queued`
  ([unschedulable warning](../troubleshooting/runs-and-scheduling.md#job-stays-queued-unschedulable-warning)).
- **fails any native run that still reaches it** (for example from stale routing) with
  `native execution is disabled on this agent (disableNative / --disable-native); ...`.
- **refuses to start** with `native execution is disabled (disableNative) and no container
  runtime is available: the agent would have no capabilities` when no container runtime is
  usable, because it could then run nothing.

An agent that finds no native shell at startup behaves the same way without being asked to; see
[Native shell not found](#native-shell-not-found).

---

## Windows Agents

On Windows hosts, the steps of a `native: true` job run via [Git Bash](https://git-scm.com/download/win)
(Windows does not have a native POSIX shell). Git Bash is optional: isolated jobs run in Linux
containers through the `ucd-sh` shim and never use it. An agent without Git Bash starts anyway and
simply does not advertise `native` (see [Native shell not found](#native-shell-not-found)).

Each host step runs inside its own Windows Job Object (`KILL_ON_JOB_CLOSE`), so cancelling a
step kills the whole process tree, including grandchildren the shell spawned. The step's
process is created suspended, placed in the job, and only then resumed, so it cannot spawn a
descendant that escapes the job. If the agent cannot place the process in a Job Object, it
kills the process without running it and the step fails with
`step not started: could not confine process to a Job Object: ...`; there is no fallback that
would leave descendants unkillable on cancellation.

### Native shell not found

At startup every standard agent looks for the shell that `native: true` steps use:

- **Windows:** Git for Windows at its known install locations (e.g.
  `C:\Program Files\Git\bin\bash.exe`), then a `bash` on `PATH`. The WSL launcher
  `%SystemRoot%\System32\bash.exe` is never accepted.
- **Linux and macOS:** `bash` on `PATH`.

The path found is the one used to run native steps; the agent never execs a bare `bash`.

If no shell is found the agent **does not exit**. It logs a warning and leaves `native` out of its
capabilities, exactly like [`--disable-native`](#disabling-native-execution), so the controller
never routes a `native: true` job to it. Isolated jobs keep working when a container runtime is
available.

```
WARN no native shell: this agent will not run native (host process) jobs; install Git for Windows (https://git-scm.com/download/win) or put a Git Bash bash.exe on PATH and restart the agent to enable them agentId=build-01
```

If the agent has no native shell **and** no container runtime it would have no capabilities, so it
refuses to start:

```
no native shell (bash) and no container runtime are available: the agent would have no capabilities; install Git for Windows (https://git-scm.com/download/win) or put a Git Bash bash.exe on PATH, or install a container runtime
```

Detection runs once per agent process: install Git for Windows (or bash) and restart the agent to
enable native jobs. A `native: true` job that still reaches an agent without a shell (stale routing)
fails with `native execution is unavailable on this agent: no native shell (bash) was found at startup; ...`.
A `native: true` job with no other agent that advertises `native` stays `Queued`
([unschedulable warning](../troubleshooting/runs-and-scheduling.md#job-stays-queued-unschedulable-warning)).

### UNIFIED_AGENT_OS environment variable

Every `step.run` receives the `UNIFIED_AGENT_OS` environment variable (Go's `runtime.GOOS`:
`windows` / `linux` / `darwin`). Job authors can use this to branch on OS.

> **Isolated jobs and scopes always run in Linux, regardless of host OS.** A
> step in an isolated job (the default — see [Job Isolation: `native` and the
> claim pod](../user-guide/writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)) or a `uses:`
> scope step always executes in a Linux container, so `UNIFIED_AGENT_OS` is
> `linux` there even when the agent's host is Windows or macOS
> (`internal/agent/agent_os.go: agentOSForStep`). Only steps in a `native:
> true` job run directly on the host and report the host's `runtime.GOOS`.

```yaml
steps:
  - name: platform-specific
    run: |
      if [ "$UNIFIED_AGENT_OS" = "windows" ]; then
        echo "Running in Git Bash on Windows"
      else
        echo "Running in native Unix shell"
      fi
```

---

## Object transfer (`objectTransfer`)

The host agent holds no object store credentials. For `uploadArtifact`,
`downloadArtifact` and `cache` steps it asks the controller for a presigned URL
for exactly one object and one operation (authenticating with its own agent
credential, for runs it has claimed), then moves the archive to or from the
store itself. The controller decides the cache namespace and the object key.
Caches therefore need no agent configuration.

`objectTransfer` chooses the path:

| Value | Behaviour |
|---|---|
| `direct` (default) | The agent uses presigned URLs and talks to the object store itself. **The agent must be able to reach the store endpoint** the controller is configured with (`UNIFIED_S3_ENDPOINT`), including DNS and TLS trust for it. A store that cannot presign (for example the controller's local-disk store) makes the controller answer in `controller` mode automatically, so this value still works there. |
| `controller` | The agent streams every artifact and cache archive through the controller (`/api/v1/runs/{id}/objects/...` for caches, `/api/v1/runs/{id}/artifacts/{name}` for artifacts) and never contacts the store. Use it for agents that cannot reach the store endpoint. The controller carries all the archive bytes. |

Set it with `objectTransfer:` in the agent config file, `UNIFIED_OBJECT_TRANSFER`,
or `--object-transfer`; any other value is a startup error
(`objectTransfer: must be "direct" or "controller", got "<value>"`).

The cache store flags `--cache-endpoint`, `--cache-key`, `--cache-secret` and
`--cache-bucket` (and their `UNIFIED_CACHE_*` env vars and YAML keys) were
removed. An agent with any of them set refuses to start; see the
[migration guide](migrations/2026-11-20-run-scoped-object-access.md).

---

## Kubernetes Agent

The sections above are host-agent-centric; the k8s-agent participates in the same
`agentSelector` routing with a few Kubernetes-specific differences:

- It auto-registers a `kubernetes` label in addition to any configured `labels`
  (`internal/k8sagent/agent.go`), so `agentSelector` can target k8s pools without
  extra configuration.
- It supports `call:` steps like the standard agent.
- It runs job/scope steps as Pods and attaches an artifact sidecar
  (`unified-artifact`) for `uploadArtifact`/`downloadArtifact`/`cache` steps.
- Its runs are **durable** by default: a run survives the loss of the agent Pod because another
  agent of the same takeover group (cluster + namespace + `agentName`) takes it over. The
  standard (host) agent has no such mechanism: when it is lost, the stuck-run reaper fails its
  runs (see [Orphaned-Run Recovery](high-availability.md#orphaned-run-recovery)). Configure it with
  the agent's `agentName` and `durableRuns` fields and the controller's `--takeover-timeout`
  ([Configuration](../reference/configuration.md#k8s-agent-config-fields)); the behaviour and its
  limits are in [Durable runs and Spot nodes](kubernetes-integration.md#durable-runs-and-spot-nodes).

See [Kubernetes Integration Guide](kubernetes-integration.md) for full setup,
sidecar, and pod-lifecycle details.

---

## Job isolation on the standard agent (claim pod)

By default (unless a job sets `spec.native: true`), the standard agent runs
a claim's steps inside a per-claim "claim pod": a pause container that owns
a network namespace, plus one container per `podTemplate.spec.containers`
entry (and an injected primary container if none is defined), all joined to
the pause container's netns and sharing the claim's per-job workspace via a
bind mount. This mirrors the Kubernetes agent's real Pod: `podTemplate`
sidecars are reachable at `localhost` from a default step, and no host ports
are ever published, so concurrent claims never collide. See [Job Isolation:
`native` and the claim pod](../user-guide/writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)
in the Job Reference for the full model and YAML examples.

**Supported container runtimes:** docker, podman, nerdctl. Apple's
`container` CLI is **not** auto-detected and is **not** supported for
isolated jobs — there is no reliable `--network container:<id>` equivalent
for it, so it can't back a claim pod. It is selectable only via an explicit
`--container-runtime container`, and only for non-isolated `runsIn.image`
steps. macOS hosts run isolated jobs via docker or podman.

**docker-compose deployments:** The bundled compose stacks (repo-root
`docker-compose.yaml` and `deployments/docker/docker-compose.yaml`) run a
Docker-in-Docker (`dind`, `privileged: true`) sidecar so the host agent can
execute isolated jobs, not just `native: true` ones. The agent reaches the
dind daemon via `DOCKER_HOST` and shares the `ucd-workspaces`
volume with dind at the same path (`UNIFIED_AGENT_WORKSPACE_DIR=/ucd-workspaces`)
so a job container's workspace bind mount — resolved by the dind daemon —
sees the files the agent wrote. In the repo-root dev stack the dind daemon
listens on plain TCP 2375 on the compose network; this is for local/dev use, so
do not expose it beyond the compose network. The production stack
(`deployments/docker/`) instead runs dind with mutual TLS on 2376
(`DOCKER_HOST=tcp://dind:2376`, `DOCKER_TLS_VERIFY=1`, client certificates from
a read-only `dind-client-certs` volume holding only the client certificates) and publishes no dind port to the host. dind
is still `privileged`, so anything that can reach the daemon can take over the
dind container.

**Agent flags/config for the claim pod:**

| Flag | Config key | Default | Purpose |
|---|---|---|---|
| `--pause-image` | `pauseImage` | `busybox:1.36`, pinned by digest | Image for the pause (netns-holder) container, one per claim. Unlike the runner, it is not derived from the agent's version. |
| `--runner-image` | `runnerImage` | `ghcr.io/eirueimi/unified-cd-runner:<agent version>` (`:latest` for a build with no release version) | Primary container image injected when the job's `podTemplate` defines none. The default is the runner published with this agent's release; set a digest to pin it (see [Default images and the pause image digest](operations.md#default-images-and-the-pause-image-digest)). |

The host agent pulls the claim pod's images as a separate step bounded by `--pod-pull-timeout`
(`podPullTimeout`, default 30m), then creates and starts the containers within `--pod-start-timeout`
(`podStartTimeout`, default 5m). If the run is cancelled (or reaped) while the images are still being
pulled or the pod is starting, the agent abandons the claim: it removes any containers already created
and sends no `FinishRun`, because the controller already holds the run's final status. See
[Agents and Enrollment troubleshooting](../troubleshooting/agents-and-enrollment.md#a-host-agent-run-fails-with-claim-pod-image-pull-exceeded-podpulltimeout)
for the timeout failures. Images whose reference has no digest and either no tag or the tag `latest` are
pulled on every claim, even when already on the host; see
[Migrating: host agent claim-pod behaviour](migrations/2026-11-20-host-claim-pod-parity.md) for what that
means for local-only images and rate-limited registries.

Creating a claim pod's containers can be slow, notably on the `vfs` storage driver and on fuse-overlayfs
(rootless docker/podman), where every container layer is copied or emulated in userspace. Setting
`podTemplate.reuse: true` amortises that cost across runs (see
[Claim-pod pool](#claim-pod-pool-podtemplatereuse)); changing the storage driver is outside what the agent
manages.

See [Configuration Reference: Agent Flags](../reference/configuration.md#agent-flags) for
the full flag list. For `podTemplate.reuse`, see [Claim-pod pool](#claim-pod-pool-podtemplatereuse).

### Shim installation (`ucd-sh`)

Every claim-pod container (the primary `job` container, `podTemplate`
sidecars), every `uses:`-scope container, and the workspace-cleanup
container needs the `ucd-sh` shim binary to exec into: it's both the
default `run:` interpreter (`/.ucd/ucd-sh -c`) and the keep-alive
(`/.ucd/ucd-sh pause`, replacing `sleep infinity`). Unlike the k8s-agent
(which self-installs the shim into an `emptyDir` via a prepended init
container — see [Kubernetes Integration: `/.ucd` shim
injection](kubernetes-integration.md#ucd-shim-injection)), the standard
agent has a real host filesystem, so it takes a simpler path:

1. **At startup**, before serving any claims, `cmd/unified-cd-agent`'s `main()`
   writes the `ucd-sh` binary embedded in the agent's own binary
   (`internal/shim/embedded`) to
   `<workspace-dir>/.ucd-tools/ucd-sh` (mode `0755`). Keeping `.ucd-tools`
   inside the workspace base makes it visible to remote container runtimes
   that share that base.
2. **Every container the agent creates afterward** — claim-pod containers,
   `uses:`-scope containers, the workspace-cleanup container — bind-mounts
   that tools directory **read-only** at `/.ucd`, the same reserved path the
   k8s-agent uses.
3. **A zero-byte embed is a hard startup failure**, not a first-exec
   surprise. The `ucd-sh` binary is embedded from the committed, generated
   `internal/shim/embedded/ucd-sh-<arch>` bytes (produced by `go generate
   ./internal/shim/embedded/`).
   If that file is missing or truncated, `InstallShim` refuses to start
   rather than let every isolated job fail its first exec with an opaque "no
   such file" error. Regenerate with `go generate ./internal/shim/embedded/`
   and rebuild. The failure is logged and the process exits immediately:

   ```
   install ucd-sh shim failed error="ucd-sh shim is not embedded in this agent binary (0 bytes): the committed internal/shim/embedded/ucd-sh-<arch> is missing or empty — run `go generate ./internal/shim/embedded/` and rebuild before starting the agent"
   ```

This check is a startup-time hard-fail so a misconfigured agent never silently
degrades into a confusing per-step failure. (A missing native shell is not a
hard-fail by itself: see [Native shell not found](#native-shell-not-found).)
**Native steps are unaffected**: a
`native: true` job's steps still run as plain host processes under host
`bash -lc` (or an explicit `shell:`), never touching `/.ucd` or the shim —
see [Job Reference: `native: true`](../user-guide/writing-jobs/isolation-and-containers.md#native-true-host-process-jobs).

#### Compose development builds

The root `docker-compose.yaml` agent service keeps the repository bind-mounted
at `/app` so Air can watch Go source changes. For every rebuild, Air copies
that source into a disposable container-local `/tmp/unified-cd-agent-src`
tree, excluding `.git`, `tmp`, and both `ucd-sh` embed paths. It prepares and
builds the real shim only in that temporary tree, then writes the resulting
agent executable to `/app/tmp/unified-agent`. Consequently, Compose rebuilds
never write generated shim bytes to
`/app/internal/shim/embedded/ucd-sh-amd64` or
`/app/internal/shim/embedded/ucd-sh-arm64` in the host bind mount.

### Troubleshooting isolated claims

If a claim fails before any step runs — no container runtime found, the
claim pod failed to start (e.g. image pull failure), or workspace
preparation failed — the agent fails the run immediately and writes the
reason as a **"System"** line in the run's own logs (internally `stepIndex
-1`, shown in the Web UI/CLI logs as a system-level entry rather than
attached to any step). Check the run's log output first, even if no step
appears to have started; the actionable error (e.g. "isolated job requires a
container runtime (docker/podman/nerdctl); mark the job native: true or
route it via agentSelector") is there, not just in the agent's own process
log.

### Crash-orphaned claim containers

The claim pod's pause and sidecar containers (and the containers of
`runsIn.image` scopes) are long-lived processes, not `--rm`, and the agent
tears them down itself when the claim finishes. If the agent process exits
ungracefully mid-claim (killed, OOM, host reboot) that teardown never runs and
the containers are left on the host.

The host agent cleans these up on its next start. Every claim-pod container
(pause, sidecars, job) and every scope container is created with these labels:

| Label | Value |
|-------|-------|
| `unified-cd/agent-id` | the agent's ID |
| `unified-cd/claim-pod` | `true` on claim-pod containers |
| `unified-cd/scope` | `true` on scope containers |

At startup, before any slot takes a claim, the agent lists the containers
labelled with its own ID and removes each one that is a claim-pod or scope
container, then logs `removed orphaned containers from a previous agent
process` with a `count`. Nothing else is touched: containers of other agents,
and containers without these labels, are left alone.

The sweep is bounded to two minutes; if the runtime hangs, the agent logs a
warning and continues starting. It is skipped, with an Info log line, when the
agent has no ID, when no container runtime is available, or when the runtime is
Apple `container`.

Because the sweep trusts the label, **each agent process must have its own
agent ID, and only one process may run per ID.** Two live processes sharing an
ID would delete each other's running claim containers at startup. The same
applies to the agent's registration: a restarted agent re-registers under the
same ID, so give every host agent a distinct, stable ID.

To inspect what the sweep would remove:

```bash
docker ps -a --filter label=unified-cd/agent-id=<id>
```

The same filter works with `podman` and `nerdctl`.

Limits:

- Containers created by an agent from before this change carry no labels and
  are never swept. Remove them once by hand after upgrading, for example:

  ```bash
  docker ps -a --filter ancestor=<pauseImage>      # list, then docker rm -f <id> ...
  podman ps -a --filter ancestor=<pauseImage>
  ```

  Sidecar and scope containers of those old claims use their own images; list
  them with `docker ps -a` and remove the stale ones.
- The sweep needs a docker, podman or nerdctl runtime. Apple `container` scope
  containers are not labelled and are not swept.
- The Kubernetes agent is unaffected: it reaps orphaned pods with its own pod
  garbage collector (`runPodGC`, see [High availability](high-availability.md)).


### Claim-pod pool (`podTemplate.reuse`)

A job that sets `podTemplate.reuse: true` lets the host agent keep its claim pod after the run and hand
it to a later run, so the sidecars (a database, a cache) and the job container do not have to be pulled
and started again. The Kubernetes agent has the same switch; see [Pod reuse](kubernetes-integration.md#pattern-4-pod-reuse-faster-start).

**What is kept, and what is not.** A reused pod keeps the container filesystems outside the workspace,
background processes started by an earlier step, and the state inside its sidecars (rows in the
database, a warm cache). It does not keep the workspace: before the next run, the agent empties it from
inside the pod as root (dot-files included), then re-applies the pod's `fsGroup`. If that fails, the
agent removes the old pod, logs `reused claim pod could not be prepared; creating a fresh one`, and
starts a new one. The fresh start gets its own `podStartTimeout`, so a run whose reuse attempt itself ran
into the timeout can spend up to twice `podStartTimeout` before its steps begin. Step environment variables, secrets and credentials are passed to each step at exec
time and are never part of the pod, so a later run does not inherit them. Treat everything else in the
pod as shared between runs of the job: do not rely on a reused pod being clean.

**Pool scope.** An idle pod is held per workspace directory, that is per job and per `maxConcurrent`
slot. The workspace directory is per job, so another job never meets this job's idle pod. A run reuses
a pod only when it is the same job on the same slot, the pod's fingerprint matches and the workspace
directory is still the one the pod was released with (a run that is not pooled, for example after
`reuse` was switched to `false` and back, replaces the directory, and the pod is then removed instead
of reused). With many slots, the same job lands on different slots and finds no idle pod there, so the
hit rate is best with few slots. A different fingerprint on the slot removes the idle pod it finds
there.

**Trust.** Anything a step writes outside the workspace persists to the next run of the same job on that
slot, whatever triggered it (another branch, another user, a webhook): credentials a step leaves in `$HOME`
(`docker login`, a git credential store, a cloud CLI profile), files in `/tmp`, and installed tools. Only
set `reuse: true` on jobs whose runs you would let see each other's container state, and have steps clean
up credentials they create.

**Fingerprint.** The fingerprint is a hash of everything the pod's containers were created from: the job
name, the workspace paths, every container's definition (image reference, environment, resource
limits, command and args, security context, pod-level security context), the **resolved image ID** of
every image, the pause and runner images, the tools directory, and the rootless user-namespace limit.
The images are the per-run expanded references (the controller expands the `podTemplate` with the run's
parameters and variables), never the template text. Changing any of them, or a mutable tag such as
`:latest` pointing at a new image after its re-pull, makes the next run start a fresh pod and removes the
old one.

**Health.** A pod is returned to the pool only if all its containers are still running and no step exec
was interrupted by a cancellation or a timeout. A `docker exec` that is killed from the client side
leaves its process running inside the container, so a run **cancelled or timed out while a step is
executing** (an exec cut off by its context) discards its pod. A cancelled run whose steps had already
finished executing, and a run whose step simply exited non-zero, are still pooled. When the next run asks for the pod, the agent
checks again that every container is running; a pod whose sidecar has exited is removed and replaced.

**Sidecar logs.** The sidecar log shown in a run starts after the newest line a sidecar had already
written when the run took the pod. The boundary is the container runtime's own timestamp of that line
(`logs --timestamps`), not the agent's clock, because a VM-backed runtime (Docker Desktop, podman
machine) or a remote daemon can disagree with the agent's clock by seconds or more: a boundary taken from
the agent's clock would either replay the previous run's output into this run's log or drop this run's
first lines. Output a sidecar printed while the pod sat idle belongs to neither run and is not shown.

**Limits and lifecycle.**

| Flag | Config key | Env | Default |
|---|---|---|---|
| `--pool-idle-timeout` | `poolIdleTimeout` | `UNIFIED_AGENT_POOL_IDLE_TIMEOUT` | `30m`; `0` never evicts by age |
| `--pool-max-idle` | `poolMaxIdle` | `UNIFIED_AGENT_POOL_MAX_IDLE` | `4`; `0` disables pooling |

- The agent keeps at most `poolMaxIdle` idle pods; when a release would exceed it, the pod that has been
  idle the longest is removed. An idle pod is removed after `poolIdleTimeout`.
- Idle pods are checked for expiry every quarter of `poolIdleTimeout`, but no more often than every 30
  seconds and no less often than every minute, so a pod is removed up to about 25% (or up to 30
  seconds, for a short timeout) after `poolIdleTimeout`.
- `poolIdleTimeout` defaults to `30m` here, while the Kubernetes agent's `poolIdleTimeout` is unset by
  default (idle Pods are never evicted). Set it explicitly if you want the same behaviour on both.
- Pooled pods exist only in the agent's memory and are not restored after a restart: the
  [startup sweep](#crash-orphaned-claim-containers) removes them, and a graceful shutdown removes the
  idle pooled pods itself once its runs have finished (within 30 seconds; the agent logs a warning if it
  runs out of time, and the next start's sweep removes the rest).
- The workspace garbage collector (`workspaceRetentionDays`) skips a workspace directory whose pod is in
  the pool.
- A pooled pod holds its sidecars' memory and ports-in-use (inside its own network namespace) for as long
  as it is idle; size `poolMaxIdle` for that.

**When a claim is not pooled.** `reuse: true` is honoured only for isolated jobs on a docker, podman or
nerdctl runtime. `wslc` runs through the same docker-compatible CLI code path, so it is pooled the same
way, but it is not among the runtimes this was verified on; if its CLI lacks `logs --timestamps --tail`
or prints diagnostics on the log stream that the agent does not recognise (it fails closed rather than guess),
every reuse attempt falls back to a fresh pod (see the next paragraph's log line). Otherwise the run behaves as if `reuse` were unset, the pod is removed when the run ends,
and the agent logs one Info line, `podTemplate.reuse: claim pod not pooled`, with a `reason`:

- a `detached` run (its workspace is per run, so there is nothing to share);
- a container runtime without container inspection (Apple `container`);
- `poolMaxIdle` is `0`.

A negative `poolIdleTimeout` or `poolMaxIdle` (flag, env or config file) is refused at startup; use `0`.

`reuse` together with `spec.volumes` fails the run, as on Kubernetes: `spec.volumes cannot be combined
with podTemplate.reuse: a reused pod keeps the volumes it was created with, which contradicts a volume's
lifecycle`.

---

## Bounding a run's cleanup phase (`finallyTimeout`)

A job's [`spec.finally`](../user-guide/writing-jobs/approval-and-finally.md#finally-block-finally)
block, and the `post:`/`cache:` hook drains that follow it, deliberately keep
running after the run is cancelled — that is what they are for. Ignoring the
cancellation also means they cannot inherit the job-level `spec.timeoutMinutes`
deadline, so the agent applies its own ceiling instead:

| Setting | Default | Where |
|---|---|---|
| `--finally-timeout` / `UNIFIED_AGENT_FINALLY_TIMEOUT` / `finallyTimeout` | `10m` | standard agent |
| `finallyTimeout` / `UNIFIED_K8S_FINALLY_TIMEOUT` | `10m` | Kubernetes agent |

Both agents execute the cleanup phases through the same orchestration loop, so
the *semantics* are identical on either backend. The **arithmetic is not**: the
Kubernetes agent carries one more window than the standard agent, because it
releases its claim Pod after that shared loop has returned. See the number to
plan for below — it differs by backend, and the Kubernetes one is the larger.

The budget applies **per phase**, not as one shared total across the run —
because the phases are separated by the main DAG, which may legitimately run
for hours, so a single window opened before it would already have expired by
the time cleanup began.

### The number to plan for

**Size against five × `finallyTimeout` — 50 minutes at the default**, not 10.
That is the Kubernetes agent's number, and it is the one to use for a
`terminationGracePeriodSeconds`, a drain window, a node-drain timeout, or an
alerting threshold. The standard agent's is one window smaller (40m at the
default); sizing it to the larger number is always safe, sizing to the smaller
is not.

The windows, in the order a run enters them:

1. the `post:`/`cache:` hook drain that follows the main `steps` DAG
2. the `finally` pipeline
3. the `post:`/`cache:` hook drain that follows `finally`
4. scope/claim-pod teardown
5. **Kubernetes agent only** — the claim Pod's own deletion, or its return to
   the idle pool. It carries the same `finallyTimeout`, but it runs from the
   k8s agent's claim loop *after* the shared orchestration loop has returned,
   so it cannot share window 4. The standard agent has no equivalent: it tears
   its claim pod down inside window 4.

**Why the Kubernetes number is the one this page leads with.**
`terminationGracePeriodSeconds` is a Kubernetes-only field, so the reader most
likely to act on it is on the agent with five windows. Sizing it to 40m, then
hitting a wedge in window 5, means the kubelet SIGKILLs the agent ten minutes
before the documented ceiling — leaking the very claim Pod that window exists
to clean up. When in doubt, use 50m.

That is the ceiling, not the expectation: reaching it means four or five
separate phases each wedged, and any one of them reaching its own ceiling is
already an incident. A run that hits nothing spends milliseconds here.

The only post-DAG phase **without** a ceiling is the final report to the
controller (`FinishRun`/`SetRunOutputs`), which retries until it lands. That is
deliberate: it runs no job code, it stops immediately on any 4xx (a run the
controller has already reaped or deleted), and if the agent gave up on a
persistent 5xx the run would stay `Running` at the controller forever — the
stuck-run reaper keys on **agent** liveness, and an agent that gave up is still
heartbeating. During a full controller outage no reaper runs, and a restarted
controller does not judge agent liveness until it has been up for the
staleness window (90 s), so an agent that is merely cut off is not reaped
for the outage itself; the reaper takes over only from an agent that stays
silent past that window once a controller is back.

### What you see when a phase is truncated

The run's own **System** stream (not just the agent's log) gains a line naming
the phase and the budget:

```
unified-cd: the finally: phase did not finish: it hit the 10m cleanup budget (finallyTimeout) and was stopped. Work still in flight was interrupted and anything not yet started was skipped.
```

The run's status depends on which phase it was:

| Phase truncated | Run status | Why |
|---|---|---|
| the `finally` pipeline | **`Failed`** | It is author-written pipeline work, and a `finally` step's failure already fails the run. This holds even when every step in the block is `continueOnError: true` — that flag scopes a step's failure; whether the phase finished is not a step's fact to suppress. |
| either hook drain | unchanged | A `post:`/`cache:` hook has never changed the run's status, whatever it fails on. Making "failed because the budget expired" fatal while "failed because the object store was down" stayed benign would be an incoherent rule. |
| scope/claim-pod teardown | unchanged | It runs after the run is already terminal. A leaked container is an agent-host problem, so it is logged on the agent (`scope/pod teardown truncated by its finallyTimeout budget`), not on the run. |

The second row is the one to watch: a truncated drain means a `cache:` save
that did **not** complete, on a run reported `Succeeded`. The System line is
the only thing that says so — alert on it if cache correctness matters to you.

### Setting it

A non-positive value falls back to the 10m default: "unbounded" is deliberately
not expressible, because an unbounded cleanup phase pins the run and the
agent's concurrency slot with nothing able to break it — the stuck-run reaper
keys on **agent** liveness, and the agent keeps heartbeating throughout.

An **unparseable** value is a startup error, not a fallback: `finallyTimeout:
"10 minutes"` in either agent's config file, or `--finally-timeout=10minutes`
on the standard agent, makes the agent exit non-zero at boot. The single
exception is `UNIFIED_AGENT_FINALLY_TIMEOUT`, which is ignored when it does not
parse (matching every other env override on the standard agent) and leaves the
default in place.

Raise it for a fleet whose teardown genuinely takes longer (large cache saves,
a slow rollback). Prefer per-step `timeoutMinutes:` inside `finally` for
anything that can hang individually — the fleet-wide budget is the backstop,
not the primary control.

---

## Workspace lifecycle

A job's workspace is **ephemeral**: it is empty when a run starts and is removed when the run ends,
for `native: true` and isolated jobs alike, and the Kubernetes agent behaves the same way (a Pod's
workspace is an `emptyDir`, and a reused Pod's is emptied before every run). The only thing that
survives from one run to the next is a [named volume](#named-volumes) a job mounts. Disk is guarded
at claim time: when the workspace filesystem has less free space than `minFreeDisk` (default `1%`) the
agent stops claiming altogether, and a named volume below it only keeps back the runs that mount it
(they stay `Queued`); see [Operations: Workspace and Claim-Container
Hygiene](operations.md#workspace-and-claim-container-hygiene). See
[Volumes](../user-guide/writing-jobs/volumes.md) for the job-author view and the [migration
guide](migrations/2026-10-20-named-volumes.md) if you are coming from an earlier release, where a
host agent kept `working<N>/<job>` between runs.

Each concurrency slot owns one slot directory:
`<workspace-dir>/working<N>`. When no override is supplied, `workspace-dir`
is the agent's startup working directory; override it with `--workspace-dir`,
`UNIFIED_AGENT_WORKSPACE_DIR`, or the `workspaceDir` config key.
Never run two agent processes on one machine with the same `workspace-dir`: they would share
`working<N>/<job>`, and each run wipes that directory when it starts and when it ends, so one
agent's cleanup deletes the directory the other agent's step is running in (the step fails with
`fork/exec /usr/bin/bash: no such file or directory`). Because the default is the startup working
directory, give every additional agent on a host its own `--workspace-dir`.
Within that slot directory, **every job gets its own
subdirectory**, named after a sanitized form of the job's `metadata.name`:
`working<N>/<sanitized-job-name>`. `run:` steps execute with this per-job
directory as their working directory (bind-mounted at `/workspace` — or
`podTemplate.workspace.mountPath` — into every claim-pod container for an
isolated job), and relative artifact/cache paths resolve against it.

The default also places `.ucd-tools` and, for detached runs, `detached`
directly beneath the startup directory; cleanup never removes that base
directory or unrelated direct children.

`N` ranges from `0` to `--max-concurrent - 1`; each slot's claim loop uses
`working<N>/<job>`, so concurrent slots never share a directory, and two
different jobs sharing a slot over time never mix files either. A directory
is a *place to work*, not a place to keep things: which slot a run lands in
says nothing about what it will find there.

**The agent cleans the workspace on both sides of every run.**

- **Before the run** it removes the directory and recreates it empty. This is the guarantee: a run
  starts empty even if the agent died mid-run last time. If the directory cannot be emptied the
  **run fails** (`prepare workspace failed: clean workspace ...`) instead of starting on another
  run's files; earlier releases warned and proceeded.
- **After the run** it sweeps the directory again, so a run's output does not hold disk until that
  job's next run. This half is best-effort: a failure is a warning in the agent log
  (`workspace sweep after the run failed; the next run cleans it before starting`) and changes
  nothing about the run, because the before-run clean is the guarantee.

Because of that, a job that writes credentials or other secrets to disk no longer exposes them to
the next run of the same job: the next run starts on an empty directory. A **volume** is the
exception, and does persist whatever is written to it; treat a volume's contents as long-lived.

Two knobs concern cleaning, and neither is needed for an ordinary workspace:

- **Agent-level `--clean-workspace` (and the `cleanWorkspace:` config key) does nothing.** Every
  ordinary workspace is already cleaned unconditionally, and the flag never wipes a volume. It is
  kept only so existing agent configs and unit files still start; remove it when convenient.
- **Job-level `spec.cleanWorkspace: true` / `podTemplate.cleanWorkspace: true`** wipe a *volume*
  that serves as the job's workspace (a volume mounted at `"."`). They are the only deliberate way
  unified-cd empties a volume. They change nothing for a job with no volume at the workspace root.
  The two spellings are ORed; `spec.cleanWorkspace` exists because a `native: true` job cannot set
  `podTemplate`. See [Wiping a volume](../user-guide/writing-jobs/volumes.md#wiping-a-volume-cleanworkspace).

**Mode marker.** Ordinary workspaces no longer carry a `.ucd-mode` marker file, and a job that flips
between `native` and isolated simply gets a fresh directory like any other run. A workspace that
*is* a volume keeps its marker **outside** the volume, in `<workspace-dir>/.ucd-volume-modes/<volume>`,
so nothing the agent writes appears in the volume's contents. A flip on such a volume **fails the
run** rather than resetting the directory, because a reset would delete the volume.

**Workspace permissions (isolated jobs).** An isolated job's ordinary workspace is the host
equivalent of a Kubernetes `emptyDir`: the agent creates `working<N>/<job>` with mode `0777`
(an explicit `chmod`, so the agent's umask does not narrow it), so a container running as any UID
(`securityContext.runAsUser`) can write to it. This applies to **every** isolated job, with or
without a `securityContext`. A `native: true` job's workspace stays `0755`, and a workspace that is a
[volume](#named-volumes) is never re-moded. The directory is private to one run, but its *parent* is
not, so the agent creates the slot directory above it, `working<N>`, with mode **`0700`** (and
tightens one an older agent left `0755` when it starts): other local users cannot traverse to the
`0777` job directory. The claim pod's containers do not need that access, because the runtime
bind-mounts the job directory itself. Also keep `wsBase` (the workspace directory) at `0750` or
stricter. On Windows hosts the `chmod` is best-effort (a failure is logged as a warning).

**`emptyDir` volumes (isolated jobs).** A `podTemplate` (inline, or a [PodTemplate](../user-guide/resources/pod-template.md))
may declare pod-level `emptyDir` volumes and mount them with `volumeMounts`. The standard agent
creates one directory per volume, mode `0777` like the workspace, under a per-claim directory
`<workspace-dir>/.ucd-emptydir-<random>` (mode `0700`, outside `working<N>` so the workspace
garbage collector never walks it). It bind-mounts each into every container that mounts it, and
removes the whole directory with the claim pod. If the agent cannot resolve its workspace base
directory, the claim fails (`workspace base directory could not be resolved`) instead of placing the
directory under a path the garbage collector walks. With `reuse: true` the directories live as long as
the pooled pod, as an `emptyDir` lives as long as a reused Kubernetes Pod. A directory an agent
crash left behind is removed at the next start once it is an hour old. That sweep has no liveness
check across agents: when several agents share one `workspace-dir`, an agent that restarts also removes
an `emptyDir` directory of another agent's pod that is older than an hour (a run longer than an hour, or
a pooled pod idle that long). Give every agent its own `workspace-dir` if runs or pooled pods can
outlive an hour. `emptyDir.sizeLimit` and
`medium: Memory` are not honoured on the host, so a pod that sets either is routed to a Kubernetes
agent. A mount of an undeclared volume, or one that sets anything beyond `name`, `mountPath` and
`readOnly`, is Kubernetes-only too.

Files the agent itself writes into the workspace for the job (an artifact download, a cache
restore) are owned like the files the Kubernetes artifact sidecar writes: by the *pod-level*
`runAsUser`/`runAsGroup`, or by `0:0` when only a container sets `runAsUser`. Only the entries the
download or restore wrote (and directories it newly created) are re-owned; files and directories
that were already at the destination keep their owner, as on Kubernetes. When the pod sets no
identity field the agent keeps writing as itself. When the agent cannot read a file because a job
container created it as another UID, an artifact upload or cache save retries once from a root copy
taken out of the claim pod. The copy is staged in a private directory under `wsBase`
(`.ucd-root-copy-<random>`, not the OS temp directory, so it needs room on the workspace disk) and
removed afterwards; a directory an agent crash left behind is removed at the next start once it is
an hour old. The copy is taken entry by entry and never includes a volume mounted below the path
being read; if the agent cannot list a directory that holds a volume, the retry is refused and the
original permission error is reported. A failed first attempt leaves no partial artifact or cache
object behind. The copy can include files the pod-level user could not read on Kubernetes, so on
the host those uploads are slightly more permissive than on Kubernetes.

When a pod sets `fsGroup`, the agent applies it before the first container starts and writes the
helper output to the run log (step `-1`): one line per root, `fsgroup <dir>: <n> entries[, <f>
failed], <duration>` or `... skipped (root already matches)`. Each volume is its own root with its
own `OnRootMismatch` decision, and the walk of one root never enters a volume mounted below it
(for example a volume with a relative `mountPath`, which sits under the workspace). Only the first
20 failed entries are listed, followed by a count of the rest; failures do not fail the claim, as
in Kubernetes.

**Root-owned files (Linux, rootful docker).** Containers created by rootful
docker write as root inside the bind-mounted workspace, and a job that sets
`runAsUser` writes as that UID; the agent process (usually non-root) can then
fail to clean or overwrite those files (`EPERM`). When a plain removal fails
this way, the agent falls back to a throwaway root (`0:0`) cleanup container
(a container of the pinned image `docker.io/library/busybox:1.36@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662` with the directory mounted; an air-gapped host must have it pulled or loaded beforehand) before recreating the
directory. The opt-in [workspace GC](operations.md#workspace-and-claim-container-hygiene)
uses the same fallback. If it also fails, **the run fails** (the GC logs the
directory and keeps it for the next sweep). **Recommended: run rootless podman.** With rootless
podman, the container's root maps to the agent's own user, so files a *root* container wrote are
the agent's own and the root fallback is not needed for them — it is the first-choice deployment
for Linux hosts running isolated jobs. It does not remove every ownership problem: a job that
sets `securityContext.runAsUser` / `fsGroup` runs as a non-root UID inside the container, and under
rootless podman that UID maps to a *subordinate* UID on the host, which the agent cannot remove
either. Those files are cleaned by the same root fallback, and a `fsGroup` makes new files
group-owned so the job itself can reuse them (see [Running as a non-root
user](../user-guide/writing-jobs/isolation-and-containers.md#running-as-a-non-root-user)). The same
applies to a volume wiped with `cleanWorkspace`, and a volume's contents are owned by root (or by a
subordinate UID) when a rootful runtime or a non-root job wrote them, which an operator reclaiming
the directory by hand will need root for.

**Disk usage.** Ordinary workspaces no longer accumulate: each is removed after its run. What can
be left behind is a directory from a run whose agent crashed before the sweep; the opt-in
[`workspaceRetentionDays`](operations.md#workspace-and-claim-container-hygiene) GC reclaims those.
The thing to monitor now is each [named volume](#named-volumes)'s directory, which grows without
bound and is never swept.

**macOS/Windows file-sharing requirement.** For isolated jobs, `wsBase` (the
`--workspace-dir` root) must live under a path the container runtime's file
sharing exposes to containers — e.g. under `/Users` for Docker Desktop on
macOS, or an equivalent shared drive on Windows. A `wsBase` outside the
runtime's shared paths will fail to bind-mount into the claim pod. A volume's directory (under `wsBase`) is bind-mounted
into the claim pod as well, so the same rule applies to it.

Every `run:` step also receives `UNIFIED_AGENT_OS` (Go's `runtime.GOOS` on
the host for a `native: true` job, but `linux` for an isolated job or a
`uses:` scope regardless of host OS) in its environment, in addition to the
workspace directory as its cwd — see [UNIFIED_AGENT_OS environment
variable](#unified_agent_os-environment-variable) above.

---

## Named volumes

A **named volume** is persistent storage that an *agent* owns and a job mounts by name. It is the
only way data survives between runs, and the operator controls it: the job says only which volume
and where it appears, never how large it is or where it lives. The job-author view is in
[Volumes: Keeping Data Between Runs](../user-guide/writing-jobs/volumes.md); this section is the
operator's side for the **standard (host) agent**. For the Kubernetes agent see [Named volumes on
Kubernetes](kubernetes-integration.md#named-volumes).

Declare volumes on the controller with the [`AgentVolume`](../user-guide/resources/agent-volume.md)
resource (`spec.mode`, `spec.size`, optional `spec.agentSelector` to limit which agents get it). An
agent receives its set in each heartbeat answer and provisions every volume at
`<workspaceDir>/volumes/<name>`; there is no per-agent volume configuration, and a `volumes:` key in
the agent config file makes the agent refuse to start (see [the troubleshooting
entry](../troubleshooting/agents-and-enrollment.md#a-host-agent-fails-at-startup-with-agent-config-volumes-is-no-longer-supported)).
The agent keeps its last known set while the controller is unreachable. A volume's directory is
never deleted for going unused.

**How routing works.** The agent advertises the names of its ready volumes (the `volumes` field
of `GET /api/v1/agents`). A run that mounts volumes is routed only to an agent that declares at
least one candidate for *every* entry. A volume that is declared but busy does not block routing:
the run is claimed and waits for it, holding a concurrency slot (the controller's busy filter makes
this rare, not impossible). When several agents declare the same name they hold **independent
copies**; a run goes to any agent with a free one, and nothing prefers the agent that ran the job
last.

**Things to know.**

- **Removing an `AgentVolume` deletes nothing by default.** The agent stops advertising it and the
  directory stays on disk, unless the resource set `spec.reclaimPolicy: Delete` (then the directory
  is deleted once the volume has been out of the agent's set for 10 minutes and no run holds it).
- **Restart recovery.** A host agent treats every volume as free at startup (it lost the runs that
  held them; the controller's lost-claim reconcile handles those runs) and sweeps any volume links a
  crashed native run left behind, and the holder records of processes that are gone.
- **Native jobs reach a volume through a symlink** (a directory junction on Windows when a symlink
  is not permitted), created before the run and removed after it. An absolute mount path is
  therefore an agent-wide exclusive resource: two native runs cannot point the same host path at two
  volumes. See [Mount paths](../user-guide/writing-jobs/volumes.md#mount-paths).
- **`exclusive` holds within one agent process.** The agent keeps the table of who holds a volume
  in memory, so two agent *processes* on one volume directory do not see each other: one agent ID
  started twice with an overlapping restart, or two agents on one machine that share a
  `workspaceDir` (both default to `<workspaceDir>/volumes/<name>`). Give each agent its own
  `workspaceDir` and start each agent ID once. As a
  diagnostic only, an agent records each exclusive volume it holds in
  `<workspaceDir>/.ucd-volume-locks/<volume>/` (outside the volume, so its contents stay exactly
  what jobs put there) and warns in the run's log, and in the agent log, when it finds a record of
  another process that is still running:
  `volume "unity-main" is also held by another agent process`. The run proceeds; the warning
  decides nothing. It can only see agents that share a `workspaceDir`, and it cannot tell two
  agents whose volumes resolve to the same directory through different `workspaceDir`s (for example a symlink) apart.
  See [the troubleshooting entry](../troubleshooting/steps-and-execution.md#a-run-warns-that-a-volume-is-also-held-by-another-agent-process).
- **Draining.** A run still waiting for a volume when the agent starts draining is failed with
  `run abandoned: the agent is draining and the run was still waiting for its volumes`; a drain does
  not wait out a holder that may run for tens of minutes.
- **Hygiene is yours.** Nothing sweeps a volume. See [Operations: Named-Volume
  Hygiene](operations.md#named-volume-hygiene).

---

## Registration and liveness

On startup, an agent registers with the controller (`POST
/api/v1/agents/register`), sending its ID, hostname, OS, labels, version, and
exposed environment variables. **Registration replaces the stored label set
wholesale** — if a label from a prior registration is absent from the new
`--labels`/`UNIFIED_AGENT_LABELS`/config value, it is dropped. This means
removing a label and restarting the agent actually takes effect, rather than
labels only ever accumulating.

### Agent version

The `version` an agent registers with is the build version stamped into its
binary at compile time (`-ldflags -X .../internal/agent.Version`). It is
stamped by the release binaries (`.goreleaser.yaml`), by `make build`, and by
the `unified-cd-agent` and `unified-cd-k8s-agent` images (from the `VERSION`
build arg that the release workflow feeds from the git tag). Any other build
— including a bare `go build` — reports `dev`.

Read it in `GET /api/v1/agents` (the `version` field, also shown on the
Agents page of the web UI), or straight from a binary or image with
`unified-cd-agent --version` / `docker run <agent-image> --version`. The
controller reports its own version in its first log line and as the
`unifiedcd_build_info{version}` metric — see
[Operations: Upgrades](operations.md#upgrades).

**Nothing compares these versions.** The version is reported for humans, so
an operator can see which part of a fleet is mid-upgrade; it is not a
compatibility check, and a controller will never refuse an agent for being
old. Compatibility is decided by capabilities (above), which is why an agent
reporting no capabilities is treated as a legacy host agent (`native` and
`container`) rather than rejected.

When an agent claims a run (`POST /api/v1/agents/{id}/claim`), the
controller also upserts the agent row, but via a separate, non-destructive
path: it only overwrites hostname/OS/version/env when the claim supplies a
non-empty value, and it **merges** (rather than replaces) labels. This lets
a claim refresh `last_seen_at` and pick up newly-observed labels without
clobbering richer data recorded at full registration time (e.g. the
register-only `hostname:<h>` label — see [Automatic hostname
label](#automatic-hostname-label)). The claim also carries the agent's
capability set and declared volumes, and writes each only when non-empty, so
a record that was re-created without them is repaired on the next poll while
a claim can never blank what registration recorded.

The declared **volumes** follow a fifth rule of their own. Registration
replaces the recorded list wholesale, so dropping a volume from the config
and restarting the agent stops it being advertised. A claim writes the list
**when it supplies one** and leaves the recorded list alone when it does not:
an empty list on a claim means "not supplied", never "none", so a claim can
never wipe what registration recorded. The exception is a claim (or
registration) that sets `volumesKnown: true`, which an agent sends once it has
received its controller-declared set: from then on an empty list means "none"
and replaces the stored one.

Routing, however, never uses a list the claim did not supply. A claim that is
not authoritative (`volumesKnown` false) and lists no volumes is matched as
an agent that offers **no** volumes; the recorded list is kept for display
only. So a new agent before its first applied heartbeat (a few seconds after
start) gets no volume runs, and an older agent that drops its last config
volume stops receiving volume runs, even though `GET /api/v1/agents` may still
show the old list until the agent claims or registers with
`volumesKnown: true`. The reason the claim carries the list
at all is that it can recreate an agent row the database lost (for example
after a reset under a running agent), and a recreated row that forgot the
volumes would stop routing volume jobs to an agent that still declares them.

Independent of claim activity, the agent runs a background heartbeat loop
that calls `POST /api/v1/agents/{id}/heartbeat` every 15s
(`agent.DefaultHeartbeatInterval`), refreshing `last_seen_at`. The controller
answers every authenticated heartbeat with `200` and a JSON body
(`{"volumes": [...], "revision": "<sha256>"}`): the [`AgentVolume`](../user-guide/resources/agent-volume.md)
set this agent should offer, computed from the labels its credential
authorizes (never from the request body) and sorted by name. `volumes` is
always an array, empty when none applies, and `revision` changes whenever the
set changes. If the controller cannot read the volume definitions it answers
`503` with no body, and the agent keeps the set it last received. The agent
reports the state of each of those volumes in the heartbeat's `volumeStatus`
field, which `GET /api/v1/agents` shows per agent; a beat that omits it clears
the stored status. This matters
because a busy agent (all concurrency slots occupied) stops polling for new
claims, and without a heartbeat it could be misidentified as dead. See
[High Availability: Orphaned-Run Recovery](high-availability.md#orphaned-run-recovery)
for how the controller uses `last_seen_at` staleness to reap stuck runs and
delete dead agent rows — that mechanism is documented there, not duplicated
here.

---

## Matrix wire format upgrade note

The release that added `matrix:`/`foreach:` step expansion (see
[Steps](../user-guide/writing-jobs/steps.md#matrix-and-foreach-steps))
changed the claim wire format: the previous per-claim `ForeachKey` /
`ForeachValue` string fields were replaced by a `MatrixValues map[string]string`
field (one entry per matrix dimension; a foreach-sugared step produces a
single-entry map).

**There is no backward-compatibility shim for this change.** An agent
(standard or k8s-agent) running the pre-matrix binary cannot correctly
expand `foreach:`/`matrix:` steps claimed under the new wire format —
**the controller and every agent (standard and k8s-agent alike) must be
upgraded together.** Do not roll out a matrix-capable controller while
older agent binaries are still claiming runs from it.
