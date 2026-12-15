# Configuration Reference

Complete reference for all environment variables, flags, and config files for the controller, agent, and k8s-agent.

## Controller

### Controller Flags

```
unified-cd-controller [FLAGS]

  -f                      string   Config file path (YAML)
  --dsn                   string   PostgreSQL DSN (env: UNIFIED_DB_DSN)
  --addr                  string   Listen address (default: :8080)
  --external-url          string   Public base URL for run links (env: UNIFIED_EXTERNAL_URL; falls back to oidc.externalUrl)
  --s3-endpoint           string   S3-compatible endpoint (env: UNIFIED_S3_ENDPOINT)
  --s3-bucket             string   S3 bucket name (env: UNIFIED_S3_BUCKET)
  --s3-key                string   S3 access key ID (env: UNIFIED_S3_KEY)
  --s3-secret             string   S3 secret access key (env: UNIFIED_S3_SECRET)
  --s3-use-ssl            bool     Reach the S3 endpoint over https (env: UNIFIED_S3_USE_SSL)
  --s3-region             string   S3 bucket region; "auto" for GCS (env: UNIFIED_S3_REGION)
  --artifact-download     string   Human artifact downloads: "proxy" (default) or "redirect" (env: UNIFIED_ARTIFACT_DOWNLOAD)
  --data-dir              string   Local object store directory (env: UNIFIED_DATA_DIR)
  --web-dir               string   Static web assets directory (env: UNIFIED_WEB_DIR)
  --ui-proxy-target       string   Vite dev server URL to proxy /ui/* (env: UNIFIED_UI_PROXY_TARGET)
  --log-level             string   Log level: debug, info, warn, error (env: UNIFIED_LOG_LEVEL)
  --log-stderr-plain      bool     Render run-log stderr the same color as stdout instead of red (env: UNIFIED_LOG_STDERR_PLAIN)
  --audit-retention-days  int      Days to keep audit_logs rows; 0 = keep forever (default: 90, env: UNIFIED_AUDIT_RETENTION_DAYS)
  --run-retention-days    int      Days to keep terminal (Succeeded/Failed/Cancelled) runs; 0 = keep forever (default: 0, env: UNIFIED_RUN_RETENTION_DAYS)
  --log-trim-days         int      Days after a run's logs are archived before its DB log rows are deleted; 0 = never trim (default: 0, env: UNIFIED_LOG_TRIM_DAYS)
  --insecure-cookies      bool     Do not set the Secure attribute on session cookies (env: UNIFIED_INSECURE_COOKIES)
  --git-known-hosts-file   string   Persistent SSH known_hosts file for trust-on-first-use of git SSH host keys (default: <data-dir>/.ssh/known_hosts, else a temp dir; env: UNIFIED_GIT_KNOWN_HOSTS_FILE)
  --takeover-timeout      duration How long a durable run whose agent was lost may wait for another agent of its group before it is failed (default: 10m, env: UNIFIED_TAKEOVER_TIMEOUT)
  --agent-stale-after     duration How long an agent may go without a heartbeat before the stuck-run and queued-run reapers and the agent metrics treat it as lost; at least 30s (default: 90s, env: UNIFIED_AGENT_STALE_AFTER)
  --reaper-interval       duration How often the stuck-run and queued-run reapers sweep; positive and at most --agent-stale-after (default: 30s, env: UNIFIED_REAPER_INTERVAL)
  --git-timeout           duration Maximum time for one controller-side git operation before its process tree is killed (default: 5m, env: UNIFIED_GIT_TIMEOUT)
  --git-max-repo-bytes    int      Abort a controller-side git fetch whose repository exceeds this many bytes; 0 = no limit (default: 1073741824, env: UNIFIED_GIT_MAX_REPO_BYTES)
  --custom-metrics-enabled bool    Emit and export job-defined custom metrics (`metrics:` blocks of a Job); when false they still validate at apply time but nothing is emitted (default: true, env: UNIFIED_CUSTOM_METRICS_ENABLED)
  --custom-metrics-max-series-per-metric int Max label combinations per custom metric name per replica; a new combination over the cap is dropped; 0 = unlimited (default: 1000, env: UNIFIED_CUSTOM_METRICS_MAX_SERIES_PER_METRIC)
  --custom-metrics-ttl    duration Drop a custom metric series not updated for this long; 0 disables expiry (default: 24h, env: UNIFIED_CUSTOM_METRICS_TTL)
  --max-request-body-bytes int     Max size of an API request body; larger bodies get 413. Default 1048576 (1 MiB). Webhook ingress, agent log routes (16 MiB) and artifact upload have their own limits (env: UNIFIED_MAX_REQUEST_BODY_BYTES)
  --store-credential-rate-burst int        Burst size of the rate limit on POST /api/v1/runs/{runID}/objects/presign (per agent, or per client address for sidecars) (default 200, env: UNIFIED_STORE_CREDENTIAL_RATE_BURST)
  --store-credential-rate-per-second float Sustained requests per second of the same rate limits (default 20, env: UNIFIED_STORE_CREDENTIAL_RATE_PER_SECOND)
  --store-credential-require-run-binding bool DEPRECATED and ignored: run binding is always required for presigned object access; setting it only logs a warning (env: UNIFIED_STORE_CREDENTIAL_REQUIRE_RUN_BINDING)
  --trusted-proxies       string   Comma-separated CIDRs/IPs of reverse proxies whose X-Forwarded-For / X-Real-IP headers are trusted for the client address; empty ignores those headers (env: UNIFIED_TRUSTED_PROXIES)
```

### Controller Environment Variables

