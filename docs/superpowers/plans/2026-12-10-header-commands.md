# Header Commands Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The CLI and the host agent run operator-configured commands that mint
proxy credentials (for example a Google IAP ID token), cache them, and send
them as headers to the controller's host:port only.

**Architecture:**
- A new package `internal/headercmd` owns three things:
  - the config types and their validation;
  - a cached, single-flight `Source` per command;
  - a host:port-scoped `Transport` that adds static and command headers and
    replays once after a 401.
- The CLI's existing `headerRoundTripper` is replaced by this transport.
- The host agent builds one wrapped `http.Client` per controller client and
  injects it.

**Tech Stack:**
- Go, stdlib `net/http` and `os/exec`.
- `gopkg.in/yaml.v3`, which already decodes `time.Duration` from strings like
  `10m`.
- `golang.org/x/sync/singleflight` only if it is already in `go.mod`;
  otherwise a mutex-guarded in-flight call.

**Spec:** `docs/superpowers/specs/2026-12-10-header-commands-design.md`

## Global Constraints

- YAML key `headerCommands`, a list of entries with these fields:

  | Field | Type | Required | Default |
  |---|---|---|---|
  | `header` | string | yes | — |
  | `command` | []string | yes | — |
  | `prefix` | string | no | — |
  | `ttl` | duration | no | 5m |
  | `timeout` | duration | no | 30s |

  The same shape is used in the CLI config file and the host agent config file.
- Reserved header names, rejected case-insensitively:
  - `Authorization`, `Host`, `Content-Length`, `Transfer-Encoding`,
    `Connection`.
  - This applies to `headerCommands` (CLI and agent) and to the agent's static
    `headers`.
  - The CLI's static `headers` keep their current rules.
- Within one config, a `header` value appears at most once in
  `headerCommands`. A command header overrides a static header with the same
  name.
- The command runs directly, with no shell. The process environment is
  inherited.
  - CLI: stdin is inherited and stderr is passed through.
  - Agent: stdin is closed, and stderr is captured. It is logged at WARN only
    on failure, truncated to 2048 bytes.
- Output handling:
  - stdout is trimmed with `strings.TrimSpace`.
  - It must be non-empty and contain no `\r`, `\n` or `\x00`.
  - The header value is `prefix + output`.
- Expiry:
  - JWT output (three base64url segments and a numeric `exp`): expires at
    `exp - 5m`. If that is already in the past, it expires at `exp - 10s`.
  - Otherwise: `now + ttl`.
  - Floor: an entry is always kept for at least 30s.
- 401 handling:
  - Re-run only if the cached value is older than 60s.
  - Replay at most once, and only if the body is replayable (`req.Body == nil`
    or `req.GetBody != nil`).
- Laziness: never run a command at process start; run it on the first request
  that needs it.
- Scope:
  - Only requests whose host:port matches the controller URL get the headers.
  - A URL without a port means 443 for `https` and 80 otherwise. This is the
    port-aware matching from #279.
- Errors name the header and `command[0]` only, never stdout.
- A value never appears in logs, errors, audit or job environments.
- No `headerCommands` (and no agent `headers`) means behaviour is identical to
  today.
- The agent fails at startup if `exec.LookPath(command[0])` fails. All other
  command failures go through the normal retry.
- Out of scope: the Kubernetes agent, `cmd/unified-sidecar`, flags and
  environment variables for header commands.
- Repository rules: English only; commit identity and trailers as in the
  session's common constraints.

## Review Focus

1. A command that hangs (for example `gcloud` waiting on a prompt with stdin
   closed) must time out at `timeout`, not block the agent forever. Pinned by
   `TestSource_Timeout` (Task 1).
2. A redirect from the controller to another host, such as a presigned
   object-store URL or the IdP, must not carry the header on the redirected
   request. Pinned by `TestTransport_RedirectToOtherHostDropsHeader`
   (Task 2).
3. A revoked unified-cd token (401 every time) must not run the command per
   request. Pinned by `TestTransport_401WithFreshValuePassesThrough`
   (Task 2).
4. Concurrent agent requests at expiry must run the command once. Pinned by
   `TestSource_SingleFlight` (Task 1).
5. A command whose output has a trailing newline (every CLI tool) works, and
   one that prints two lines is rejected. Pinned by
   `TestSource_OutputValidation` (Task 1).

---

### Task 1: `internal/headercmd` — config, validation, cached Source

**Files:**
- Create: `internal/headercmd/config.go`, `internal/headercmd/source.go`,
  `internal/headercmd/jwt.go`
- Test: `internal/headercmd/config_test.go`,
  `internal/headercmd/source_test.go`

