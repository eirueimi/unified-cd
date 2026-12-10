# Header commands: reaching a controller behind an authenticating proxy

Status: draft for owner review (2026-12-10).

## Intent

Some operators put the controller behind an authenticating proxy, such as Google
Cloud IAP or Cloudflare Access. The proxy checks every request for a credential
of its own, which is usually a short-lived bearer token (a Google ID token
expires after about an hour).

Two clients cannot reach such a controller today:

- The CLI can add extra headers (`headers` in the config file,
  `$UNIFIED_HEADER`, `-H`). The values are fixed, so the user has to paste in a
  fresh token before every session and again whenever it expires.
- The host agent cannot add extra headers at all.

The goal is that both clients get the proxy credential themselves. The operator
configures a command that prints a token (for example
`gcloud auth print-identity-token ...`). The client runs it, sends the output as
a header to the controller only, caches it until it is about to expire, and runs
the command again when needed.

## Goals

- A `headerCommands` setting in the CLI config file and in the host agent config
  file, with the same shape in both.
- Each command produces the value of one header.
- The value is cached:
  - until shortly before the JWT `exp` when the output is a JWT;
  - otherwise for `ttl`.
- After a 401 the cache is dropped and the command runs again, once.
- Header-command values go only to the controller's host and port, the same
  scope as #279. They never go to the identity provider, to presigned
  object-store URLs, or to cloud metadata servers.
- The host agent also accepts the static `headers` list, for parity with the
  CLI. This covers static service tokens, such as Cloudflare Access
  `CF-Access-Client-Id` / `CF-Access-Client-Secret`.
  - Same shape as the CLI: a YAML list of `"Name: value"` strings, in the
    config file only (no flag or environment variable).
  - The same reserved-name rule as `headerCommands` applies (no
    `Authorization`, `Host`, and so on), because a static `Authorization`
    would overwrite the agent token.
  - The CLI's existing static `headers` keep their current rules; no new
    validation is added there.
- `login` (device, browser and token-prompt flows) uses the header commands, so
  logging in through IAP works.

## Non-goals

- The Kubernetes agent and the job-Pod sidecar. They reach the controller
  through in-cluster Service URLs. They can be added later on the same code.
- Built-in support for particular proxies (a Google IAP OAuth flow, AWS ALB
  session cookies). Each proxy is reached through a command the operator
  chooses.
- Client certificates (mTLS). If one is needed later, it becomes a separate
  setting (for example `clientCertCommand`). This setting does not change for it.
- Command-line flags or environment variables for `headerCommands`. They are
  configured in YAML only, so the client never has to parse a shell-quoted
  command line.
- AWS ALB `authenticate-oidc`. It is a browser-cookie flow, so a client cannot
  present a bearer token to it. The docs point operators to excluding `/api/*`
  from the ALB OIDC rule (unified-cd has its own authentication), or to an ALB
  JWT-verification rule if their ALB supports one.

## Anti-goals

- A header-command value must never leak: not into logs, audit details, error
  messages, job step environments, or requests to any host other than the
  controller.
- It must not break existing configurations. With no `headerCommands`,
  behaviour stays byte-for-byte as today.
- It must not run the command on every request, and it must not loop on
  repeated 401s.

## Approaches considered

1. **The command prints the header value** (chosen). Tools such as `gcloud`
   and `cloudflared access token` print a bare token, so they work without a
   wrapper. The client works out the expiry from the JWT `exp`, or from `ttl`
   when the output is not a JWT. One header comes from each entry; for several
   headers, list several entries.
2. **The command prints JSON** with headers and an expiry, as kubectl exec
   plugins do. It can return several headers and an exact expiry, and could
   later be extended to certificates. Rejected, because every common tool would
   need a wrapper script that decodes the JWT itself, once for sh and once for
   PowerShell.
3. **Built-in provider code for each proxy.** Rejected, because it would chase
   every vendor's authentication scheme.

The owner chose approach 1, with the Kubernetes agent and sidecar out of scope
(option B).

## Configuration

CLI config file (`~/.config/unified-cd/config.yaml`, or wherever `--config`
points) and host agent config file (`unified-agent.yaml`, `-f`):

```yaml
headerCommands:
  - header: Proxy-Authorization
    command: ["gcloud", "auth", "print-identity-token", "--audiences=<IAP OAuth client ID>"]
    prefix: "Bearer "      # optional, prepended to the output
    ttl: 10m               # optional; used when the output is not a JWT
    timeout: 30s           # optional, default 30s
```

Validation happens at load time. Any failure is a startup or config error.

- `header`:
  - Required, and must be a valid HTTP header name.
  - Must not be `Authorization`, because unified-cd's own token uses it, nor
    `Host`, `Content-Length`, `Transfer-Encoding` or `Connection`.
  - Must not repeat in another `headerCommands` entry.
  - If it matches a static `headers` entry, the command wins.
- `command`:
  - Required and non-empty.
  - Executed directly with its arguments. There is no shell; an operator who
    wants a shell writes `["sh", "-c", "..."]` themselves.
- `ttl`: default 5m. must not be negative; 0 or unset uses the default.
- `timeout`: default 30s. must not be negative; 0 or unset uses the default.

## Behaviour

### When the command runs

- The command runs lazily: on the first request to the controller host:port
  that needs the value, never at process start. `--help`, `version` and
  offline commands therefore never run it.