| Variable | Required | Description |
|---|---|---|
| `UNIFIED_DB_DSN` | **Yes** | PostgreSQL connection string, e.g. `postgres://user:pass@host:5432/db?sslmode=disable` |
| `UNIFIED_DB_API_MAX_CONNS` | No | Maximum PostgreSQL connections reserved for API, authentication, agent, bootstrap, and metrics queries. Positive integer; default `128`. |
| `UNIFIED_DB_BACKGROUND_MAX_CONNS` | No | Maximum PostgreSQL connections reserved for scheduler, reaper, archiver, retention, and reconciler queries. Positive integer; default `32`. |
| `UNIFIED_DB_LOCK_MAX_CONNS` | No | Maximum PostgreSQL connections reserved for session-level advisory locks. Positive integer; default `16`. |
| `UNIFIED_DB_LISTEN_MAX_CONNS` | No | Maximum PostgreSQL connections reserved for SSE `LISTEN` sessions. Positive integer; default `128`. |
| `UNIFIED_INITIAL_ADMIN_TOKEN` | No | The one-time initial admin token (`uci_` plus 40 hex characters) of a non-SSO install, instead of letting the controller generate one into `initial-admin-token`. Exchange it once with `unified-cli bootstrap`; the same one-time rules apply. It is honoured with SSO too. The controller refuses to start if the value is shorter than 24 characters, or if it is the published development value of the repo-root `docker-compose.yaml` while `UNIFIED_DEV_MODE` is unset. In HA set the same value on every replica. See [Authorization: Built-in admin account and recovery](../operator-manual/authorization.md#built-in-admin-account-and-recovery). |
| `UNIFIED_TOKENS_DEFAULT_LIFETIME` | No | `tokens.defaultLifetime` as a Go duration (default `2160h`). |
| `UNIFIED_TOKENS_MAX_LIFETIME` | No | `tokens.maxLifetime` as a Go duration (default `8760h`; `0` = no cap). |
| `UNIFIED_UI_ALLOW_TOKEN_ENTRY` | No | `1` keeps the manual token form in the web UI while browser SSO is configured (`ui.allowTokenEntry`). |
| `UNIFIED_TOKEN` | Ignored | **Removed.** The controller no longer has a static admin token. If set (or `--token`, or `token:` in the config file) it logs `UNIFIED_TOKEN is no longer used by the controller and is ignored; see docs/operator-manual/migrations/2026-11-27-internal-accounts.md` and starts anyway. `UNIFIED_TOKEN` still means "the PAT the CLI sends" for `unified-cli`; see the [CLI reference](cli.md#global-flags). The former default-token override variable and flag are accepted and ignored too. |
| `UNIFIED_CONTROLLER_KEY_FILE` | Required | Path to a file containing a 32-byte hex master key (`unified-cli keygen --out /etc/unified-cd/kek`). Mutually exclusive with `UNIFIED_KMS_URI`. **All replicas must be given the same file in HA setups.** |
| `UNIFIED_KMS_URI` | Optional | External KMS: `hashivault://[<mount>/]<key>` (default mount `transit`). The controller wraps DEKs with Vault/OpenBao Transit and never holds the key itself. |
| `UNIFIED_VAULT_ADDR` | With KMS | Vault/OpenBao address. |
| `UNIFIED_VAULT_AUTH` | Optional | `token` (default) or `kubernetes`. |
| `UNIFIED_VAULT_AUTH_PARAM` | With `kubernetes` | Comma-separated `key=value`; `kubernetes` requires `role`. |
| `UNIFIED_VAULT_TOKEN_FILE` | With `token` | Path to a file holding the token. Preferred over `VAULT_TOKEN`: a file does not leak into `docker inspect` or child processes, and can be replaced without a restart. |
| `VAULT_TOKEN` | With `token` | Fallback when no token file is set. |
| `UNIFIED_DEV_MODE` | Optional | `1` generates an ephemeral key. Secrets are unreadable after a restart. Never use in production. |
| `UNIFIED_GIT_RESOLVE_DEADLINE` | No | How long a run's `git://` template resolution may keep failing (network/credentials) before the run is Failed instead of waiting as Pending. Go duration, default `1h`. Deterministic resolution errors (e.g. a nonexistent ref) still fail the run immediately. There is no CLI flag; unset/invalid/non-positive values use the default. The run is failed at its *next resolution attempt* after the deadline elapses, which the per-run failure backoff may delay by up to an additional 1 hour. |
| `UNIFIED_GIT_KNOWN_HOSTS_FILE` | No | Persistent known_hosts file used for SSH trust-on-first-use when a GitCredential has no `knownHosts` pinned (see [GitCredential](../user-guide/resources/git-credential.md#ssh-host-key-verification)). Default `<data-dir>/.ssh/known_hosts` when `--data-dir` is set, otherwise a private per-process temporary directory (TOFU state is then lost on every restart). The directory must be owned by the controller's user and not group- or other-writable on Unix. Mount persistent storage here, or pin `knownHosts`. |
| `UNIFIED_GIT_TIMEOUT` | No | Maximum time one controller-side git operation (an AppSource `ls-remote` or fetch, or a `git://` template fetch) may take. When it elapses the git process tree is killed, the error is recorded (an AppSource's `lastError`) and the controller moves on to the next AppSource. Go duration, default `5m`; invalid or non-positive values use the default. Flag: `--git-timeout`. |
| `UNIFIED_GIT_MAX_REPO_BYTES` | No | Aborts a controller-side git fetch whose scratch repository grows past this many bytes (measured while fetching). Default `1073741824` (1 GiB); `0` disables the limit. Flag: `--git-max-repo-bytes`. |
| `UNIFIED_LOG_LEVEL` | No | Log level: `debug`, `info` (default), `warn`, `error` |
| `UNIFIED_S3_ENDPOINT` | No | S3-compatible object store endpoint (e.g. `garage.internal:3900`). Without S3, log archival and artifacts are disabled. |
| `UNIFIED_S3_BUCKET` | No | S3 bucket name |
| `UNIFIED_S3_KEY` | No | S3 access key ID |
| `UNIFIED_S3_SECRET` | No | S3 secret access key |
| `UNIFIED_S3_USE_SSL` | No | `true` to reach the object store over https. Default `false`. Presigned object URLs travel to clients, so AWS S3 and GCS need `true`. Flag: `--s3-use-ssl`; config key `s3UseSSL`. |
| `UNIFIED_S3_REGION` | No | Bucket region (e.g. `us-east-1`; `auto` for GCS; `garage` for the bundled Garage). Set it: with an empty region the client looks up the bucket location (a network round trip) on the first presign, and presigning fails if that lookup does. Flag: `--s3-region`; config key `s3Region`. |
| `UNIFIED_ARTIFACT_DOWNLOAD` | No | How a human (UI, CLI) artifact download is served after the usual authentication, permission check and audit. `proxy` (default): the controller streams the bytes. `redirect`: the controller answers with a 15-minute presigned GET URL (`302` for the CLI; `?as=url` JSON for the Web UI, which then navigates to it), with `Cache-Control: no-store` and `Referrer-Policy: no-referrer`. Agents are always proxied. `redirect` needs an S3-compatible store: the controller refuses to start with `objectStore.artifactDownload: redirect requires an S3-compatible object store` on the local filesystem store or without a store, and with `objectStore.artifactDownload: must be "proxy" or "redirect", got "<value>"` for any other value. The store endpoint must then be reachable from users' browsers and CLIs (see [Operations](../operator-manual/operations.md#networking-and-cost-of-object-transfers)). Flag: `--artifact-download`; config key `objectStore.artifactDownload`. |
| `UNIFIED_DATA_DIR` | No | Local directory used as object store fallback (alternative to S3, development only) |
| `UNIFIED_WEB_DIR` | No | Path to static web assets directory. If unset, `/ui/*` returns 404. |
| `UNIFIED_UI_PROXY_TARGET` | No | Proxy `/ui/*` to a Vite dev server (e.g. `http://localhost:5173`). Used during frontend development. |
| `UNIFIED_LOG_STDERR_PLAIN` | No | When `true`, the web UI renders run-log stderr the same color as stdout instead of red. Default: red. |
| `UNIFIED_OIDC_ISSUER` | No (SSO only) | OIDC issuer URL, e.g. `https://accounts.example.com` or `http://localhost:8080/dex` |
| `UNIFIED_OIDC_ISSUER_INTERNAL` | No (SSO only) | Internal issuer URL for Docker/container scenarios where the public issuer URL is not reachable inside the container |
| `UNIFIED_OIDC_EXTERNAL_URL` | No (SSO only) | External base URL for OIDC callbacks, e.g. `https://unified-cd.example.com`. Required when the controller is behind a reverse proxy with a different external URL. Set it in production: without it the redirect URI is built from the request `Host` over `http`, and the controller logs a warning at startup when browser SSO is configured without it. |
| `UNIFIED_EXTERNAL_URL` | No | The controller's public base URL, e.g. `https://unified-cd.example.com`. Used to build the run link (`<url>/ui/#/runs/<id>`) sent to agents with each claim. When unset it falls back to the OIDC `externalUrl` (`UNIFIED_OIDC_EXTERNAL_URL`); with neither set, no run URL is sent. Flag: `--external-url`; config key `externalUrl`. |
| `UNIFIED_INSECURE_COOKIES` | No | When `true`, omits the `Secure` attribute from session cookies. Only for plain-HTTP deployments (see [Authentication](../operator-manual/authentication.md)); leave unset (default `false`) whenever TLS is terminated anywhere in front of the controller. |
| `UNIFIED_TRUSTED_PROXIES` | No | Comma-separated CIDRs or IPs of the reverse proxies in front of the controller. Only a request whose TCP peer is in this list has its `X-Forwarded-For` / `X-Real-IP` honoured for the client address (rate limits, access log). Default empty: those headers are ignored. See [Reverse Proxy](../operator-manual/reverse-proxy.md). |
| `UNIFIED_MAX_REQUEST_BODY_BYTES` | No | Maximum size, in bytes, of an API request body (default `1048576`, 1 MiB). A larger body is rejected with `413`. Applies to every route except webhook ingress (`UNIFIED_WEBHOOK_MAX_BODY_BYTES`), artifact upload and agent log routes. See [Reverse Proxy and Request Limits](../operator-manual/reverse-proxy.md). |
| `UNIFIED_CUSTOM_METRICS_ENABLED` | No | Emit and export job-defined custom metrics (the `metrics:` blocks of a Job) as `unifiedcd_job_*` series (default `true`). When `false`, definitions still validate at apply time, but nothing is emitted and no gauge or realtime rows are written; rows already in the database stay but are not exported. Flag: `--custom-metrics-enabled`; config key `customMetrics.enabled`. |
| `UNIFIED_CUSTOM_METRICS_MAX_SERIES_PER_METRIC` | No | Maximum number of label combinations (series) per custom metric name, per controller replica (default `1000`; `0` = unlimited). A sample that would create a new series over the cap is dropped and counted in `unifiedcd_custom_metric_errors_total{reason="series_cap"}`; existing series keep updating. Flag: `--custom-metrics-max-series-per-metric`; config key `customMetrics.maxSeriesPerMetric`. |
| `UNIFIED_CUSTOM_METRICS_TTL` | No | How long a custom metric series may go without an update before it is dropped (Go duration, default `24h`; `0` disables expiry). Applies to counter and histogram series in memory (swept once a minute), and to gauge rows in the database (deleted hourly by the leader and hidden from `/metrics` once older than the TTL). Flag: `--custom-metrics-ttl`; config key `customMetrics.ttl`. |
| `UNIFIED_TAKEOVER_TIMEOUT` | No | How long a durable run (a run on a Kubernetes agent that has a stable `agentName`) whose agent was lost may wait for another agent of the same group to take it over, as a Go duration (default `10m`). After that the run is failed with `agent lost and no agent took the run over`. Flag: `--takeover-timeout`. |
| `UNIFIED_AGENT_STALE_AFTER` | No | How long an agent may go without a heartbeat before it counts as lost, as a Go duration (default `90s`). One value drives the stuck-run reaper (a lost agent's `Running` runs are failed, or flagged for takeover when durable), the queued-run reaper (a `Queued` run no live agent can claim) and the live/stale agent metrics. It must be at least `30s` (twice the 15 s agent heartbeat interval); a smaller value stops the controller at startup. Intended for tests and tuning: lowering it makes the runs of a briefly unreachable agent get reaped or taken over sooner. A restarted controller still waits this long before its first reaper sweep. Flag: `--agent-stale-after`. |
| `UNIFIED_REAPER_INTERVAL` | No | How often the stuck-run and queued-run reapers sweep, as a Go duration (default `30s`). Must be positive and not larger than `UNIFIED_AGENT_STALE_AFTER`. Flag: `--reaper-interval`. A malformed value falls back to the default with a warning in the log. |
| `UNIFIED_WEBHOOK_MAX_BODY_BYTES` | No | Maximum size, in bytes, of a webhook ingress request body (default `1048576`); larger bodies get `413`. |
| `UNIFIED_STORE_CREDENTIAL_RATE_BURST` | No | Burst size of the rate limit on `POST /api/v1/runs/{runID}/objects/presign` (per agent for agent bearers, per client address for job Pod sidecars) (default `200`). The setting keeps the name it had before presigned URLs. Raise it when very many job sidecars share one source address. |
| `UNIFIED_STORE_CREDENTIAL_RATE_PER_SECOND` | No | Sustained requests per second of the same rate limits (default `20`). |
| `UNIFIED_STORE_CREDENTIAL_REQUIRE_RUN_BINDING` | No | **Deprecated and ignored** (config key `storeCredentialRequireRunBinding`, flag `--store-credential-require-run-binding`). Run binding is always required for presigned object access. Setting it to `true` logs `storeCredentialRequireRunBinding is deprecated and ignored: run binding is always required for presigned object access` at startup; the controller still starts. See the [migration guide](../operator-manual/migrations/2026-11-20-run-scoped-object-access.md). |
| `UNIFIED_OIDC_CLIENT_ID` | No (SSO only) | OIDC client ID for browser SSO (confidential client) |
| `UNIFIED_OIDC_CLIENT_SECRET` | No (SSO only) | OIDC client secret |
| `UNIFIED_OIDC_DEVICE_CLIENT_ID` | No (SSO only) | OIDC public client ID for CLI device flow. Falls back to `UNIFIED_OIDC_CLIENT_ID` if unset. |
| `UNIFIED_OIDC_DEVICE_CLIENT_SECRET` | No (SSO only) | Secret of the device client (`oidc.deviceClientSecret`). When set, the controller keeps it and relays the CLI's device login, token refresh and logout revocation (`/api/v1/auth/cli/*`), so the CLI never sees it; `oidc-config` then reports `deviceRelay: true` but never the secret. Requires `UNIFIED_OIDC_DEVICE_CLIENT_ID` (or `oidc.deviceClientId`); the controller refuses to start otherwise. |
| `UNIFIED_OIDC_ROLES_CLAIM` | No (SSO only) | ID-token claim that carries group/role values (default `groups`). Looked up as an exact top-level key first (so namespaced claims such as `https://example.com/roles` work), then as a `.`-separated path into nested objects (for example `realm_access.roles`). See [Authorization](../operator-manual/authorization.md) and [Identity providers](../operator-manual/identity-providers.md#how-unified-cd-reads-identity-what-every-idp-must-satisfy). |
| `UNIFIED_OIDC_ADOPT_ISSUERS` | No (SSO only) | Comma-separated former OIDC issuer URLs whose human accounts may be taken over: an account bound to a listed issuer is rebound to `UNIFIED_OIDC_ISSUER` at its next login. Accounts bound to any other issuer are refused (`403`). Absolute `http(s)` URLs, compared exactly; config key `oidc.adoptIssuers` (a non-empty file list replaces the env list). Like the other `UNIFIED_OIDC_*` values, the variable is read only when `UNIFIED_OIDC_ISSUER` or `UNIFIED_OIDC_CLIENT_ID` is set; if the issuer and client ID come from the config file, set `oidc.adoptIssuers` there too. At start the controller warns about an entry equal to the issuer or differing from it only by a trailing slash or letter case, and (once, after binding accounts without an issuer) about human accounts whose stored issuer is neither the configured issuer nor listed here. See [Switching identity providers](../operator-manual/authentication.md#switching-identity-providers). |
| `UNIFIED_OIDC_SCOPES` | No (SSO only) | Comma-separated OIDC scopes to request instead of the default list (`openid email profile` plus the roles claim, `groups` when `rolesClaim` is unset, when it is a bare word); spaces around entries and empty entries are dropped. `openid` is added if missing. See [Identity providers](../operator-manual/identity-providers.md#how-unified-cd-reads-identity-what-every-idp-must-satisfy). |
| `UNIFIED_OIDC_SESSION_MAX_LIFETIME` | No (SSO only) | Absolute lifetime of a web session (`oidc.sessionMaxLifetime`, Go duration, default `168h`, minimum `1h`; the controller refuses to start below that). The session and its session cookie end at login time plus this value; silent refreshes move the 24-hour idle window but never this deadline. The config file wins over the variable. A change applies to new sessions only; existing sessions keep the deadline they were created with. See [Authentication](../operator-manual/authentication.md#web-ui-login-browser-sso). |
| `UNIFIED_OIDC_DEFAULT_ROLE` | No (SSO only) | Global role for a user nothing in `roleMap` / `userMap` matches; `""` or `deny` means no global role. |
| `UNIFIED_AUDIT_RETENTION_DAYS` | No | Days to keep `audit_logs` rows before a leader-only background task deletes them. Default `90`. `0` = keep forever. See [Audit Log](../operator-manual/audit.md). |
| `UNIFIED_RUN_RETENTION_DAYS` | No | Days to keep terminal (Succeeded/Failed/Cancelled) runs. When a run expires, its database records **and** its object-store data (archived logs, artifacts) are deleted. `0` (default) keeps runs forever. Deletion is irreversible — an expired run can no longer be replayed, because `run replay` uses the run's stored spec snapshot. |
| `UNIFIED_LOG_TRIM_DAYS` | No | Days after a run's logs are archived before its database log rows are deleted (tiered log storage). Reads (WebUI viewer, CLI, SSE) transparently switch to the archived `logs.ndjson` in the object store; the first view of a trimmed run pays one object fetch. `0` (default) never trims. Requires an object store; must be smaller than `--run-retention-days` when both are set (otherwise retention deletes runs before trimming would fire — the controller logs a warning). |

> **Reverse proxy note**: the controller rejects cross-origin state-changing requests by comparing the
> browser's `Origin` header host against the request's `Host` header. If you put a reverse proxy in
> front of the controller, it **must forward the original `Host` header** (e.g. nginx:
> `proxy_set_header Host $host;`), or every POST/PUT/DELETE from the Web UI will be rejected with 403.
> With OIDC enabled, `UNIFIED_OIDC_EXTERNAL_URL` (`externalUrl` in the config file) additionally
> whitelists the public host for this same check.

### Controller Config File

All flags can be specified in a YAML config file (`-f config.yaml`):

```yaml
dsn: postgres://unified:unified@localhost:5432/unified?sslmode=disable
addr: :8080

s3Endpoint: garage.internal:3900
s3Bucket: unified-cd
s3Key: garageadmin
s3Secret: garageadmin12345
s3UseSSL: false                 # true for AWS S3 / GCS
s3Region: garage                # "auto" for GCS
objectStore:
  artifactDownload: proxy       # proxy | redirect (presigned GET for humans; S3-compatible store only)
dataDir: /var/lib/unified-cd    # local object-store fallback (dev; alternative to S3)

webDir: /srv/unified-cd/web         # static web assets; unset => /ui/* returns 404
uiProxyTarget: http://localhost:5173 # dev only: proxy /ui/* to a Vite dev server
externalUrl: https://unified-cd.example.com   # public base URL for run links; falls back to oidc.externalUrl
stderrPlain: false                   # true => run-log stderr is the same color as stdout
insecureCookies: false                # true => drop Secure attribute on session cookies (plain-HTTP deployments only)
maxRequestBodyBytes: 1048576          # max API request body (default 1 MiB); larger => 413
customMetrics:                        # job-defined metrics (metrics: blocks of a Job)
  enabled: true                       # false => validate at apply time only; nothing emitted or exported
  maxSeriesPerMetric: 1000            # label combinations per metric name per replica (0 = unlimited)
  ttl: 24h                            # drop series not updated for this long (0 = never)
storeCredentialRateLimit:             # objects/presign; per requester, per controller replica
  burst: 200
  perSecond: 20
trustedProxies: []                    # CIDRs/IPs of reverse proxies trusted to set X-Forwarded-For / X-Real-IP, e.g. ["10.244.3.17/32"] (never the whole pod CIDR)
serviceAccounts:                      # service accounts for CI (see below); the built-in admin takes only `enabled`
  admin:
    enabled: true
  ci-deploy:
    permissions:
      global: [viewer, token.create]   # token.create lets CI rotate its own PAT
      folders:
        team-a: developer
tokens:                               # PAT lifetimes (Go durations)
  defaultLifetime: 2160h              # used when --expires-in is omitted (default 90 days)
  maxLifetime: 8760h                  # upper bound for --expires-in (default 365 days; 0 = no cap)
ui:
  allowTokenEntry: false              # true => keep the manual token form in the web UI while browser SSO is configured

# Log level is a flag/env, not a config-file field: --log-level / UNIFIED_LOG_LEVEL

# SSO (OIDC) is a nested block (not flat oidc* keys):
oidc:
  issuer: http://localhost:8080/dex
  issuerInternal: http://dex:5556/dex   # in-container discovery URL
  externalUrl: http://localhost:8080    # browser redirect base (behind a proxy)
  clientId: unified-cd
  clientSecret: unified-cd-secret        # set => browser SSO enabled
  deviceClientId: unified-cd-cli         # public client for the CLI device flow
  deviceClientSecret: ''                 # optional; set => the controller relays the CLI device login, refresh and logout and keeps this secret (needs deviceClientId); env: UNIFIED_OIDC_DEVICE_CLIENT_SECRET
  rolesClaim: groups                     # top-level claim name, or a dotted path such as realm_access.roles
  scopes: [openid, email, profile]       # optional; replaces the default scope list (no automatic rolesClaim scope)
  sessionMaxLifetime: 168h               # optional; absolute lifetime of a web session (default 168h = 7 days, minimum 1h); env: UNIFIED_OIDC_SESSION_MAX_LIFETIME
  authParams:                            # optional, config file only; extra query parameters for the authorization request of the web login and of `unified-cli login --browser`
    access_type: offline                 # e.g. Google needs this to issue a refresh token; client_id, redirect_uri, response_type, scope, state, code_challenge, code_challenge_method and nonce are rejected
  defaultRole: viewer
  roleMap:                               # OIDC group/role -> unified-cd role
    unified-admins: admin
  userMap:                               # email/subject -> unified-cd role
    alice@example.com: admin
  permissions:                           # optional, additive; config file only (see below)
    folders:
      team-a:
        groups:
          "my-org:team-a": developer

# Kubernetes workload enrollment for the default controller and k8s-agent (the Helm chart sets this up; override it with controller.config).
# An omitted kubeconfig uses the controller Pod's ServiceAccount identity; set
# kubeconfig (a file path) to reach another cluster, for example when the
# controller runs outside the cluster of an agent-only install. With the Helm
# chart, mount the kubeconfig Secret using controller.extraVolumes and
# controller.extraVolumeMounts.
agentAuth:
  kubernetesClusters:
    - name: in-cluster
  kubernetesEnrollmentPolicies:
    - name: unified-cd-k8s-agents
      cluster: in-cluster
      namespaces: [unified-cd]
      serviceAccounts: [unified-cd-k8s-agent]
      allowedLabels: [kind:kubernetes]
      requiredLabels: [kind:kubernetes]
      accessTokenTTL: 1h
      enabled: true
  # Which job Pods may ask for presigned object URLs (artifact and cache steps).
  # Needed for artifact and cache steps: with no entry every sidecar request is refused with 401.
  kubernetesStoreCredentialPolicies:
    - cluster: in-cluster
      namespaces: [ci]
      serviceAccounts: [default]
```

Config-file keys map 1:1 to the flags above (e.g. `dataDir` ↔ `--data-dir`), with OIDC settings under the nested `oidc:` block. See `internal/config/controller.go` for the authoritative field list.

#### `serviceAccounts` (config file only)

Declares the service accounts that CI and other automation authenticate as. It is independent of `oidc:`, so it works with or without SSO. The key is the account name (a DNS label that must not start with `env:` or `system:`).

| Key | Value |
|---|---|
| `serviceAccounts.<name>.permissions.global` | A role name, a permission name, or a list mixing both: the same grant syntax as one `users:` entry of `oidc.permissions` (any of the 32 permissions) |
| `serviceAccounts.<name>.permissions.folders.<folder>` | The same, but only folder-scopable permissions; a global-only permission here is an error |
| `serviceAccounts.admin.enabled` | The built-in `admin` account (always present, holds the admin bundle). **Only `enabled` may be set** (default `true`); `permissions` on it is an error. Set `false` once SSO works |

An entry removed from the file is disabled at the next start (the row is kept for the audit log); adding it back re-enables it. A service account with no `permissions` authenticates but holds nothing (`forbidden: no role`). Issue its PAT with `unified-cli token create --account <name>`. Validation errors, such as `serviceAccounts["admin"]: only "enabled" may be set for the built-in admin account`, are listed in [Troubleshooting](../troubleshooting/controller-and-database.md#accounts-and-the-initial-admin-token). Helm: `controller.serviceAccounts`.

#### `tokens` (PAT lifetimes)

| Key | Env | Default | Meaning |
|---|---|---|---|
| `tokens.defaultLifetime` | `UNIFIED_TOKENS_DEFAULT_LIFETIME` | `2160h` (90 days) | Lifetime of a new PAT when `--expires-in` is omitted. Must be positive and must not exceed `maxLifetime` |
| `tokens.maxLifetime` | `UNIFIED_TOKENS_MAX_LIFETIME` | `8760h` (365 days) | Longest lifetime a new PAT may ask for; above it `token create` answers `expiresIn exceeds tokens.maxLifetime (<max>)`. `0` removes the cap (the bare integer `0` is accepted). Must not be negative |

Both are Go durations (`720h`, `2160h`); the environment variables apply only to keys the config file leaves unset. PATs of the built-in `admin` account are always capped at 720h, whatever these say. Every new PAT has an expiry, and PATs created before the upgrade keep theirs. The controller logs `personal access tokens expire within 7 days` daily and exports `unifiedcd_pats_expiring_soon`. Validation errors: `tokens.defaultLifetime must be positive`, `tokens.maxLifetime must not be negative`, `tokens.defaultLifetime must not exceed tokens.maxLifetime`, `tokens.<field> must be a duration such as 2160h (or 0): ...`, `tokens: unknown field "..."`. Helm: `controller.tokens`.

#### `ui`

| Key | Env | Default | Meaning |
|---|---|---|---|
| `ui.allowTokenEntry` | `UNIFIED_UI_ALLOW_TOKEN_ENTRY` | `false` | When browser SSO is configured (OIDC with a client secret), the web UI hides the manual token form and the controller refuses a PAT on browser requests, detected by `Sec-Fetch-Site` (`personal access tokens are not accepted from the browser while SSO is configured; sign in with SSO`). `true` brings the form back, for example during an IdP outage. Without browser SSO the form is always shown. Helm: `controller.ui` |

#### `oidc.permissions` (config file only)

`oidc.permissions` grants permissions to OIDC groups and users, globally and per job folder, on top of the global role that `roleMap` / `userMap` / `defaultRole` produce. It is a nested map, so — like `roleMap` and `userMap` — **it can only be set in the config file; there is no environment variable and no flag for it**. It requires `oidc.issuer`, it is read at startup (change it, then restart), and it is strictly validated: the controller refuses to start on an unknown key, an unknown permission or role, a global-only permission on a folder, or a malformed folder key.

```yaml
oidc:
  permissions:
    global:                              # applies to every job and to global-only permissions
      groups:
        "my-org:engineering": [agent.read, appsource.read, webhook.read, vars.read, token.create]
        "my-org:auditors":    [viewer, audit.read]
    folders:                             # literal job-name prefixes; each covers its sub-folders
      team-a:
        groups:
          "my-org:team-a": developer
      team-a/prod:
        groups:
          "my-org:sre": [job.read, run.approve]
      team-b:
        groups:
          "my-org:team-b": developer
        users:                           # matched against the token's email and sub
          contractor@example.com: [job.read, run.trigger]
```

| Key | Value |
|---|---|
| `global.groups.<claim value>` / `global.users.<email or sub>` | A role name (`viewer`, `developer`, `admin`), a permission name, or a list mixing both. Any of the 32 permissions is allowed. |
| `folders.<folder>.groups.<claim value>` / `folders.<folder>.users.<email or sub>` | The same, but only folder-scopable permissions (`job.read`, `job.configure`, `job.delete`, `run.trigger`, `run.replay`, `run.cancel`, `run.delete`, `run.approve`, `schedule.configure`). A role name contributes only its folder-scopable members. |

Group keys are compared to the values of `oidc.rolesClaim`; user keys to the token's `email` and `sub`. Folder keys are normalised by trimming leading and trailing `/`; `*`, `?`, `[`, whitespace and empty, `.` or `..` segments are rejected. The full semantics, the list of startup error strings and recipes are in [Authorization](../operator-manual/authorization.md#configuring-grants-oidcpermissions); `examples/config/controller.yaml` carries a commented example.

---

## Agent

### Agent Flags

```
unified-cd-agent [FLAGS]

  -f                      string    Config file path (default: unified-agent.yaml if exists)
  --server                string    Controller URL. Must be https://, or http:// only for a loopback host unless --allow-insecure-http is set (env: UNIFIED_SERVER)
  --allow-insecure-http   bool      Accept an http:// controller URL for a non-loopback host. The enrollment token and the agent's credentials then cross the network unencrypted; use only on a trusted network such as a compose or VM-local bridge (env: UNIFIED_ALLOW_INSECURE_HTTP)
  --credential-file       string    Protected VM refresh-credential file (default: $HOME/.unified-cd/<agent-id>/credential.json; env: UNIFIED_AGENT_CREDENTIAL_FILE)
  --enrollment-token-file string    One-time VM enrollment-token file (env: UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE)
  --enrollment-provider   string    Enroll with a cloud instance identity instead of a token: aws, gcp or azure. Requires --enrollment-policy and --enrollment-audience; cannot be combined with --enrollment-token, --enrollment-token-file, --credential-file or --id (env: UNIFIED_AGENT_ENROLLMENT_PROVIDER)
  --enrollment-policy     string    Controller enrollment policy to use with --enrollment-provider (env: UNIFIED_AGENT_ENROLLMENT_POLICY)
  --enrollment-audience   string    Audience the cloud identity proof is issued for; must match the policy (env: UNIFIED_AGENT_ENROLLMENT_AUDIENCE)
  --id                    string    Agent identifier (optional; adopted from the enrollment token / persisted credential when unset, asserted when set; env: UNIFIED_AGENT_ID)
  --labels                string    Comma-separated labels, e.g. "kind:linux,env:prod" (env: UNIFIED_AGENT_LABELS)
  --expose-env            string    Comma-separated env vars to allow into job steps; steps get ONLY these plus a minimal OS baseline, never the agent's full environment (env: UNIFIED_AGENT_EXPOSE_ENV)
  --object-transfer       string    How artifacts and caches reach the object store: direct (default; presigned URLs, the agent must reach the store endpoint) or controller (streamed through the controller) (env: UNIFIED_OBJECT_TRANSFER, config: objectTransfer)
  --cache-endpoint        string    REMOVED: the agent refuses to start when set (also --cache-key, --cache-secret, --cache-bucket); see the [migration guide](../operator-manual/migrations/2026-11-20-run-scoped-object-access.md)
  --max-concurrent        int       Max simultaneous runs (default: 1)
  --max-detached-concurrent int     Max simultaneous detached (spec.detached) runs, from a pool separate from --max-concurrent; 0/unset=default 16, negative=off (env: UNIFIED_AGENT_MAX_DETACHED)
  --disable-native        bool      Disable native (host process, no isolation) execution: the agent does not advertise the native capability and fails any native run that still reaches it (default false; env: UNIFIED_AGENT_DISABLE_NATIVE, config: disableNative)
  --clean-workspace       bool      No longer has any effect: an ordinary workspace is always emptied before and after every run, and a volume used as the workspace is never wiped by this flag (only a job's own spec.cleanWorkspace or podTemplate.cleanWorkspace wipes it). Kept so existing agent configs still start
  --workspace-dir         string    Base directory for run workspaces (default: current directory at agent startup; env: UNIFIED_AGENT_WORKSPACE_DIR)
  --drain-timeout         duration  Max wait after SIGTERM before forced shutdown (0 = wait forever)
  --finally-timeout       duration  Ceiling on each of a run's post-DAG cleanup phases (the spec.finally pipeline, and each post:/cache: hook drain); 0/unset = default 10m (env: UNIFIED_AGENT_FINALLY_TIMEOUT)
  --pause-image           string    Image for the claim pod's pause (netns-holder) container (default: busybox:1.36, pinned by digest)
  --runner-image          string    Default primary container image for isolated jobs without a podTemplate job container (default: ghcr.io/eirueimi/unified-cd-runner:<this agent's version>, or :latest for a build that carries no release version)
  --pod-pull-timeout      duration  Max time for the claim pod's image-pull step; non-positive or unset = default 30m (host agent only) (env: UNIFIED_AGENT_POD_PULL_TIMEOUT)
  --pod-start-timeout     duration  Max time to create and start the claim pod's containers after the pull; non-positive or unset = default 5m (host agent only) (env: UNIFIED_AGENT_POD_START_TIMEOUT)
  --pool-idle-timeout     duration  How long an idle pooled claim pod (podTemplate.reuse: true) is kept before it is removed; 0 never evicts by age; default 30m (host agent only; the Kubernetes agent's default differs) (env: UNIFIED_AGENT_POOL_IDLE_TIMEOUT)
  --pool-max-idle         int       Maximum idle pooled claim pods the agent keeps, the oldest removed first; 0 disables pooling; default 4 (host agent only) (env: UNIFIED_AGENT_POOL_MAX_IDLE)
  --min-free-disk         string    Minimum free space on the workspace filesystem required to keep claiming runs: a percentage of the filesystem (1%), a size (10GiB) or a byte count; 0 disables the check; default 1% (host agent only) (env: UNIFIED_AGENT_MIN_FREE_DISK)
  --workspace-retention-days int    Age in days after which an inactive per-job workspace directory becomes eligible for removal by the opt-in workspace GC; 0 disables it (default; workspaces are already emptied around every run, so this only reclaims what an agent crash left behind) (host agent only) (env: UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS)
  --log-level             string    Log level: debug, info, warn, error (env: UNIFIED_AGENT_LOG_LEVEL)
```

`--pause-image` and `--runner-image` configure the standard agent's [claim
pod](../operator-manual/agents.md#job-isolation-on-the-standard-agent-claim-pod), built for
every isolated (non-`native`) job claim. They have no dedicated environment
variable — set them via flag or the `pauseImage`/`runnerImage` config-file
keys below. The runner default is derived from the agent's version; the pause
default is a fixed `busybox` digest. See [Default images and the pause image
digest](../operator-manual/operations.md#default-images-and-the-pause-image-digest),
and [the migration note](../operator-manual/migrations/2026-10-22-version-derived-default-images.md)
for how to pin the runner by digest.

Before any container of a claim pod is created, the host agent pulls the pod's
images as a separate step bounded by `--pod-pull-timeout` (`podPullTimeout`,
default 30m); creating and starting the containers is then bounded by
`--pod-start-timeout` (`podStartTimeout`, default 5m). A run that exceeds either
fails with `claim pod image pull exceeded podPullTimeout (<d>)` or
`claim pod start exceeded podStartTimeout (<d>)`. This differs from Kubernetes,
where the image pull happens inside the single [`podStartTimeout`](#k8s-agent)
wait. Images tagged `:latest` and images with no tag are always pulled, and a
failed pull fails the run: the agent never falls back to a stale local copy. Any
other image is pulled only when it is not present locally.

For a job that sets `podTemplate.reuse: true`, the host agent keeps the claim pod's
containers after the run, up to `--pool-max-idle` (`poolMaxIdle`, default 4) idle
pods, each for at most `--pool-idle-timeout` (`poolIdleTimeout`, default 30m; `0`
never evicts by age). `poolMaxIdle: 0` disables pooling. An explicit `0` is kept as
`0`; only an unset value takes the default. A negative value is refused at startup. The Kubernetes agent's
`poolIdleTimeout` is unset by default (never evicted), so the two agents' defaults
differ. See [Claim-pod pool](../operator-manual/agents.md#claim-pod-pool-podtemplatereuse).

### Agent Environment Variables

| Variable | Description |
|---|---|
| `UNIFIED_SERVER` | Controller URL (`https://`, or `http://` for loopback only unless `UNIFIED_ALLOW_INSECURE_HTTP` is set) |
| `UNIFIED_ALLOW_INSECURE_HTTP` | When `true`, accept an `http://` controller URL for a non-loopback host (env equivalent of `--allow-insecure-http`). Default `false`: the agent refuses to start. |
| `UNIFIED_AGENT_CREDENTIAL_FILE` | Protected persistent VM refresh-credential file. Required for secure VM mode. |
| `UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE` | One-time VM enrollment credential file. Required only until initial enrollment succeeds. |
| `UNIFIED_AGENT_ENROLLMENT_PROVIDER` | Cloud instance-identity enrollment provider: `aws`, `gcp` or `azure` (env equivalent of `--enrollment-provider`). Mutually exclusive with the token, credential-file and ID settings. |
| `UNIFIED_AGENT_ENROLLMENT_POLICY` | Enrollment policy name for cloud enrollment (env equivalent of `--enrollment-policy`) |
| `UNIFIED_AGENT_ENROLLMENT_AUDIENCE` | Audience for the cloud identity proof (env equivalent of `--enrollment-audience`) |
| `UNIFIED_AGENT_ID` | Agent identifier (optional; adopted from the enrollment token / persisted credential when unset, asserted when set) |
| `UNIFIED_AGENT_LABELS` | Comma-separated labels, e.g. `kind:docker,env:prod` |
| `UNIFIED_AGENT_EXPOSE_ENV` | Comma-separated host environment variable names to pass through to job steps. **This is an allowlist, not an add-on.** A native (`spec.native: true`) step no longer inherits the agent's process environment at all — it only sees an OS baseline plus whatever is named here plus the orchestrator's own step env (`env:`, secrets). The baseline covers shell essentials **and** the well-known per-user config/data/cache directory variables common toolchains resolve their config from — Windows: `PATH`, `PATHEXT`, `SystemRoot`, `SystemDrive`, `COMSPEC`, `TEMP`, `TMP`, `USERPROFILE`, `APPDATA`, `LOCALAPPDATA`, `PROGRAMDATA`, `ALLUSERSPROFILE`, `USERNAME`, `HOMEDRIVE`, `HOMEPATH`, `NUMBER_OF_PROCESSORS`, `PROCESSOR_ARCHITECTURE`; Linux/macOS: `PATH`, `HOME`, `PWD`, `SHELL`, `TMPDIR`, `LANG`, `LC_ALL`, `TZ`, `USER`, `LOGNAME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, `XDG_STATE_HOME` (so tools like Unity, npm, dotnet, and pip work without extra config). Any other variable a job reads must be named here explicitly, or the step sees it unset. Agent credentials (`UNIFIED_TOKEN`, and the removed `UNIFIED_CACHE_KEY`/`UNIFIED_CACHE_SECRET`, kept as a defence) are dropped unconditionally even if named here — there is no way to expose them to a step. |
| `UNIFIED_AGENT_WORKSPACE_DIR` | Base directory for run workspaces (default: current directory at agent startup) |
| `UNIFIED_AGENT_DISABLE_NATIVE` | `true` disables native (host process) execution on the standard agent: `native` is not advertised and a native run that still arrives is failed (env equivalent of `--disable-native`; default `false`). An unparseable value is ignored. See [Disabling native execution](../operator-manual/agents.md#disabling-native-execution) |
| `UNIFIED_AGENT_FINALLY_TIMEOUT` | Go duration bounding each of a run's post-DAG cleanup phases: the [`spec.finally`](../user-guide/writing-jobs/approval-and-finally.md#finally-block-finally) pipeline, and each `post:`/`cache:` hook drain (env equivalent of `--finally-timeout`). Unset or non-positive → **10m**; an unparseable value here is ignored (leaving 10m), while an unparseable `--finally-timeout` flag or `finallyTimeout:` config key is a startup error. These phases deliberately survive run cancellation, which also discards the job-level `spec.timeoutMinutes` deadline — this is the ceiling that replaces it. Four phases carry it (each hook drain, the `finally` pipeline, and scope/claim-pod teardown), so the worst-case post-DAG time is **4 ×** this value. The k8s agent's equivalent is `finallyTimeout` / `UNIFIED_K8S_FINALLY_TIMEOUT`; the behaviour is identical on both agents because the cleanup phases run in the shared orchestration loop — with one difference in the arithmetic, not the semantics: the k8s agent adds a fifth window (its claim Pod is deleted or pooled after that loop returns), where the standard agent tears its claim pod down inside the fourth. |
| `UNIFIED_AGENT_LOG_LEVEL` | Log level: `debug`, `info` (default), `warn`, `error` |
| `UNIFIED_OBJECT_TRANSFER` | `direct` (default) or `controller`: how the host agent moves artifact and cache archives (env equivalent of `--object-transfer`, config key `objectTransfer`). See [Object transfer](../operator-manual/agents.md#object-transfer-objecttransfer) |
| `UNIFIED_CACHE_ENDPOINT`, `UNIFIED_CACHE_KEY`, `UNIFIED_CACHE_SECRET`, `UNIFIED_CACHE_BUCKET` | **Removed.** The agent refuses to start when any of them is set; caches use controller-issued URLs and need no agent configuration. See the [migration guide](../operator-manual/migrations/2026-11-20-run-scoped-object-access.md) |
| `UNIFIED_AGENT_POD_PULL_TIMEOUT` | Go duration bounding the host agent's image-pull step for an isolated claim pod (env equivalent of `--pod-pull-timeout`); default `30m`, a non-positive or unset value means the default. Host agent only |
| `UNIFIED_AGENT_POD_START_TIMEOUT` | Go duration bounding creating and starting the claim pod's containers after the pull (env equivalent of `--pod-start-timeout`); default `5m`, a non-positive or unset value means the default. Host agent only |
| `UNIFIED_AGENT_POOL_IDLE_TIMEOUT` | Go duration an idle pooled claim pod (`podTemplate.reuse: true`) is kept before it is removed (env equivalent of `--pool-idle-timeout`); default `30m`, `0` never evicts by age. Host agent only |
| `UNIFIED_AGENT_POOL_MAX_IDLE` | Maximum idle pooled claim pods (env equivalent of `--pool-max-idle`); default `4`, `0` disables pooling. Host agent only |
| `UNIFIED_AGENT_MIN_FREE_DISK` | Minimum free space required to keep claiming runs (env equivalent of `--min-free-disk`): a percentage of the filesystem (`1%`), a size (`10GiB`, `10Gi`, `500MB`) or a bare byte count (`5368709120`, the legacy form, same meaning as before). **Default `1%`**; `0` or `off` disables the check. Applies to the workspace filesystem **and** to each named volume. A malformed value is a startup error naming `UNIFIED_AGENT_MIN_FREE_DISK` (it used to be ignored). **Host agent only** — the k8s-agent has its own `minFreeDisk` field / `UNIFIED_K8S_MIN_FREE_DISK`. |
| `UNIFIED_AGENT_WORKSPACE_RETENTION_DAYS` | Age in days after which an inactive per-job workspace directory becomes eligible for removal by the opt-in workspace GC (env equivalent of `--workspace-retention-days`). `0` (default) disables the GC entirely. **Host agent only.** |

When no workspace directory is set by flag, environment variable, or config
file, the standard agent uses its startup working directory as an absolute
workspace base. It creates `.ucd-tools`, `working<N>`, and, when needed,
`detached` beneath that directory; it does not remove the base directory or
unrelated files directly beneath it. Set an explicit dedicated path when those
generated directories should be isolated. To preserve the pre-change location
after an upgrade, set `--workspace-dir ~/workspace` (or the equivalent
environment/config value). Existing workspace contents are not migrated.

Additionally, every step receives the following environment variables automatically:
- `UNIFIED_AGENT_OS` — the agent host OS (`linux`, `darwin`, or `windows`)
- `UNIFIED_WORKSPACE` — the absolute path of the run workspace as seen inside the step (the step's working directory); user `env:` may override it.
- `UNIFIED_VOLUME_<ALIAS>` — one per volume the job mounts with `spec.volumes`: the absolute path the step sees that volume at. `<ALIAS>` is the entry's `as` (or its single literal `name`) upper-cased with `-` as `_`, so `as: go-cache` gives `UNIFIED_VOLUME_GO_CACHE`. It is named by the alias and never by the volume the run was handed. It is not set for a step that runs in its own `runsIn.image` container, which does not have the volumes mounted. Variables cannot use this prefix.

### Agent Config File

```yaml
# unified-agent.yaml
server: https://unified-cd-controller.example.com
# allowInsecureHTTP: true   # accept http:// for a non-loopback host (credentials are sent unencrypted)
id: worker-01
credentialFile: /var/lib/unified-cd-agent/credentials.json
enrollmentTokenFile: /var/lib/unified-cd-agent/enrollment.token
# Cloud VM alternative to id/credentialFile/enrollmentTokenFile (cannot be combined with them):
# enrollmentProvider: gcp          # aws, gcp or azure
# enrollmentPolicy: gcp-ci
# enrollmentAudience: unified-cd
labels:
  - kind:linux
  - env:prod
exposeEnv:
  - HOME
  - PATH
  - GOPATH

# Controller behind an authenticating proxy (config file only; see "Agent headers and headerCommands" below):
# headers:
#   - "CF-Access-Client-Id: <id>.access"
#   - "CF-Access-Client-Secret: <secret>"
# headerCommands:
#   - header: Proxy-Authorization
#     command: ["gcloud", "auth", "print-identity-token", "--audiences=<IAP OAuth client ID>"]
#     prefix: "Bearer "
#     ttl: 10m
#     timeout: 10s

# objectTransfer: direct      # direct (default) or controller; see the agents guide
# cacheEndpoint/cacheKey/cacheSecret/cacheBucket were removed: setting any of them
# makes the agent refuse to start (see the migration guide).

maxConcurrent: 4
cleanWorkspace: false          # no longer has any effect (see --clean-workspace above); accepted so existing configs start
disableNative: false           # true = never run native (host process) jobs and do not advertise the native capability; default shown
workspaceDir: /data/unified-cd/workspace
drainTimeout: 60s
finallyTimeout: 10m            # ceiling on each post-DAG cleanup phase (spec.finally, and each post:/cache: drain); default shown
# pauseImage: busybox:1.36@sha256:<digest>            # claim pod pause container; left unset it keeps the shipped digest pin. Do not paste this without the digest: that would drop the pin on the one default image this project still pins
# runnerImage: ghcr.io/eirueimi/unified-cd-runner:<agent version> # default primary container; left unset it follows the agent's own version. Do not paste a literal tag: it would stop following the agent
podPullTimeout: 30m            # max time for the claim pod's image-pull step; default shown
podStartTimeout: 5m            # max time to create and start the claim pod's containers after the pull; default shown
poolIdleTimeout: 30m           # how long an idle pooled claim pod (podTemplate.reuse: true) is kept; default shown, 0 never evicts by age
poolMaxIdle: 4                 # max idle pooled claim pods; default shown, 0 disables pooling
minFreeDisk: "1%"              # stop claiming when free space on workspaceDir's filesystem (or a named volume's) drops below this. Forms: "1%" (default), "10GiB", 5368709120 (bytes); 0 or "off" disables
workspaceRetentionDays: 0      # >0 opts in to the periodic GC of workspace directories an agent crash left behind (0 = disabled, default)
logLevel: info

# Named volumes are not configured here: declare them on the controller with kind: AgentVolume.
# A "volumes:" key in this file makes the agent refuse to start; see "Agent volumes" below.
```

VM agents authenticate only via enrollment; there is no `token` config field.
On first start, a valid explicit enrollment token supplies the effective ID
before local credential discovery and writes the refresh credential to
`credentialFile`; later starts rotate that credential automatically. When
`credentialFile` is left unset (no flag, env, or config value), its default is
always `$HOME/.unified-cd/<agent-id>/credential.json`, and the directory is
owner-only. On a token-less, ID-less start, the agent discovers exactly one
ID-scoped default credential. Multiple candidates fail with `multiple default
agent credential files found; set --id or --credential-file`; use either flag
to select the intended credential. The former shared
`$HOME/.unified-cd/credential.json` location is ignored unless it is explicitly
configured with `--credential-file` (or the equivalent environment/config
value). A process never removes another ID's credential. Keep both files
owner-readable only and do not put either value in a command line. The
controller, not this file, is authoritative for labels (fixed at enrollment
time by an administrator). Capabilities are not configurable at all — the
agent auto-detects and self-reports them on every registration; see
[Capabilities and routing](../operator-manual/agents.md#capabilities-and-routing). See
[Migrating to ID-scoped agent credentials](../operator-manual/migrations/agent-id-scoped-credentials.md)
for the shared-path migration.

VM IDs used with the default credential path must contain only lowercase ASCII
letters, digits, `.`, `_`, or `-`, start and end with a letter or digit, and
must not use Windows reserved names such as `con` or `com1`. The agent also
rejects symbolic-link or Windows reparse-point redirection of the default
credential root or ID directory. An explicit `credentialFile` preserves
compatibility for a legacy credential whose embedded ID does not use this
portable syntax.

Start with config file:

```bash
./bin/unified-cd-agent -f unified-agent.yaml
```

`workspaceRetentionDays` is **host agent only** — the k8s-agent's job
workspaces are ephemeral pod `emptyDir`s, not host disk, so a directory GC does
not apply there. `minFreeDisk` exists on both agents with the same value forms
(the k8s-agent's version is described under [K8s Agent config
fields](#k8s-agent-config-fields)); this section describes the host agent's.

- **`minFreeDisk`** is a pre-claim disk check. It takes a **percentage of the
  filesystem** (`"1%"`), a **size** (`"10GiB"`, `"10Gi"`, `"500MB"`), a **bare
  byte count** (`5368709120`, the legacy form, unchanged in meaning), or `0` /
  `"off"` to disable it. **The default is `1%`, so the check is on unless you
  turn it off**; an explicit `0` is honoured and beats the environment variable
  and the default. A malformed value (`minFreeDisk: 1 percent`, or an
  unparseable `UNIFIED_AGENT_MIN_FREE_DISK` / `--min-free-disk`) fails startup
  with an error naming the source, rather than being silently ignored. It
  gates in two places:
    - **The workspace filesystem (`workspaceDir`) gates all claiming.** Below
      the threshold the agent stops claiming new runs on that slot and retries
      after a short backoff. It never deletes anything and never fails the run
      it would have claimed.
    - **Each named volume gates only the runs that mount it.** A volume whose
      filesystem is below the threshold is withheld from the claim, so a run
      that mounts it stays `Queued` for another agent (or until space is
      freed) while jobs that do not mount it are claimed as usual. Volume
      readings come from the agent's background sampler (every 15s), never
      from a measurement in the claim path.

  The check **fails open**: if the workspace cannot be measured (the call fails,
  or the filesystem reports a total size of 0) the agent logs `free disk space
  check failed, proceeding with claim` and claims anyway; a volume that has
  never been measured, or whose reading is stale, is not gated. An **absolute**
  threshold that is not smaller than a volume's total size can never be met, so
  that volume is not gated and the agent logs one WARN
  (`minFreeDisk is not smaller than the volume, so the volume is not gated`).
  **On a host agent the workspace filesystem has no such exemption**: an absolute value larger
  than its normal free space stops all claiming (a Kubernetes agent has no workspace gate).
  The threshold is an operational lever, not an error condition: pair it with
  disk-usage monitoring (see [Operations Guide: Monitoring
  Points](../operator-manual/operations.md#monitoring-points)). Metrics:
  `unifiedcd_agent_min_free_disk_bytes` publishes the **resolved** threshold in
  bytes (`0` means the check is disabled; the series is omitted while a
  percentage cannot yet be resolved because the workspace has not been
  measured), `unifiedcd_agent_claim_blocked_by_disk` is `1` while the workspace
  gate is declining work, and
  `unifiedcd_agent_volume_claim_blocked{agent,agent_name,volume}` is `1` per
  gated volume. See [Operations Guide: Watching agent disk
  headroom](../operator-manual/operations.md#watching-agent-disk-headroom) for
  how to choose a value, and the [migration
  note](../operator-manual/migrations/2026-10-23-disk-gating-defaults.md) for
  what changed from the old `0` (disabled) default.
- **`workspaceRetentionDays`** (days) opt-in-enables a periodic sweep (hourly,
  plus once at startup) that removes per-job workspace directories
  (`workspaceDir/working<slot>/<job>`) whose mtime is older than the
  retention window. `0` (default) disables the GC entirely. A workspace is
  emptied before and after every run, so this only reclaims what an agent
  crash left behind, and reclaiming it is an explicit opt-in. The sweep never removes
  `workspaceDir` itself, never removes a `working<slot>` directory itself,
  never touches a dot-prefixed sibling (e.g. the `.ucd-tools` shim directory),
  and never removes a directory belonging to a currently-active run (cross-
  checked against that agent process's live in-flight claims). A directory
  holding files the agent cannot delete itself is removed through a root
  cleanup container, like the per-run sweep. See
  [Operations Guide: Workspace and Claim-Container
  Hygiene](../operator-manual/operations.md#workspace-and-claim-container-hygiene) for when to
  enable it.

Both knobs follow the same [priority order](#priority-order) as every other
agent setting — flag > config file > environment variable — since the
resolved config-file/env value is used as the flag's own default (see
`internal/config/agent.go`'s `AgentEffective`); an explicit `--min-free-disk`
or `--workspace-retention-days` flag always wins.

### Agent headers and headerCommands

A controller behind an authenticating proxy (Google IAP, Cloudflare Access) needs a credential of
its own on every request. The host agent (`unified-cd-agent`) can add it with two settings that exist
**only in the config file** (no flag, no environment variable). The Kubernetes agent and the job-Pod
sidecar do not support them.

| Setting | Meaning |
|---|---|
| `headers` | List of `"Name: value"` strings sent on every request to the controller. Use it for static service tokens. |
| `headerCommands` | List of commands whose output becomes a header value, cached and re-run when it is about to expire. Same shape and rules as the [CLI's `headerCommands`](cli.md#header-commands): `header`, `command`, `prefix`, `ttl` (default `5m`), `timeout` (default `30s`). |

- Neither setting may use the names `Authorization`, `Host`, `Content-Length`, `Transfer-Encoding` or
  `Connection` (a static `Authorization` would replace the agent's own token). A name used in both
  `headers` and `headerCommands` takes the command's value.
- Values go only to the controller's host and port: never to presigned object-store URLs, cloud
  metadata servers or any other host. An identity provider on the controller's host and port would
  receive them too. They are not passed to job steps, but native (host-process) jobs run as the
  agent's OS user: such a job can read this config file, including static secrets such as
  `CF-Access-Client-Secret`, and can run the same command with the agent's credentials. Where that
  matters, use isolated or container jobs, or restrict the file's permissions.
- At startup the agent checks that each command's executable exists. If it does not, the agent
  refuses to start with `headerCommands[N] (Header): command "x" not found`.
- Identity resolution at startup has a 30 second budget. The first header command run counts against
  it only on a first enrollment (enrollment token) or cloud enrollment; with a persisted credential,
  startup makes no network call. Keep the command fast and set `timeout` well below 30s (for example
  `10s`). If it is too slow in those cases the agent exits, so run it under a supervisor (systemd, a
  service manager) that restarts it. A slow command later goes through the normal retry.
- Later, when a command fails, the agent treats it like an unreachable controller: normal
  retry and backoff, and the command runs again on the next attempt. After a 401 the command is
  re-run only if its value is older than 60 seconds, and the request is replayed once.
- stderr of a failing command is logged at WARN (about 2 KiB); stdout is never logged.

See [Controller behind an authenticating proxy](../operator-manual/authenticating-proxy.md).

### Agent volumes

A host agent has no `volumes` setting. Named volumes are declared on the controller with the
[`AgentVolume`](../user-guide/resources/agent-volume.md) resource, and each agent receives the set
that matches its labels in its heartbeat answer (the first heartbeat is sent immediately at startup).
The agent provisions each volume at `<workspaceDir>/volumes/<name>`; the controller's `spec.mode`,
`spec.size` and `spec.agentSelector` replace the former per-agent entries. A config file that still has
a top-level `volumes:` key (with entries, or an empty list) is refused at startup with:

```
agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)
```

Remove the key and apply an `AgentVolume` for each volume instead. See [Agent Labels and Routing:
Named volumes](../operator-manual/agents.md#named-volumes) and [Operations: Named-Volume
Hygiene](../operator-manual/operations.md#named-volume-hygiene).

### Job isolation notes

Every job is isolated by default (see [Job Isolation: `native` and the claim
pod](../user-guide/writing-jobs/isolation-and-containers.md#job-isolation-native-and-the-claim-pod)); the standard agent
needs a container runtime (docker, podman, or nerdctl) to run isolated jobs.

- **Rootless podman is the recommended runtime on Linux hosts.** It avoids
  root-owned files leaking into the bind-mounted workspace (the container's
  root maps to the agent's own user), so a job that runs as root needs no
  EPERM-fallback cleanup. It does not remove every ownership problem: a job
  that sets `securityContext.runAsUser` writes as a subordinate UID on the host,
  which the agent cannot remove, and the cleanup then relies on the same root
  fallback — see [Agent Labels and Routing: Workspace
  lifecycle](../operator-manual/agents.md#workspace-lifecycle).
- **On macOS/Windows, `--workspace-dir`/`workspaceDir` must live under a
  path your container runtime's file sharing exposes** — e.g. under
  `/Users` for Docker Desktop on macOS. A workspace root outside the
  runtime's shared paths fails to bind-mount into the claim pod.
- Apple's `container` CLI is **not auto-detected** and is not supported for
  isolated jobs (its runtime can't join another container's network
  namespace). Select it explicitly with `--container-runtime container` only
  for non-isolated `runsIn.image` steps; use docker or podman for isolated
  jobs.
- **A startup probe decides whether the agent can honour `securityContext`.**
  Once, after the runtime is detected and the `ucd-sh` shim is installed, the
  agent measures its runtime instead of consulting an allowlist. It creates a
  dot-prefixed directory under the workspace directory, starts the pause image
  twice (about two container starts), and checks:
    1. a helper started with `--user 0:0`, like the claim pod's pause
       container, really runs as uid 0;
    2. after the helper applies `fsGroup 54321` to the directory, a container
       started with `--user 54322:54323 --group-add 54321` really has that uid,
       gid and supplementary group;
    3. a file it creates there is owned `54322:54321` (setgid inheritance), and
       the directory keeps the setgid bit and group rwx.

  Everything the probe creates is removed afterwards (files owned by another
  UID go through the pinned cleanup image, see
  [Default images and the pause image digest](../operator-manual/operations.md#default-images-and-the-pause-image-digest);
  a directory an agent crash left behind is removed at the next start), and it is bounded by a
  90 second timeout (it also stops at once if the agent is told to shut down). A failed probe never stops the agent: it only leaves
  `securitycontext` out of the advertised capabilities, so jobs that set
  `securityContext` are not routed to this agent, and logs one WARN naming the
  failed check:
  `container runtime cannot honour securityContext (<reason>); jobs that set securityContext will not be routed to this agent`.
  There is no flag to override the result; fix the cause (for example move
  `--workspace-dir` to a filesystem that honours setgid, since a Windows or
  macOS file-sharing mount often does not) and restart the agent. The same run
  reads the user-namespace map of a rootless runtime: a `runAsUser`, `fsGroup`
  or similar ID above the highest mapped ID (typically 65536) fails the run at
  claim-pod start. Apple's `container` is never auto-detected and cannot pass
  the probe, so an agent using it never advertises `securitycontext`.
---

## K8s Agent

### K8s Agent Flags

```
unified-cd-k8s-agent [FLAGS]

  --config       string   Config file path (env: UNIFIED_K8S_CONFIG)
  --log-level    string   Log level: debug, info, warn, error (env: UNIFIED_K8S_LOG_LEVEL)
```

All agent settings live in the config file (`--config` / `UNIFIED_K8S_CONFIG`). The agent authenticates via the projected ServiceAccount token mounted by the Pod (workload enrollment); it does not need a Secret file.

Kubernetes workload enrollment requires an `https://` controller URL. The controller process itself does not terminate TLS, so production deployments must provide this URL through an Ingress, load balancer, or service-mesh TLS gateway. Plain HTTP is accepted only for loopback local development, or when the configuration explicitly sets `allowInsecureHTTP: true`; the latter is reserved for intentional development-only deployments such as the bundled `install.yaml`.

On Kubernetes the Helm chart renders the controller and k8s-agent config files from the `controller.config` and `agent.config` values, deep-merged over its defaults. The chart's [values reference](https://github.com/eirueimi/unified-cd/blob/main/charts/unified-cd/README.md#values) lists every key.

### K8s Agent Config File

```yaml
# k8s-agent-config.yaml
server: https://controller.example.invalid # replace with your TLS terminator URL
enrollmentPolicy: unified-cd-k8s-agents
serviceAccountTokenFile: /var/run/secrets/unified-cd-agent/token
labels:
  - kind:kubernetes

namespace: ci               # Kubernetes namespace for job Pods
maxConcurrent: 10           # max simultaneous Pods (0/unset -> 100; negative -> unlimited)
podStartTimeout: 5m         # max wait for a run Pod to reach Running before failing the run (default shown)
drainTimeout: 0             # max wait for in-flight runs to finish on shutdown; 0 = no agent-side cutoff (default shown), but the Pod's terminationGracePeriodSeconds still caps it
finallyTimeout: 10m         # ceiling on each post-DAG cleanup phase (spec.finally, and each post:/cache: drain) (default shown)

# Fallback image when no podTemplate is referenced. Bash-less/sh-less images
# (as here) work fine by default — steps exec via the injected ucd-sh shim,
# not a shell that has to exist in the image (see the podImage guidance
# under "K8s Agent config fields" below).
podImage: alpine:3.19

# Image the prepended init container runs to install the ucd-sh shim onto
# the shared /.ucd volume. Defaults to the k8s-agent's own image (below) at
# the tag matching the agent's version; override for air-gapped registries that
# mirror it under another name, or set a digest to pin it.
# shimImage: ghcr.io/eirueimi/unified-cd-k8s-agent:v0.7.0

# kubeconfig: /path/to/kubeconfig
# Omit to use InClusterConfig (when running inside the cluster)
# or ~/.kube/config (when running outside)

# Artifact-transfer sidecar injected into every job/scope Pod. The default is
# the tag matching the agent's version (shown for a v0.7.0 agent; :latest for a
# locally built agent). That tag is mutable: a registry compromise could run
# code in a sidecar that holds S3 credentials, on every Pod in the fleet. Set a
# digest here to close that (see kubernetes-integration.md, "Shim image: pin it
# in production", which covers every default image).
# Leave it unset to follow the agent. Do not paste a literal tag (for example
# :v0.7.0): it would pin the sidecar while the agent moves on, and the skew
# fails jobs with "flag provided but not defined: -exclude".
# sidecarImage: ghcr.io/eirueimi/unified-cd-artifact-sidecar:<agent version>

# How long an idle pooled job Pod is kept before it is evicted
# (Go duration, e.g. "10m"). Unset = idle pods are never evicted
# (pooling itself is controlled per job by podTemplate.reuse).
poolIdleTimeout: 10m

# Log level is a flag/env, not a config-file field: --log-level / UNIFIED_K8S_LOG_LEVEL

# Disk headroom (see "K8s Agent config fields"). minFreeDisk gates claims on the agent's
# volumes: "1%" (default), "10Gi", a byte count, or 0/"off". workspaceSizeLimit is unset by
# default; set it to cap each run's workspace emptyDir (a PodTemplate's spec.workspaceSizeLimit overrides it).
minFreeDisk: "1%"
# workspaceSizeLimit: 20Gi

# Named volumes are declared on the controller (kind: AgentVolume), not here; a "volumes:" key
# makes the agent refuse to start. Each delivered volume becomes a PVC named <agentName>.<volume>.
# agentName is required to provision them and must never change while the volumes hold data.
agentName: ci-main
# With agentName set, runs are durable by default (another agent of the same group can take over a lost agent's runs).
# durableRuns: false   # env: UNIFIED_K8S_DURABLE_RUNS

# What a job's OWN podTemplate content (an inline spec, an override patch) may put in the Pod.
# File-only (no environment variables). An absent block is the most restrictive policy: a job that
# names a ServiceAccount, hostPath, a Secret, a PVC, privileged: true, nodeName, ... is failed at claim
# time with "k8s: job pod policy: ...". A named kind: PodTemplate is checked by podTemplatePolicy below,
# not by this block. Names are listed one by one (no wildcards). See
# operator-manual/kubernetes-integration.md, "Job Pod field policy".
# jobPodPolicy:
#   allowServiceAccounts: []        # e.g. [deployer]
#   allowSecrets: []                # e.g. [db-password]
#   allowImagePullSecrets: []
#   allowPersistentVolumeClaims: [] # a job naming <agentName>.<volume> is refused even if listed
#   allowHostAccess: false          # hostPath, hostNetwork/hostPID/hostIPC, hostPort, probe hosts
#   allowPrivileged: false          # privileged, extra capabilities, procMount, sysctls, ...
#   allowUnconfinedProfiles: false  # seccomp / AppArmor Unconfined (rootless BuildKit)
#   allowNodeName: false
#   allowPodSpecFields: []          # e.g. [runtimeClassName, priorityClassName, hostAliases, dnsConfig]
#   allowVolumeTypes: []            # e.g. [nfs, csi, ephemeral]

# What a controller-declared PodTemplate (kind: PodTemplate) may put in the Pod. Same keys and the
# same most restrictive default as jobPodPolicy. The agent checks the whole template before it builds
# the Pod and fails the run with "k8s: pod template policy: ..." otherwise. A service account listed
# here is also added to the controller's object-store credential policy by the Helm chart, and can be
# used by every job author (any job may name any PodTemplate), so list only accounts every job
# author may use. Named pod templates are no longer configured in this file: a "podTemplates:" key
# makes the agent refuse to start (see
# operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md).
# podTemplatePolicy:
#   allowServiceAccounts: []        # e.g. [ci-deployer]
#   allowSecrets: []
#   allowImagePullSecrets: []
#   allowPersistentVolumeClaims: []
#   allowHostAccess: false
#   allowPrivileged: false
#   allowUnconfinedProfiles: false
#   allowNodeName: false
#   allowPodSpecFields: []
#   allowVolumeTypes: []
```

### K8s Agent config fields

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `server` | string | Yes | - | Controller base URL the agent claims runs from |
| `enrollmentPolicy` | string | Yes (secure mode) | - | Controller policy used to exchange the projected ServiceAccount token. The controller assigns the canonical agent ID and authorized labels. |
| `serviceAccountTokenFile` | string | No | `/var/run/secrets/unified-cd-agent/token` | Projected ServiceAccount token file. It is reread whenever the agent re-enrolls after access-token expiry. |
| `agentId` | string | No (runtime only) | - | Populated by the agent after enrollment from verified Kubernetes identity; not a config input. |
| `labels` | []string | No | — | Agent labels matched against a Job's `agentSelector` |
| `namespace` | string | No | `default` | Namespace the agent creates job/scope Pods in |
| `podImage` | string | No | `ghcr.io/eirueimi/unified-cd-runner:<agent version>` (`:latest` for a build with no release version) | Fallback job-container image when no `podTemplate` is referenced, and the image of the primary `job` container the agent injects when a `podTemplate` declares containers but none named `job`. The default is the runner image published with this agent's release; set a digest to pin it (see [kubernetes-integration.md](../operator-manual/kubernetes-integration.md#shim-image-pin-it-in-production)). Bash-less/sh-less images work (`alpine`, busybox-based) — steps exec via the injected `ucd-sh` shim by default, not a shell the image must provide. Truly empty images (`scratch`, distroless-static) work too: step env is applied by the injected `ucd-sh` shim (`ucd-sh env K=V... -- <command>`), not the image's `env` binary. See [Job Reference: Shell (`shell:`)](../user-guide/writing-jobs/steps.md#shell-shell). |
| `shimImage` | string | No | `ghcr.io/eirueimi/unified-cd-k8s-agent:<agent version>` (`:latest` for a build with no release version) | Image the prepended `ucd-shim` init container runs to install the `ucd-sh` shim onto the shared `/.ucd` `emptyDir`. Override for air-gapped registries mirroring the k8s-agent image under another name. **Like `sidecarImage` and `podImage`, the default is a version-derived tag, not a digest — in production set this to the digest of the k8s-agent image you actually deployed. See [kubernetes-integration.md](../operator-manual/kubernetes-integration.md#shim-image-pin-it-in-production).** |
| `sidecarImage` | string | No | `ghcr.io/eirueimi/unified-cd-artifact-sidecar:<agent version>` (`:latest` for a build with no release version) | Artifact-transfer sidecar image injected into every job/scope Pod. It must match the agent's release (binary exec protocol); the default does by construction, an override must be kept in step. Anonymously pullable, verified 2026-10-29 for v0.11.0 (`ghcr.io/eirueimi/unified-cd-artifact-sidecar:v0.11.0`, index digest `sha256:f4743442f9a0769a90c2fbe637b346cdd0c97c3f38799451809af4fb8960e7a8`): no registry credentials or `imagePullSecrets` are needed. Set a digest to pin it — see [Shim image: pin it in production](../operator-manual/kubernetes-integration.md#shim-image-pin-it-in-production) |
| `sidecarS3SecretName`, `sidecarS3SecretMode` | string | — | — | **Removed.** The artifact sidecar holds no store credentials: it asks the controller for presigned URLs with a projected ServiceAccount token (see [How the sidecar reaches the object store](../operator-manual/kubernetes-integration.md#how-the-sidecar-reaches-the-object-store)). Setting either key, in the file or through `UNIFIED_K8S_SIDECAR_S3_SECRET_NAME` / `UNIFIED_K8S_SIDECAR_S3_SECRET_MODE`, stops the agent at startup with `k8s-agent config: sidecarS3SecretName and sidecarS3SecretMode are no longer supported; ...` |
| `kubeconfig` | string | No | in-cluster / `~/.kube/config` | Path to a kubeconfig; omit to use `InClusterConfig` (in cluster) or `~/.kube/config` (out of cluster) |
| `maxConcurrent` | int | No | `100` | Max simultaneous job Pods, enforced by a semaphore around the claim loop. `0`/unset → `100`. A **negative** value (e.g. `-1`) → unlimited: no agent-side cap, bounded only by cluster scheduling/quota. A positive value is that exact concurrency bound. |
| `maxDetachedConcurrent` | int | No | `16` | Max simultaneous detached (`spec.detached`) runs, from a pool separate from `maxConcurrent`. `0`/unset → **16** (detached jobs are claimable out of the box); a **negative** value disables detached hosting on this agent; a positive value is the cap (env: `UNIFIED_K8S_MAX_DETACHED`). See [Detached runs](../user-guide/writing-jobs/templates-and-reuse.md#detached-runs-detached). |
| `podStartTimeout` | string | No | `5m` | Go duration bounding how long the agent waits for a run Pod to reach `Running` before failing the run. Env override: `UNIFIED_K8S_POD_START_TIMEOUT`. Prevents an unschedulable or `ImagePullBackOff` Pod (which under `RestartPolicy: Never` never transitions to `Failed` on its own) from wedging a run forever. Unset, unparseable, or non-positive values fall back to the default. The wait is also aborted early, without overriding the controller's status, if the run is already terminal at the controller (cancel/reap raced the Pod becoming ready). Unlike the host agent, which bounds the image pull separately with `podPullTimeout`, Kubernetes counts the image pull inside this single timeout. |
| `drainTimeout` | string | No | `0` (wait indefinitely) | Go duration bounding the graceful-shutdown drain window. Env override: `UNIFIED_K8S_DRAIN_TIMEOUT`. On SIGTERM/rollout the agent immediately stops claiming new runs but lets in-flight runs keep going — heartbeats keep beating during drain so a draining run isn't reaped as stuck — until either they finish or `drainTimeout` elapses, whichever comes first. `0`/unset sets no agent-side cutoff, but the Pod's `terminationGracePeriodSeconds` still applies: Kubernetes SIGKILLs the Pod when it ends (chart value `agent.terminationGracePeriodSeconds`, default 3600; Kubernetes' own default is 30s), so the effective cap is the smaller of the two. See [Kubernetes integration: Upgrading without failing runs](../operator-manual/kubernetes-integration.md#upgrading-without-failing-runs). Parity with the standard agent's `--drain-timeout`. |
| `finallyTimeout` | string | No | `10m` | Go duration bounding **each** of a run's post-DAG cleanup phases: the [`spec.finally`](../user-guide/writing-jobs/approval-and-finally.md#finally-block-finally) pipeline, and each `post:`/`cache:` hook drain. Env override: `UNIFIED_K8S_FINALLY_TIMEOUT`. Those phases deliberately keep running after a cancellation — that is what `finally:` is for — which also discards the job-level `spec.timeoutMinutes` deadline, so without this ceiling a cleanup step that never returns (most easily a `call:` waiting on a child run that will never be claimed) pinned the run and the agent's concurrency slot indefinitely. Unset or non-positive falls back to the default; "unbounded" is deliberately not expressible. An **unparseable** value is rejected at startup (`invalid config: finallyTimeout "10 minutes": …`) and the agent exits 1 — it does not fall back. It is a per-phase budget, not a shared total: four phases carry it inside the shared cleanup loop (each hook drain, the `finally` pipeline, and scope/Pod teardown), and this agent adds a fifth after that loop returns — the claim Pod's own deletion or return to the idle pool. So the worst-case post-DAG time here is **5 × this value**, 50m at the default; size a rollout's `terminationGracePeriodSeconds` against that, not against the standard agent's 4 × / 40m. Per-step `timeoutMinutes:` works inside `finally:` and remains the precise tool. Parity with the standard agent's `--finally-timeout`. |
| `poolIdleTimeout` | string | No | unset (never evicted) | Go duration an idle pooled Pod is kept before it is evicted (e.g. `10m`). Unset or `0` disables idle eviction only; Pods are still pooled for jobs with `podTemplate.reuse: true`. The default differs from the host agent's `poolIdleTimeout`, which is `30m` |
| `minFreeDisk` | string or int | No | `1%` | Minimum free space on each named volume's filesystem before the agent stops claiming runs that mount it: `"1%"`, `"10Gi"` / `"10GiB"`, a bare byte count, or `0` / `"off"` to disable. A volume is measured only by runs that mount it, so a reading older than 10 minutes no longer gates, so runs that mount the volume are let through until one of them measures it again (a run that starts while the volume is still low logs a warning in its run log, and the gate re-arms from that pre-run measurement); restarting the agent clears the readings, and each replica keeps its own. A malformed value fails startup. Env override: `UNIFIED_K8S_MIN_FREE_DISK`. See [Kubernetes Integration: Disk limits and headroom](../operator-manual/kubernetes-integration.md#disk-limits-and-headroom). The k8s-agent config loader ignores unknown keys, so a misspelled `minFreeDisk` silently leaves the default in place. |
| `workspaceSizeLimit` | string | No | unset | Kubernetes quantity (e.g. `10Gi`). When set, the agent sets `sizeLimit` on the workspace `emptyDir` and an `ephemeral-storage` **request** (no limit) on the `job` container, so the scheduler reserves the space and the kubelet evicts a run that exceeds it instead of letting it fill the node. Applied only when the workspace is an `emptyDir` and nothing in the pod template already sets `ephemeral-storage`. Scope pods get the global value. Overridable per template with a PodTemplate's `spec.workspaceSizeLimit`; a template value the agent cannot parse (apply-time validation normally rejects it) falls back to this global value with a warning, so the run is never left uncapped. Env override: `UNIFIED_K8S_WORKSPACE_SIZE_LIMIT`. Unset by default because a limit that is too small kills legitimate runs; the agent logs an INFO at startup while it is unset. |
| `podTemplates` | — | — | — | **Removed.** Named pod templates are `kind: PodTemplate` resources on the controller (see [PodTemplate](../user-guide/resources/pod-template.md)). A `podTemplates:` key (with entries, an empty map, or bare) is refused at startup with `k8s agent config: "podTemplates" is no longer supported; declare pod templates on the controller with kind: PodTemplate (see docs/operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md)`. See the [migration guide](../operator-manual/migrations/2026-12-09-controller-declared-pod-templates.md) |
| `podTemplatePolicy` | map | No | absent = most restrictive | Which Pod fields a controller-declared [`PodTemplate`](../user-guide/resources/pod-template.md) may use on this agent. The keys, the validation and the file-only rule are those of `jobPodPolicy`. The agent checks the whole template (the snapshot the controller sends with the run) before it builds the Pod. A refused run fails with `k8s: pod template policy: ...`. The Helm chart adds the service accounts listed in `allowServiceAccounts` to the controller's object-store credential policy. A service account listed there can be used by every job author, because any job may name any PodTemplate. See [Pod template policy](../operator-manual/kubernetes-integration.md#pod-template-policy) |
| `jobPodPolicy` | map | No | absent = most restrictive | Which Pod fields a **job's own** `podTemplate` content (an inline `spec`, an `override` patch) may use on this agent. Keys: `allowServiceAccounts`, `allowSecrets`, `allowImagePullSecrets`, `allowPersistentVolumeClaims` (lists of object names, no wildcards), `allowHostAccess`, `allowPrivileged`, `allowUnconfinedProfiles`, `allowNodeName` (booleans), `allowPodSpecFields`, `allowVolumeTypes` (lists of opt-in field/type names; `hostAliases`, `dnsPolicy` and `dnsConfig` are opt-in PodSpec fields because they also steer the artifact sidecar's connections). **File-only: there are no environment variables.** An absent block denies every category. The agent refuses to start on an unknown key under `jobPodPolicy`, a name that is not a valid object name (or contains `*`), or an `allowPodSpecFields` / `allowVolumeTypes` entry that is always allowed, belongs to a category, or is not a known opt-in. A refused run fails with `k8s: job pod policy: ...`; that includes a job that mounts one of the agent's named-volume claims (`<agentName>.<volume>`) directly, even if `allowPersistentVolumeClaims` lists it (checked against the volumes the controller delivered, at claim time). A job-supplied workspace or absolute volume `mountPath` over a system directory (`/usr`, `/etc`, `/usr/local/bin`, ...) is refused whatever this block says. See [Job Pod field policy](../operator-manual/kubernetes-integration.md#job-pod-field-policy) |
| `agentName` | string | Yes, to provision AgentVolumes | — | Stable name that prefixes this agent's volume PVCs (`<agentName>.<volume>`). A DNS label (lower-case letters, digits, `-`). Without it every delivered volume is reported not ready. **Do not change it while the volumes hold data**: a new name provisions new, empty PVCs and leaves the old ones behind. It is not the agent ID, which the controller assigns per Pod (`k8s:<cluster>:<namespace>:<pod UID>`) and so changes on every restart. Replicas that share one config share one set of PVCs. It is also the **takeover group** of durable runs (see `durableRuns`): replicas that share one `agentName` (and cluster and namespace) can take over each other's runs, so an agent without it is not durable. The Helm chart sets `unified-cd-k8s-agent` by default. |
| `durableRuns` | bool | No | `true` | Journal every run so that another agent of the same takeover group can take it over when this agent is lost (restart, eviction, node failure) instead of the run failing. Needs `agentName`; without it the agent does not advertise the `durable` capability and its runs behave as non-durable runs. Set `false` to turn it off. Env override: `UNIFIED_K8S_DURABLE_RUNS` (`true` or `false`; anything else fails startup). Runs claimed while it is off, or before an upgrade, stay non-durable. |
| `volumes` | — | — | — | **Removed.** Named volumes are `kind: AgentVolume` resources on the controller, delivered to the agent in each heartbeat answer. A `volumes:` key (with entries, an empty list, or bare) is refused at startup with `k8s agent config: "volumes" is no longer supported; declare volumes on the controller with kind: AgentVolume (see docs/operator-manual/migrations/2026-11-18-controller-declared-volumes.md)`. For each delivered volume the agent creates the PVC if missing (existing ones are used as they are, never resized), applies `reclaimPolicy` (with `Delete`, the PVC is deleted once the volume has been out of the set for 10 minutes and no Pod or lock holds it), and a `shared` volume cannot be mounted at the workspace root. An `exclusive` volume is held by one run at a time across all replicas: the run writes its ID to the PVC's `unified-cd/volume-held-by` annotation before its Pod is created and clears it when the Pod has been deleted (a lock whose run has no live Pod is taken over after two minutes). A run waiting for a held volume fails with `the agent is draining` if the agent starts draining. See [Kubernetes integration: Named volumes](../operator-manual/kubernetes-integration.md#named-volumes). |

The default agent Deployment projects a ServiceAccount token with audience `unified-cd-agent-enrollment` and mounts it read-only at `/var/run/secrets/unified-cd-agent`. Do not add a token Secret to that Deployment.

`UNIFIED_K8S_POD_START_TIMEOUT`, `UNIFIED_K8S_DRAIN_TIMEOUT`,
`UNIFIED_K8S_FINALLY_TIMEOUT`, `UNIFIED_K8S_MIN_FREE_DISK`,
`UNIFIED_K8S_WORKSPACE_SIZE_LIMIT` and `UNIFIED_K8S_DURABLE_RUNS` override their config fields.

### Pod templates

Named pod templates are not configured in the agent file. Declare them on the controller as
[`kind: PodTemplate`](../user-guide/resources/pod-template.md) resources (`spec.workspace.mountPath`,
`spec.workspaceSizeLimit`, `spec.template`); the controller sends the template to the agent with each run.
The content a PodTemplate supplies is checked by [`podTemplatePolicy`](#k8s-agent-config-fields), and
the content a **job** supplies in its own `podTemplate` (an inline `spec`, an `override` patch) is filtered by
[`jobPodPolicy`](#k8s-agent-config-fields). The shipped `ci` namespace also enforces Pod Security
`baseline`, which applies to template Pods too.

The workspace is always an `emptyDir`: empty when the run starts, discarded with the Pod. The
former `pvc` block under `workspace` (a persistent claim, or a per-Pod ephemeral one) has
been **removed**; an agent config that still carries it does not start. Persistence now comes from
the controller-declared [`AgentVolume`](../operator-manual/kubernetes-integration.md#named-volumes)s mounted by a job's `spec.volumes`. See the
[migration guide](../operator-manual/migrations/2026-10-20-named-volumes.md).

A job's `podTemplate.workspace.mountPath` takes effect on the Kubernetes agent whether the
`podTemplate` names a template (`name`), carries a `spec`, or sets nothing else: a `podTemplate` with
only `workspace.mountPath` gets the agent's default Pod with the workspace mounted there, the same as on
the standard agent. A job's value overrides a named PodTemplate's.

The primary `job` container always receives `["/.ucd/ucd-sh", "pause"]` as
its keep-alive command (previously `["sleep", "infinity"]`), unconditionally
overriding any `command`/`args` a `podTemplate` set on it — a Go-implemented
keep-alive that needs no `sleep` binary in the image, reaps zombie children
as PID 1, and exits promptly on SIGTERM. Sidecars are left untouched: a
sidecar with its own `command`/`args` (or none at all, relying on the
image's own entrypoint — e.g. a `mysql`/`redis` service container) runs
exactly as declared; only the primary container's injection is
unconditional. Every container in the Pod also gets `/.ucd` mounted
read-only, carrying the `ucd-sh` binary installed by a prepended
`ucd-shim` init container — see [Kubernetes Integration: `/.ucd` shim
injection](../operator-manual/kubernetes-integration.md#ucd-shim-injection).

---

## Priority Order

For all components, configuration is resolved in this order (highest priority first):

```
CLI flags  >  config file  >  environment variables
```

Examples:
- `--server https://override.example.com` overrides `UNIFIED_SERVER`
- `UNIFIED_SERVER=https://env.example.com` overrides the `server:` value in the config file
- The config file value is the lowest-priority fallback

---

## Minimum Production Setup

### Controller

```bash
unified-cli keygen --out /etc/unified-cd/kek

UNIFIED_DB_DSN="postgres://user:pass@postgres-ha:5432/unified?sslmode=require" \
UNIFIED_INITIAL_ADMIN_TOKEN="uci_$(openssl rand -hex 20)" \
UNIFIED_CONTROLLER_KEY_FILE="/etc/unified-cd/kek" \
UNIFIED_S3_ENDPOINT="s3.amazonaws.com" \
UNIFIED_S3_BUCKET="my-unified-cd" \
UNIFIED_S3_KEY="AKIAIOSFODNN7EXAMPLE" \
UNIFIED_S3_SECRET="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" \
./bin/unified-cd-controller --addr :8080
```

### Agent

```bash
# The agent ID is adopted from the enrollment token (set UNIFIED_AGENT_ID only
# to assert a specific ID — it must then equal the token's --agent-id).
UNIFIED_SERVER="https://controller.example.invalid" \
UNIFIED_AGENT_LABELS="kind:linux,env:prod" \
UNIFIED_AGENT_CREDENTIAL_FILE="/var/lib/unified-cd-agent/credentials.json" \
UNIFIED_AGENT_ENROLLMENT_TOKEN_FILE="/var/lib/unified-cd-agent/enrollment.token" \
./bin/unified-cd-agent --max-concurrent 4
```

Create the private enrollment-token file with `unified-cli agent enrollment
create` before starting the VM agent. Production requires HTTPS; the
repository-root Compose files are development-only.

A VM on AWS, GCP or Azure can skip the token and enroll with its cloud identity
(each provider was verified only against simulated responses in this release).
The three settings are required together and exclude `UNIFIED_AGENT_ID`, the
credential file and the enrollment token; the agent ID comes from the verified
identity and no credential is written to disk:

```bash
UNIFIED_SERVER="https://controller.example.invalid" \
UNIFIED_AGENT_LABELS="kind:linux" \
UNIFIED_AGENT_ENROLLMENT_PROVIDER="gcp" \
UNIFIED_AGENT_ENROLLMENT_POLICY="gcp-ci" \
UNIFIED_AGENT_ENROLLMENT_AUDIENCE="unified-cd" \
./bin/unified-cd-agent
```

Metadata requests bypass `HTTP_PROXY`, follow no redirects and time out after 5
seconds. Startup errors and the per-provider setup (policy, IAM role, service
account, managed identity) are in [Cloud VM
enrollment](../operator-manual/agents.md#cloud-vm-enrollment-aws-gcp-azure).
