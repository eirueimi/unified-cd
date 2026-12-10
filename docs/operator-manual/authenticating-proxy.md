# Controller Behind an Authenticating Proxy

Some deployments put the controller behind a proxy that authenticates every request itself, such
as Google Cloud IAP or Cloudflare Access. The proxy wants a credential of its own, usually a
short-lived bearer token, in addition to the unified-cd token. The CLI and the host agent can send
that credential with two settings:

- `headers`: fixed `"Name: value"` headers (a static service token).
- `headerCommands`: a command whose output is the header value. The client runs it, caches the
  value until shortly before it expires, and runs it again when needed.

Both are config-file settings. See [CLI configuration file](../reference/cli.md#header-commands)
and [Agent headers and headerCommands](../reference/configuration.md#agent-headers-and-headercommands)
for the field reference. This page covers what to put in them for each proxy.

The Kubernetes agent and the job-Pod sidecar reach the controller through in-cluster Service URLs
and do not support these settings.

## Google Cloud IAP

Per Google's [programmatic authentication guide](https://docs.cloud.google.com/iap/docs/authentication-howto),
the OpenID Connect (ID) token goes in the `Authorization` or the `Proxy-Authorization` header as a
Bearer token. unified-cd uses `Authorization` for its own token, so use `Proxy-Authorization`.
The token's audience is the OAuth client ID of the IAP-protected resource (the client ID shown on
the Google Cloud console credentials page).

```yaml
# CLI config file (~/.config/unified-cd/config.yaml) or agent config file
headerCommands:
  - header: Proxy-Authorization
    command: ["gcloud", "auth", "print-identity-token",
              "--impersonate-service-account=unified-cd-client@PROJECT.iam.gserviceaccount.com",
              "--audiences=<IAP OAuth client ID>"]
    prefix: "Bearer "
    timeout: 10s
```

- The caller (the person or the agent's identity) needs permission to impersonate that service
  account, and the service account needs access to the IAP-secured resource. On a Google Cloud VM
  you can instead run the command as the VM's own service account with no impersonation.
- The `gcloud auth print-identity-token` reference documents `--audiences` ("Intended recipient of
  the token", one value only) and `--impersonate-service-account`
  ([reference](https://docs.cloud.google.com/sdk/gcloud/reference/auth/print-identity-token)).
  Whether `--audiences` also works for a plain user account is not stated there, and this page
  does not promise it; use a service account or impersonation.
- The token is a JWT, so the client reads its `exp` and refreshes it about 5 minutes early. No `ttl`
  is needed.

Check the result with `unified-cli login --server https://unified-cd.example.com`: the first
request runs the command.

## Cloudflare Access

For a machine client, create an Access [service token](https://developers.cloudflare.com/cloudflare-one/identity/service-tokens/)
and send its two headers, `CF-Access-Client-Id` and `CF-Access-Client-Secret`, on every request.
Static `headers` are enough:

```yaml
headers:
  - "CF-Access-Client-Id: <client id>.access"
  - "CF-Access-Client-Secret: <client secret>"
```

The service token's secret lives in the config file, so keep the file private.

For a person logged in through Access, `cloudflared access token -app=<url>` prints an application
token for a URL after `cloudflared access login <url>`, and Cloudflare's
[command-line guide](https://developers.cloudflare.com/cloudflare-one/tutorials/cli/) sends it in the
`cf-access-token` header:

```yaml
headerCommands:
  - header: cf-access-token
    command: ["cloudflared", "access", "token", "-app=https://unified-cd.example.com"]
    ttl: 30m
```

Note that cloudflared exits non-zero if there is no login for the application; run
`cloudflared access login` first. The `ttl` applies only if the output is not a JWT that carries
`exp`; Access application tokens are JWTs, so their `exp` is used when present.

## AWS Application Load Balancer

The ALB `authenticate-oidc` action cannot serve CLI or agent clients. It is a browser flow that
redirects to the identity provider and keeps a session cookie, and a client has no bearer token it
can present to it. unified-cd has its own authentication, so the usual choices are:

- Exclude the API from the ALB authentication rule: add a higher-priority listener rule for
  `/api/*` (and `/webhook/*` if you use webhooks) that forwards without `authenticate-oidc`, and keep
  the rule on the Web UI paths if you want it there. Without this, the CLI and agents receive a
  redirect instead of the API.
- Or use the ALB's own JWT verification. AWS documents a `jwt-validation` listener action that
  verifies a token supplied by the client (issuer and `exp` required, RS256 only, a JWKS endpoint
  you configure); see
  [Verify JWTs using an Application Load Balancer](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/listener-verify-jwt.html).
  Which header the ALB reads the token from is not stated in the part of that page checked for this
  guide, so confirm it in AWS's documentation before choosing the `header` name. With that rule, a
  `headerCommands` entry that prints a token from your identity provider works the same way as the
  IAP example.

## Security notes

- The config files hold commands that mint credentials. Anyone who can edit the file can run a
  program as the CLI user or the agent user. Keep them private and writable only by the account that
  runs the client. The CLI config file is written with mode `0600` by `login`.
- Header values go only to the controller's **host and port** (an `https` URL without a port means
  443). They are never sent to the identity provider's login endpoints on another host, to presigned
  object-store URLs, or to cloud metadata servers. An identity provider or relay that shares the
  controller's host and port receives them too: host and port is the scope.
- Values never appear in logs or error messages. Agent job steps never see the values or the
  `headerCommands` config.
- Reserved names: `Authorization`, `Host`, `Content-Length`, `Transfer-Encoding` and `Connection`
  are rejected, so a configured header cannot replace the unified-cd token.
- After a 401 the command is run again, and the request replayed once, only if the cached value is
  older than 60 seconds. A 401 from the proxy cannot be told apart from a revoked unified-cd token, so
  this bounds the cost: a revoked token costs at most one command run per minute, not one per
  request.
- The command must be quick. In the agent, identity resolution at startup has a 30 second budget
  that includes the first run, so set `timeout` well below it (for example `10s`). A command that
  is too slow makes the agent exit; run the agent under a supervisor that restarts it. A missing
  executable fails startup with `headerCommands[N] (Header): command "x" not found`.
