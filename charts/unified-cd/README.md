# unified-cd Helm chart

Installs unified-cd on Kubernetes: the controller, the Kubernetes agent, an
optional job namespace, and (for trials) a bundled PostgreSQL and Garage.

The chart is published at `oci://ghcr.io/eirueimi/charts/unified-cd` (from the
next release on). From a checkout of this repository, use `charts/unified-cd`
instead of the OCI reference in every command below.

Requires Helm 3 and Kubernetes 1.25 or newer.

## Install

### Trial (zero configuration)

```bash
helm install unified-cd oci://ghcr.io/eirueimi/charts/unified-cd \
  --version <version> -n unified-cd --create-namespace

kubectl -n unified-cd port-forward svc/unified-cd-controller 8080:80
```

There is no default password. Exchange the one-time initial admin token for an
admin PAT (valid 30 days) and sign in with that PAT at http://localhost:8080
(see [Initial admin token](#initial-admin-token) below; `helm install` prints the commands):

```bash
export UNIFIED_SERVER=http://localhost:8080
export UNIFIED_INITIAL_ADMIN_TOKEN="$(kubectl -n unified-cd get secret unified-cd-initial-admin-token -o jsonpath='{.data.UNIFIED_INITIAL_ADMIN_TOKEN}' | base64 -d)"
unified-cli bootstrap
```

**The trial is not for production.** It runs a single PostgreSQL and a single
Garage on PersistentVolumeClaims with fixed development credentials. The chart
refuses to render an Ingress while these credentials are in use
(`ingress.enabled with the bundled trial credentials would expose the trial
database password; use the production values`). A Secret you create by hand with
development values cannot be detected, so do not expose one either.

**Licensing of the bundled stores.** The trial Garage image (`dxflrs/garage`) is
licensed under AGPL-3.0 and PostgreSQL under the PostgreSQL License. Both are
pulled by your cluster from their upstream registries; unified-cd does not
rebuild or redistribute them, and their licenses apply to you as the operator.
See [Licenses and Third-Party Notices](../../docs/reference/licenses.md).

### Production

Production needs your own PostgreSQL and S3-compatible object store, two
Secrets, and HTTPS in front of the controller.

1. Create the controller Secret. It holds the controller's environment and is
   projected whole into the container (`envFrom`):

   ```bash
   kubectl create namespace unified-cd

   kubectl create secret generic unified-cd-controller -n unified-cd \
     --from-literal=UNIFIED_DB_DSN='postgres://...' \
     --from-literal=UNIFIED_S3_ENDPOINT='...' \
     --from-literal=UNIFIED_S3_BUCKET='...' \
     --from-literal=UNIFIED_S3_KEY='...' \
     --from-literal=UNIFIED_S3_SECRET='...'
   ```

   Omitting the four `UNIFIED_S3_*` keys does not stop the controller, but log
   archival and artifacts are then off.

2. Create the key-encryption key (KEK) in its own Secret. It is deliberately
   not a key of the controller Secret: `envFrom` would put it into the process
   environment (`/proc/<pid>/environ`, crash dumps, child processes such as the
   git subprocess). The chart mounts it as a file instead.

   ```bash
   unified-cli keygen --out ./kek
   kubectl create secret generic unified-cd-controller-kek -n unified-cd \
     --from-file=kek=./kek
   ```

   Back `./kek` up somewhere durable, then delete the local file. If the
   Secret is lost, every secret the controller stored becomes permanently
   unreadable. Use a different Secret name with `controller.kek.secretName`.

3. Install, pointing at your Secret and an Ingress with TLS (or put another TLS
   terminator in front of the controller and set `agent.server` to its URL):

   ```bash
   helm install unified-cd oci://ghcr.io/eirueimi/charts/unified-cd \
     --version <version> -n unified-cd \
     --set bundledStores.enabled=false \
     --set controller.existingSecret=unified-cd-controller \
     --set ingress.enabled=true \
     --set ingress.className=nginx \
     --set 'ingress.hosts[0].host=cd.example.com' \
     --set 'ingress.hosts[0].paths[0].path=/' \
     --set 'ingress.hosts[0].paths[0].pathType=Prefix' \
     --set 'ingress.tls[0].secretName=cd-tls' \
     --set 'ingress.tls[0].hosts[0]=cd.example.com' \
     --set agent.server=https://cd.example.com
   ```

   With `bundledStores.enabled=false` the chart renders no Secret and runs no
   KEK Job. Missing Secrets surface as Pod start failures (the chart does not
   use `lookup`). `agent.server`, when set, must be an `https://` URL; with the
   default empty value the agent uses the in-cluster Service over plain HTTP.

   Behind an Ingress, also set `controller.trustedProxies` to the Ingress
   controller's Pod addresses or the load balancer range, as narrowly as possible
   (for example `--set 'controller.trustedProxies[0]=10.244.3.17/32'`). Do not
   use the cluster pod CIDR: it trusts every Pod, including job Pods running
   untrusted code, which could forge `X-Forwarded-For`; restrict who can reach the
   controller port with a NetworkPolicy. Without it the controller ignores `X-Forwarded-For` / `X-Real-IP` and treats
   every client as the Ingress controller, so the per-client rate limits on
   agent enrollment and token refresh count all clients together. See
   [Reverse proxy and request limits](../../docs/operator-manual/reverse-proxy.md).

   Set `controller.externalUrl` to the controller's public base URL (for example
   `--set controller.externalUrl=https://cd.example.com`); the chart renders it
   as the controller config key `externalUrl`. When it is empty and the Ingress
   is enabled, the chart derives it from the first `ingress.hosts` entry:
   `https://<host>` if an `ingress.tls` entry lists that host, otherwise
   `http://<host>`. With neither, the key is omitted.
   `controller.config.externalUrl` overrides both.

   The Ingress does not create certificates. For cert-manager, add its
   annotation through `ingress.annotations`.

### Initial admin token

There is no static admin token. For a non-SSO install the chart runs a
create-once Job (`unified-cd-initial-token-init`, a sibling of the KEK Job, with
its own ServiceAccount and Role; it follows `controller.kek.job.helmHook`) that
generates a one-time token (`uci_` plus 40 hex characters) inside the cluster
into the Secret `unified-cd-initial-admin-token`, key
`UNIFIED_INITIAL_ADMIN_TOKEN`. The value never appears in a rendered manifest or
in Helm release metadata. It is created once and never replaced by a reinstall or
`helm upgrade`. While the chart generates it, the controller Pod waits for the
Secret (the reference is required), so a Pod that starts early shows
`CreateContainerConfigError` until the Job has run.

After the install, exchange the token once for an admin PAT (it works once, the PAT
lasts 30 days):

```bash
kubectl -n unified-cd port-forward svc/unified-cd-controller 8080:80 &
export UNIFIED_SERVER=http://localhost:8080
export UNIFIED_INITIAL_ADMIN_TOKEN="$(kubectl -n unified-cd get secret unified-cd-initial-admin-token -o jsonpath='{.data.UNIFIED_INITIAL_ADMIN_TOKEN}' | base64 -d)"
unified-cli bootstrap     # prints the admin PAT
```

Then create service accounts for automation with `controller.serviceAccounts` and
issue their PATs (`unified-cli token create <name> --account <service-account>`);
see [Authorization](../../docs/operator-manual/authorization.md#service-accounts).
If you lose the admin PAT, mint a short-lived one with
`kubectl -n unified-cd exec deploy/unified-cd-controller -- /controller admin recover -f /etc/unified-cd/controller-config.yaml`.

To supply the value yourself, or when you only use SSO, set
`controller.initialAdminToken.generate=false`. The Deployment then reads the same
Secret name and key as an optional reference, so create
`unified-cd-initial-admin-token` yourself before the first start if you want a
non-SSO admin (`kubectl create secret generic unified-cd-initial-admin-token --from-literal=UNIFIED_INITIAL_ADMIN_TOKEN="uci_$(openssl rand -hex 20)"`).
With SSO configured no initial token is needed: the first admin comes from
`oidc.userMap` / `roleMap`. The chart still generates a token by default, and the
secret it creates (or one you provide with `UNIFIED_INITIAL_ADMIN_TOKEN`) is honoured
even under SSO, so under SSO either set `controller.initialAdminToken.generate=false`,
or exchange the token once and then set `controller.serviceAccounts.admin.enabled=false`.
While the built-in `admin` account is disabled, `unified-cli bootstrap` answers 409
(`the built-in admin account is disabled; enable it or use the recovery command`) and
does not consume the token. Use a different Secret name with
`controller.initialAdminToken.secretName`.

Upgrading from a release that used `UNIFIED_TOKEN`: see
[Migrating: internal accounts](../../docs/operator-manual/migrations/2026-11-27-internal-accounts.md)
(stop every controller replica first, and remove `UNIFIED_TOKEN` from the controller Secret).

### Agent only

For a controller running elsewhere (for example Docker Compose on a host),
install only the agent and the job namespace:

```bash
helm install unified-cd-agent oci://ghcr.io/eirueimi/charts/unified-cd \
  --version <version> -n unified-cd --create-namespace \
  --set controller.enabled=false \
  --set bundledStores.enabled=false \
  --set agent.server=https://controller.example.com
```

Configure the external controller first. It needs a `kubernetesClusters` entry
with a `kubeconfig` for this cluster (not the `in-cluster` entry, which only
works for a controller running inside a cluster), an enrollment policy for
namespace `unified-cd` and ServiceAccount `unified-cd-k8s-agent`, and a
`kubernetesStoreCredentialPolicies` entry for the job namespace, without which
every artifact and cache step fails with `401`. The identity in the kubeconfig
needs `tokenreviews` `create` cluster-wide and `pods` `get` in `unified-cd` and
in each job namespace. See "Controller side of an agent-only install" in
`docs/operator-manual/kubernetes-integration.md` for a complete snippet and the
RBAC. If that controller is itself installed by this chart, see "Remote clusters
for the controller" below for how to mount the kubeconfig.

### Remote clusters for the controller

`agentAuth.kubernetesClusters[].kubeconfig` is a file path inside the controller
container. To let a chart-installed controller reach another cluster (for example
to verify agents installed there with the agent-only mode above), put the
kubeconfig in a Secret and mount it with `controller.extraVolumes` and
`controller.extraVolumeMounts`:

```bash
kubectl -n unified-cd create secret generic edge-kubeconfig --from-file=kubeconfig=./edge.kubeconfig
```

```yaml
controller:
  extraVolumes:
    - name: edge-kubeconfig
      secret:
        secretName: edge-kubeconfig
        defaultMode: 256          # octal 0400
  extraVolumeMounts:
    - name: edge-kubeconfig
      mountPath: /etc/unified-cd/kubeconfigs/edge
      readOnly: true
  config:
    agentAuth:
      kubernetesClusters:
        - name: edge
          kubeconfig: /etc/unified-cd/kubeconfigs/edge/kubeconfig
      kubernetesEnrollmentPolicies:
        - name: unified-cd-k8s-agents
          cluster: edge
          namespaces: [unified-cd]
          serviceAccounts: [unified-cd-k8s-agent]
          allowedLabels: ["kind:kubernetes"]
          requiredLabels: ["kind:kubernetes"]
          enabled: true
      kubernetesStoreCredentialPolicies:
        - cluster: edge
          namespaces: [ci]
          serviceAccounts: [default]
```

Replacing `kubernetesClusters` drops the default `in-cluster` entry, so the
chart's computed policies follow the first entry without a `kubeconfig`. With no
such entry the render fails unless you also supply both policy lists, as above.
An entry named `in-cluster` must not have a `kubeconfig`. The remote cluster's
RBAC for the kubeconfig's identity is yours to create (`tokenreviews` `create`
and `pods` `get`; see the operator manual). Editing the Secret does not restart
the controller, because only `controller.config` changes roll the Pods: restart
it yourself after rotating the kubeconfig. `controller.extraEnv` and
`controller.extraEnvFrom` add environment variables and sources (for example a
proxy setting) next to the chart's own. The KEK Job and the agent Deployment
take no extra volumes: the Job only runs `kubectl` in the release namespace, and
the agent reaches its own cluster with its ServiceAccount.

## Behavior to know

- **One controller release per cluster.** Resource names are fixed
  (`unified-cd-controller`, `unified-cd-k8s-agent`, `postgres`, `garage`, ...),
  not prefixed with the release name, and the ClusterRole and ClusterRoleBinding
  `unified-cd-controller-kubernetes-enrollment` are cluster-scoped, so a second
  controller release collides with the first even in another namespace. The
  default job namespace `ci` is cluster-wide as well: a second release (for
  example an agent-only one) needs a different `jobNamespace.name`.
- **A failed KEK hook leaves its objects behind.** If the `unified-cd-kek-init`
  hook fails, its Job, ServiceAccount, Role and RoleBinding stay in the namespace
  (the `before-hook-creation` policy only replaces them on the next install or
  upgrade) and `helm uninstall` does not remove them. Delete them with
  `kubectl -n <ns> delete job,serviceaccount,role,rolebinding unified-cd-kek-init`.
- **Configuration merges.** `controller.config` and `agent.config` are
  deep-merged over the chart-computed defaults. Maps merge key by key and your
  value always wins, including `false`, `0` and `""`. A list you supply
  replaces the computed list entirely (for example
  `agentAuth.kubernetesEnrollmentPolicies`, or the agent `labels`).
- **Agent name and durable runs.** The chart sets `agentName:
  unified-cd-k8s-agent` in the computed agent config, which puts every replica
  in one takeover group so a run survives the loss of the agent that runs it.
  Set `agent.config.agentName` to use another name, or
  `agent.config.durableRuns: false` to turn durable runs off. Keep the name
  stable: it also prefixes the PVCs of named volumes.
- **The artifact sidecar needs no Secret.** It asks the controller for presigned
  object URLs with a projected ServiceAccount token, so neither the chart nor
  `agent.config` sets any sidecar credentials. `sidecarS3SecretName` and
  `sidecarS3SecretMode` were removed: the agent refuses to start with either, so
  delete them from `agent.config` when upgrading. Job Pods must be able to reach
  the object store endpoint the controller advertises. The controller's
  `kubernetesStoreCredentialPolicies` is rendered with the controller, whether or not
  `bundledStores.enabled`. It allows the job namespace and the ServiceAccounts
  `default`, every `agent.config.podTemplatePolicy.allowServiceAccounts`
  entry and every `agent.config.jobPodPolicy.allowServiceAccounts` entry
  (sorted, de-duplicated). Named pod templates are `kind: PodTemplate`
  resources declared on the controller, so a ServiceAccount a template uses
  must be listed in `podTemplatePolicy.allowServiceAccounts`. A ServiceAccount
  listed there can be used by every job author (any job may name any
  PodTemplate), so list only ServiceAccounts every job author may use. Setting
  `agent.config.podTemplates` fails the render; see
  `docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md`. A
  `kubernetesStoreCredentialPolicies` list you set in
  `controller.config` **replaces** that one entirely: include `default` and
  every other ServiceAccount and namespace you need. A job Pod is allowed when
  any entry for its cluster lists its namespace and ServiceAccount.
- **Moving the job namespace.** Set `jobNamespace.name`. Setting
  `agent.config.namespace` to a different value fails the render, because the
  job Role, the Namespace and the controller's policies follow
  `jobNamespace.name`.
- **Replacing `agentAuth.kubernetesClusters`.** The chart's own enrollment and
  store-credential policies name the first cluster without a `kubeconfig`. If
  your list has none, the render fails unless you also supply both policy lists
  in `controller.config`.
- **The controller can read job Pods.** It verifies a job Pod's token by reading
  the Pod in the Pod's own namespace, so the chart renders a Role and RoleBinding
  `unified-cd-controller-job-pods` (`pods` `get` only) in the namespace of every
  `kubernetesStoreCredentialPolicies` entry whose `cluster` is the controller's
  own, meaning a `kubernetesClusters` entry without a `kubeconfig` (`in-cluster`
  by default; `jobNamespace.name` is the default namespace, and the release
  namespace is already covered by `unified-cd-controller-kubernetes-enrollment`).
  Every such namespace must exist before the install, or Helm fails; the chart
  creates only `jobNamespace.name`, and only while `jobNamespace.create` is
  `true`. A policy for a cluster with a `kubeconfig` gets no RBAC from the chart: grant `pods get` to the
  controller's identity in that cluster yourself. Without it the sidecar's
  presign calls fail with `503 kubernetes identity unavailable`.
- **Config changes restart Pods.** The Deployments carry `checksum/config`
  annotations, so editing `controller.config` or `agent.config` rolls the Pods.
- **KEK Job.** With the bundled stores (or `controller.kek.generate=true`) a
  Job generates the KEK once. It is a `pre-install,pre-upgrade` Helm hook, so
  `helm install --wait` works, and it uses `kubectl create`, which never
  replaces an existing Secret: reinstalling and `helm upgrade` keep the key.
  Set `controller.kek.job.helmHook=false` to render it as a plain resource.
- **The KEK survives `helm uninstall`.** The Secret is created by the Job, not
  by Helm, so Helm does not own or delete it. This keeps stored secrets
  readable across a reinstall. To remove it deliberately:

  ```bash
  kubectl -n <ns> delete secret unified-cd-controller-kek
  ```

  After that, secrets encrypted with the old key cannot be read again.
- **The job namespace is kept on uninstall.** It is annotated
  `helm.sh/resource-policy: keep`, so uninstalling never deletes running job
  Pods or their volumes. It is rendered whenever `jobNamespace.create` is
  `true`, even with `agent.enabled=false`, because the controller's
  `kubernetesStoreCredentialPolicies` (the policy that lets job Pods ask for
  presigned object URLs) references it. The release namespace is never
  created by the chart: use `--create-namespace`.
- **Trial data goes with the release.** The bundled stores' PersistentVolumeClaims
  (`postgres-data`, `garage-data`) are Helm-owned and are deleted by
  `helm uninstall`, together with the data. Only the KEK Secret and the job
  namespace are kept.

## Values

| Key | Default | Description |
| --- | --- | --- |
| `controller.enabled` | `true` | Install the controller Deployment, Service and RBAC. |
| `controller.image.repository` | `ghcr.io/eirueimi/unified-cd-controller` | Controller image. |
| `controller.image.tag` | `""` | Image tag; empty uses the chart `appVersion`. |
| `controller.image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `controller.replicas` | `1` | Controller replicas (stateless; leader election via PostgreSQL). |
| `controller.existingSecret` | `""` | Secret with the controller environment. Empty with `bundledStores.enabled` renders the trial Secret; otherwise this name (default `unified-cd-controller`) is referenced, never created. |
| `controller.kek.secretName` | `unified-cd-controller-kek` | Secret holding the KEK, mounted as a file. |
| `controller.kek.generate` | `null` | Run the KEK Job. `null` follows `bundledStores.enabled`; `true` or `false` overrides. |
| `controller.kek.job.helmHook` | `true` | Run the KEK Job as a `pre-install,pre-upgrade` hook. |
| `controller.kek.job.image` | `alpine/k8s:1.31.2` | Image providing `kubectl` for the KEK Job. |
| `controller.initialAdminToken.secretName` | `unified-cd-initial-admin-token` | Secret holding the one-time initial admin token (key `UNIFIED_INITIAL_ADMIN_TOKEN`). |
| `controller.initialAdminToken.generate` | `true` | Run the create-once Job that generates that Secret. `false` to supply it yourself or to run SSO only. |
| `controller.serviceAccounts` | `{}` | Service accounts, rendered into the controller config as `serviceAccounts` (the built-in `admin` accepts only `enabled`). |
| `controller.tokens` | `{}` | PAT lifetimes, rendered as `tokens` (`defaultLifetime`, `maxLifetime`). Empty uses the controller defaults (2160h and 8760h). |
| `controller.ui` | `{}` | Web UI settings, rendered as `ui` (for example `allowTokenEntry: true`). |
| `controller.config` | `{}` | Deep-merged over the computed controller config (see above). |
| `controller.service.type` | `ClusterIP` | Controller Service type. HTTP only; terminate TLS at an Ingress. |
| `controller.service.port` | `80` | Controller Service port. |
| `controller.resources` | requests 100m / 256Mi, memory limit 512Mi | Controller container resources. |
| `controller.nodeSelector` | `{}` | Controller Pod node selector. |
| `controller.tolerations` | `[]` | Controller Pod tolerations. |
| `controller.affinity` | `{}` | Controller Pod affinity. |
| `controller.podAnnotations` | `{}` | Extra controller Pod annotations. |
| `controller.extraVolumes` | `[]` | Extra Pod volumes, appended after the chart's own (for a remote-cluster kubeconfig Secret; see "Remote clusters for the controller"). |
| `controller.extraVolumeMounts` | `[]` | Extra mounts for the controller container. |
| `controller.extraEnv` | `[]` | Extra environment variables for the controller container. |
| `controller.extraEnvFrom` | `[]` | Extra `envFrom` sources, after the chart's controller Secret. |
| `agent.enabled` | `true` | Install the Kubernetes agent Deployment and RBAC. |
| `agent.image.repository` | `ghcr.io/eirueimi/unified-cd-k8s-agent` | Agent image. |
| `agent.image.tag` | `""` | Image tag; empty uses the chart `appVersion`. |
| `agent.image.pullPolicy` | `IfNotPresent` | Image pull policy. |
| `agent.replicas` | `2` | Agent replicas. |
| `agent.server` | `""` | Controller URL. Empty uses the in-cluster Service over plain HTTP with `allowInsecureHTTP: true` whenever the controller is installed (not only in trial mode; NOTES warns when `bundledStores.enabled=false`); otherwise it must start with `https://`. |
| `agent.config` | `{}` | Deep-merged over the computed agent config (see above). |
| `agent.resources` | requests 50m / 128Mi, memory limit 256Mi | Agent container resources. |
| `agent.nodeSelector` | `{}` | Agent Pod node selector. |
| `agent.tolerations` | `[]` | Agent Pod tolerations. |
| `agent.affinity` | `{}` | Agent Pod affinity. |
| `agent.podAnnotations` | `{}` | Extra agent Pod annotations. |
| `agent.terminationGracePeriodSeconds` | `3600` | Agent Pod grace period. On SIGTERM the agent drains in-flight runs, but Kubernetes SIGKILLs it when this ends, so it caps the agent's `drainTimeout`. Durable runs (the default) are taken over by another agent instead of failing when the Pod is killed; the grace period still matters for non-durable runs and decides how many runs finish in place. Set it above your longest step plus cleanup. See "Upgrading without failing runs" in the Kubernetes integration guide. |
| `jobNamespace.create` | `true` | Create the namespace where job Pods run. |
| `jobNamespace.name` | `ci` | Job namespace name. |
| `jobNamespace.podSecurity.enforce` | `baseline` | Pod Security Admission `enforce` level (`privileged`, `baseline` or `restricted`). |
| `jobNamespace.podSecurity.audit` | `restricted` | Pod Security Admission `audit` level. |
| `bundledStores.enabled` | `true` | Install the trial PostgreSQL, Garage and trial Secret. Requires `controller.enabled`. Not for production. |
| `bundledStores.postgres.image` | `postgres:16-alpine` | PostgreSQL image. |
| `bundledStores.postgres.storage` | `5Gi` | PostgreSQL PVC size. |
| `bundledStores.postgres.storageClassName` | `""` | PostgreSQL StorageClass; empty uses the cluster default. |
| `bundledStores.garage.image` | `dxflrs/garage:v2.3.0` | Garage image. |
| `bundledStores.garage.storage` | `10Gi` | Garage PVC size. |
| `bundledStores.garage.storageClassName` | `""` | Garage StorageClass; empty uses the cluster default. |
| `ingress.enabled` | `false` | Create an Ingress for the controller. Refused with the trial credentials. |
| `ingress.className` | `""` | `ingressClassName`; empty uses the cluster default. |
| `ingress.annotations` | `{}` | Ingress annotations. |
| `ingress.hosts` | `[]` | Hosts and paths: `[{host, paths: [{path, pathType}]}]`. |
| `ingress.tls` | `[]` | TLS entries: `[{secretName, hosts}]`. |

`values.schema.json` validates types and the Pod Security levels at install
time. Image tags are typed as strings, so a numeric-looking tag such as `1.10`
needs `--set-string controller.image.tag=1.10` (plain `--set` makes it a number
and the schema rejects it).

## Render-time errors

The chart fails to render, naming the value to change, when:

- both `controller.enabled` and `agent.enabled` are `false`
  (`nothing to install: ...`);
- `bundledStores.enabled` is `true` with `controller.enabled=false`;
- `agent.server` is empty with `controller.enabled=false`;
- `agent.server` is set and is not an `https://` URL;
- `ingress.enabled` is `true` with `controller.enabled=false` (the Ingress routes
  to the controller Service; the message names `controller.enabled`);
- `ingress.enabled` is `true` while the trial Secret would be rendered;
- `ingress.enabled` is `true` with an empty `ingress.hosts`.