- For `login`, the scope is the login target (`--server`, #279), so the first
  oidc-config request runs it.
- An identity provider or relay on the same host:port as the controller
  receives the values too. host:port is the scope by design, and the docs say
  so.

### Running the command

- **Process:**
  - No shell is used.
  - The working directory is unchanged.
  - The environment is inherited.
  - stdin is closed for the agent and inherited for the CLI, so `gcloud` can
    prompt on a terminal.
- **stdout:**
  - Trimmed of surrounding whitespace.
  - Must be non-empty and contain no CR, LF or NUL, so that a value cannot
    inject another header.
  - The header value is `prefix + output`.
- **stderr:**
  - CLI: passed through to the user's stderr.
  - Agent: logged at WARN only when the command fails, truncated to about 2 KiB.
  - stdout is never logged.
- **Failure** (non-zero exit, timeout, invalid output):
  - The request fails with an error that names the header and the command's
    first word only, never its output.
  - The CLI exits non-zero.
  - The agent treats it like an unreachable controller: its normal
    retry/backoff runs and the next attempt runs the command again.
  - The builder checks that every agent path to the controller already
    retries transport errors, and adds bounded backoff where one does not.
    The paths are enrollment, credential refresh, claim/long-poll, log and
    status pushes, and object transfer.
  - Exception: if the executable cannot be found at all
    (`exec.ErrNotFound`), the agent fails at startup with a clear error,
    because retrying cannot fix it. It checks this with `exec.LookPath` when it
    loads the config, without running the command.

### Cache and expiry

- One cache entry per `headerCommands` entry, shared by all requests in the
  process.
- Concurrent requests that need a refresh share one run of the command
  (single-flight).
- Expiry:
  - If the output parses as a JWT (three base64url segments, with a numeric
    `exp` in the payload), the entry expires at `exp - 5m`. If that time is
    already past, it expires at `exp - 10s`.
  - The JWT is not verified; it is decoded only to read `exp`.
  - Otherwise the entry expires at `now + ttl`.
  - Floor: whatever the JWT says, an entry is kept for at least 30s, so a
    token issued close to its expiry cannot make the command run on every
    request.
- The CLI caches in memory only, per process; no token is written to disk. A
  single CLI command therefore runs each header command at most once in normal
  use.

### Scope

- Values are added only to requests whose host and port match the controller
  URL, using the port-aware matching from #279.
- CLI: this is the existing `headerRoundTripper`, extended to take command
  values as well as static ones. Static and command values share one scope.
- Agent:
  - A new transport with the same matching wraps every HTTP client that talks
    to the controller: the API client, credential refresh, cloud-credential
    exchange, and the controller-proxied object path in `objtransfer`.
  - It does not wrap the cloud metadata-server client in `cloud_proof.go`, and
    it does not wrap presigned object-store requests.
  - Because the transport checks the host anyway, wrapping a client that also
    talks to other hosts is safe.

### 401 handling

A proxy's 401 cannot be told apart from unified-cd's own 401 (a revoked PAT,
or an expired login or agent token). The rules therefore limit the cost instead
of guessing where the 401 came from.

- When a response to the controller host is 401 and the request carried a
  header-command value, that entry is invalidated.
- The request is replayed once with fresh values, only when it is safe to
  resend:
  - the body is replayable (no body, or `GetBody` is set);
  - the request is not already a replay.
- A second 401 is returned to the caller as is.
- The command runs again after a 401 only if the cached value is older than
  60s. A fresher value is assumed good, and the 401 is passed up unchanged. A
  revoked unified-cd token therefore costs at most one command run per minute,
  not one per request.
- Layering:
  - The header layer sits below the existing token layers: the CLI's
    `renewingTransport`, and in the agent the `client.go` GET retry and
    `objtransfer.OnUnauthorized`.
  - Each layer may replay at most once, and the upper layers keep their
    current behaviour. In the worst case one call sends four requests: a
    header replay inside each of the two upper attempts.
  - This is acceptable. The builder adds a test that pins the bound.

### Job isolation (agent)

- Header-command values and the `headerCommands` config are never exposed to
  job steps.
- The command runs in the agent process, not in a job's environment.

## Documentation

- `docs/reference/cli.md`: `headerCommands` in the config-file section; the
  login section says header commands apply to login.
- `docs/reference/configuration.md` (agent config): `headers` and
  `headerCommands`.
- A new operator page, "Controller behind an authenticating proxy"
  (`docs/operator-manual/`):
  - Google IAP: `Proxy-Authorization`, ID token audience, service account or
    impersonation. Before writing, verify against Google's docs whether
    `gcloud auth print-identity-token --audiences` works for user accounts.
  - Cloudflare Access: static service-token headers, or
    `cloudflared access token`.
  - AWS ALB: why `authenticate-oidc` cannot work for clients, and the
    alternatives.
  - The security notes: config files hold commands that mint credentials, and
    values never leave the controller host.
- Link the new page from the reverse-proxy page and the mkdocs nav.

## State and wiring

- The cache and single-flight state belong to the transport instance built
  from a loaded config, not to package globals. Tests build their own
  instances. The CLI still installs its transport on `http.DefaultClient` once
  per process, as today.
- Agent:
  - `main.go` currently passes a nil HTTP client to
    `NewClientWithTokenSource`. The builder injects the wrapped client there,
    and into every other client that talks to the controller, listing them in
    the plan.
  - `cmd/unified-sidecar` and the Kubernetes agent stay untouched.

## Left to the builder

- Package layout. A small shared package (for example `internal/headercmd`)
  used by both the CLI and the agent is suggested.
- Exact log wording and error messages, within the anti-goals above.
- How the agent config loader merges `headers` and `headerCommands` with the
  existing precedence (flags > env > file).
- Test design. It must at least cover:
  - JWT `exp` and `ttl` expiry;
  - single-flight;
  - 401 invalidate-and-replay-once;
  - scope (controller host:port only; never the IdP, presigned URLs or
    metadata);
  - output validation (CR/LF, empty);
  - command timeout;
  - the value never appearing in logs or errors.