**Interfaces:**
- Produces:
  - `type Command struct { Header string \`yaml:"header"\`; Command []string \`yaml:"command"\`; Prefix string \`yaml:"prefix"\`; TTL time.Duration \`yaml:"ttl"\`; Timeout time.Duration \`yaml:"timeout"\` }`
  - `func Validate(cmds []Command) error`. It checks header-name validity
    (`httpguts.ValidHeaderFieldName` if `golang.org/x/net` is in `go.mod`,
    otherwise an RFC 7230 token check), reserved names, duplicates, a non-empty
    `Command`, and non-negative `TTL`/`Timeout`.
  - `func ValidateStaticName(name string) error`. It applies only the
    reserved-name check; the agent uses it for its static headers.
  - `type RunFunc func(ctx context.Context, argv []string) (stdout []byte, err error)`
  - `type Options struct { Run RunFunc; Now func() time.Time; Stdin io.Reader; Stderr io.Writer; Logger *slog.Logger }`.
    A zero value means `os/exec`, `time.Now`, closed stdin, discarded stderr
    and no logger.
  - `func NewSource(c Command, opt Options) *Source`
  - `func (s *Source) Value(ctx context.Context) (string, error)`. It returns
    the cached value or runs the command (single-flight).
  - `func (s *Source) InvalidateIfOlder(age time.Duration) bool`. It drops the
    cache and returns true only if the cached value was fetched more than
    `age` ago.
  - `func (s *Source) Header() string` (canonical form).
- Defaults: `TTL` 0 means 5m and `Timeout` 0 means 30s, applied in
  `NewSource`.

- [ ] **Step 1: Write the failing tests**
  - `TestValidate`, table-driven:
    - `Authorization`, `host` (case-insensitive), an empty command, a
      duplicate header and an invalid name `"Bad Header"` → error.
    - `Proxy-Authorization` with `["gcloud","x"]` → nil.
  - `TestSource_JWTExpiry`, with fake `Now` and `Run`:
    - Output is a JWT with `exp = now+1h`. A second `Value` at `now+54m` does
      not re-run; at `now+56m` it re-runs.
    - Output has `exp = now+2m`. The entry stays until `exp-10s`, but at least
      30s.
    - `exp = now+5s` → kept for 30s (the floor).
  - `TestSource_TTL`: non-JWT output with `TTL` 10m. It re-runs after 10m and
    not before.
  - `TestSource_SingleFlight`: 20 goroutines call `Value` while `Run` blocks
    on a channel. `Run` is called once.
  - `TestSource_OutputValidation`:
    - `"tok\n"` → `prefix+"tok"`.
    - `""`, `"a\nb"` and `"a\x00"` → error.
    - The error string contains neither the output nor `a\nb`, but contains
      the header name.
  - `TestSource_Timeout`: real exec of a sleeping helper (`os.Args[0]` re-exec
    test-helper pattern) with `Timeout` 200ms. `Value` returns an error within
    2s.
  - `TestSource_InvalidateIfOlder`:
    - A value fetched 30s ago → `InvalidateIfOlder(60s)` returns false and the
      cache is kept.
    - Fetched 61s ago → returns true and the next `Value` re-runs.

- [ ] **Step 2: Run and confirm they fail**

  `go test ./internal/headercmd/` → FAIL (package does not exist).

- [ ] **Step 3: Implement**
  - The default runner uses `exec.CommandContext` with a
    `context.WithTimeout` of `Timeout`. Set `cmd.WaitDelay` so that a child
    holding stdout open cannot block past the timeout.
  - The agent's logger receives stderr, truncated to 2048 bytes, only on
    failure.
  - `jwt.go`: `func jwtExpiry(tok string) (time.Time, bool)`. It
    base64url-decodes segment 2 with `RawURLEncoding`, tolerating padding, and
    reads a numeric `exp`.

- [ ] **Step 4: Run the tests and confirm they pass**

  `go test -race -count=1 ./internal/headercmd/` → PASS.

- [ ] **Step 5: Commit**

  `feat(headercmd): cached, validated header commands`

### Task 2: `headercmd.Transport` — scope, injection, 401 replay

**Files:**
- Create: `internal/headercmd/transport.go`
- Modify: `internal/cli/headers.go`, moving `sameHost`/`defaultPort` from it
  into this package as exported `SameHost(u *url.URL, host string) bool` and
  `ScopeHost(serverURL string) string`.
- Test: `internal/headercmd/transport_test.go`; keep the existing
  `internal/cli/headers_test.go` passing.

**Interfaces:**
- Consumes: `Source` and `Command` from Task 1.
- Produces:
  - `type Static struct{ Name, Value string }`
  - `func NewTransport(base http.RoundTripper, serverURL string, static []Static, sources []*Source) *Transport`
    - `serverURL == ""` keeps today's CLI behaviour for static headers (every
      host).
    - Command sources are never sent when `serverURL` is empty: the transport
      returns an error naming the header, so a token never goes to an unknown
      host.
  - `func (t *Transport) RoundTrip(*http.Request) (*http.Response, error)`.
    For a matching host it clones the request and sets the static headers,
    then the command values (commands win). After a 401 on a request that
    carried command values:
    1. Call `InvalidateIfOlder(60*time.Second)` on each source.
    2. If any source returned true and the body is replayable (and the request
       is not already a replay), drain and close the 401 response, then resend
       once with fresh values. Use a context key, or rebuild via `GetBody`.
    3. Otherwise return the 401 as is.

- [ ] **Step 1: Write the failing tests**
  - `TestTransport_ScopedToServer`: `httptest` servers A (controller) and B.
    A gets both the static and the command headers; B gets none.
  - `TestTransport_RedirectToOtherHostDropsHeader`: A answers 302 to B. Using
    a client with the transport and default redirect following, B's request
    has no command header.
  - `TestTransport_401ReplayOnce`: A returns 401 for the first token and 200
    for the second; the cached value is aged 61s via a fake clock. Expect two
    requests to A and two `Run` calls.
  - `TestTransport_401WithFreshValuePassesThrough`: A always returns 401 and
    the value is 5s old. Expect one request and one `Run` call, with 401
    returned.
  - `TestTransport_401NonReplayableBody`: a POST with a body reader that has
    no `GetBody` gets no replay and returns 401.
  - `TestTransport_NoServerNoCommandHeaders`: with `serverURL ""`, a request
    with a command source configured returns an error naming the header.
  - `TestTransport_CommandFailureError`: the error contains the header and
    `command[0]` and does not contain the stdout text.

- [ ] **Step 2:** Run → FAIL.

- [ ] **Step 3:** Implement `transport.go`. Point
  `internal/cli/headers.go` at `headercmd.SameHost`/`ScopeHost` (no behaviour
  change yet).

- [ ] **Step 4:** Run
  `go test -race -count=1 ./internal/headercmd/ ./internal/cli/` → PASS.

- [ ] **Step 5: Commit**

  `feat(headercmd): host-scoped transport with one 401 replay`

### Task 3: CLI wiring

**Files:**
- Modify: `internal/cli/config.go` (add
  `HeaderCommands []headercmd.Command \`yaml:"headerCommands,omitempty"\``,
  validated at load with `headercmd.Validate`).
- Modify: `internal/cli/headers.go` and `internal/cli/root.go`.
  `installHeaderTransport` builds `headercmd.NewTransport(base, cfg.Server, static, sources)`,
  where `Options{Stdin: os.Stdin, Stderr: os.Stderr}`. Keep the #279
  command-local `--server` override and the single install per process.
- Test: `internal/cli/headers_test.go`, `internal/cli/login_test.go`.

**Interfaces:**
- Consumes: Tasks 1–2.
- Produces: no new exported API.

- [ ] **Step 1: Write the failing tests**
  - `TestRoot_HeaderCommandReachesServer`:
    - The config has `headerCommands` with a test-helper command printing
      `tok`.
    - Run a CLI command against an `httptest` server.
    - The server sees `Proxy-Authorization: Bearer tok`.
    - The helper ran once for two requests within one CLI command.
  - `TestRoot_HeaderCommandNotRunForHelp`: `--help` with a helper that fails
    if run. The command succeeds.
  - `TestLogin_HeaderCommandScopedToLoginServer`: extend the #279 test. The
    config server is A and login `--server` is B. B's oidc-config request
    carries the command header; A and the issuer do not.
  - `TestConfig_HeaderCommandsValidated`: a config with
    `header: Authorization` fails to load with a clear error.
  - `TestRoot_HeaderCommand401Bound`:
    - The server always answers 401.
    - The config has a refresh token, so `renewingTransport` is active, and
      the header value is aged past 60s.
    - One GET sends at most 4 requests to the server.

- [ ] **Step 2:** Run → FAIL.

- [ ] **Step 3:** Implement the wiring.

- [ ] **Step 4:** Run
  `go build ./... && go vet ./internal/cli/ && go test -count=1 ./internal/cli/...`
  → PASS.

- [ ] **Step 5: Commit**

  `feat(cli): headerCommands in the config file`

### Task 4: Host agent wiring

**Files:**
- Modify: `internal/config/agent.go`. Add `Headers []string \`yaml:"headers"\``
  and `HeaderCommands []headercmd.Command \`yaml:"headerCommands"\``. These are
  file-only; there is no env or flag.
  - Validation at load:
    - parse `Headers` as `"Name: value"`;
    - call `ValidateStaticName` for each;
    - call `headercmd.Validate`;
    - call `exec.LookPath(command[0])` for each command.
  - Startup error example:
    `headerCommands[0] (Proxy-Authorization): command "gcloud" not found`.
- Modify: `cmd/unified-cd-agent/main.go`. Build:
  - `apiHTTP = &http.Client{Timeout: 60s, Transport: headercmd.NewTransport(http.DefaultTransport.Clone(), *server, static, sources)}`;
  - `objHTTP`, which uses the same transport over a clone with
    `ResponseHeaderTimeout` 60s and no overall timeout, mirroring
    `objtransfer.defaultHTTP`.
  - Pass `apiHTTP` to `NewClientWithTokenSource`,
    `CredentialManagerConfig.HTTPClient` and
    `CloudCredentialSourceConfig.HTTPClient`. Do not pass it to the cloud
    metadata client in `cloud_proof.go`.
  - All clients share one `[]*headercmd.Source`, so the cache is shared.
  - Source options: `Options{Logger: slog.Default()}`.
- Modify: `internal/agent/client.go`. Add `ObjectsHTTP *http.Client` to
  `Client`; `ObjectsFor` sets `objtransfer.Client.HTTP` to it when it is
  non-nil.
- Audit: list every agent path that talks to the controller (enrollment,
  credential refresh, claim/long-poll, log and status pushes, heartbeat,
  object transfer). Confirm each retries transport errors with backoff. Add
  bounded backoff where one does not, and record the list in the task report.
- Test: `internal/config/agent_test.go`, `internal/agent/client_test.go`,
  and `cmd/unified-cd-agent` if a test exists there.

**Interfaces:**
- Consumes: Tasks 1–2.

- [ ] **Step 1: Write the failing tests**
  - `TestAgentConfig_HeaderCommands`:
    - YAML with `headers: ["CF-Access-Client-Id: x"]` and one
      `headerCommands` entry (`ttl: 10m`) parses: `TTL == 10*time.Minute`.
    - `headers: ["Authorization: x"]` → error.
    - A command `["definitely-not-a-binary-xyz"]` → error containing
      `not found`.
  - `TestClient_HeaderCommandReachesController`:
    - An agent `Client` built with the wrapped client against an `httptest`
      controller.
    - A claim/poll request carries the header.
    - An `ObjectsFor(...).Artifacts().Put` to a presigned URL on another
      `httptest` server does not.
  - `TestClient_NoHeadersConfiguredUnchanged`: with no headers configured, the
    requests carry no extra headers. This is a regression guard.
  - The audit's added backoff gets its own test in the touched file.

- [ ] **Step 2:** Run → FAIL.

- [ ] **Step 3:** Implement.

- [ ] **Step 4:** Run
  `go build ./... && go vet ./... && go test -count=1 ./internal/config/... ./internal/agent/... ./internal/headercmd/... ./cmd/...`
  → PASS. Docker-dependent agent tests may be skipped locally; say so in the
  report.

- [ ] **Step 5: Commit**

  `feat(agent): static headers and headerCommands for the controller connection`

### Task 5: Documentation

**Files:**
- Modify: `docs/reference/cli.md`.
  - Config-file section: `headerCommands` with the field table.
  - Login section: header commands apply to login.
- Modify: `docs/reference/configuration.md` (agent config file: `headers`,
  `headerCommands`).
- Create: `docs/operator-manual/authenticating-proxy.md`, "Controller behind
  an authenticating proxy". It covers:
  - Google IAP: `Proxy-Authorization: Bearer <ID token>`, audience = the IAP
    OAuth client ID, a service account or `--impersonate-service-account`.
    Before writing, verify against Google's IAP programmatic-authentication
    docs whether user accounts can use `gcloud auth print-identity-token
    --audiences`, and the exact header IAP accepts. Write only what the docs
    confirm.
  - Cloudflare Access: static service-token headers, or
    `cloudflared access token --app <url>`.
  - AWS ALB `authenticate-oidc`: it cannot serve clients. Exclude `/api/*`,
    or use an ALB JWT-verification rule if available; verify that such a
    rule exists before naming it.
  - Security: the config files hold credential-minting commands; values go
    only to the controller host:port (an IdP on the same host:port receives
    them too); the 401/60s rule.
- Modify: `docs/operator-manual/reverse-proxy.md` (link to the new page) and
  `mkdocs.yml` nav (after "Reverse Proxy and Request Limits").
- grep `docs/` and `README.md` for `UNIFIED_HEADER`, `-H` and `headers:`, and
  fix any statement that is now incomplete.

- [ ] **Step 1:** Write the pages.
- [ ] **Step 2:** Run `mkdocs build --strict` (use the scratchpad venv if
  needed) → no warnings.
- [ ] **Step 3: Commit**

  `docs: header commands and controller behind an authenticating proxy`
