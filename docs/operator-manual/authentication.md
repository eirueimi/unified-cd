# Authentication Guide (SSO / non-SSO)

This document covers the authentication methods for the unified-cd controller API.
Both the minimal non-SSO setup and the Dex-based OIDC SSO setup are described.

> **Authorization:** see [Authorization](authorization.md) for the permission catalogue, the three role bundles, OIDC group/role mapping, per-folder grants (`oidc.permissions`) and the PAT rule.

> The CLI is referred to as `unified-cd` throughout. This is the built binary (`./bin/unified-cd`);
> source is under `cmd/unified-cli`. During development you can also use `go run ./cmd/unified-cli ...`.

## Authentication Model Overview

The controller management API (`/api/v1/*`) is protected by the `ServerAuth` middleware,
which tries the following **3 methods** in order. The first successful method grants access.

| # | Method | Credential | Primary users |
|---|--------|-----------|---------------|
| 1 | PAT (Personal Access Token) | `Authorization: Bearer exc_...` | Scripts / CI (service-account PATs), CLI after the bootstrap |
| 2 | OIDC id_token | `Authorization: Bearer <JWT>` | CLI after `unified-cli login` (SSO setup) |
| 3 | Session Cookie | `__Host-ucd_session` Cookie (`ucd_session` with `--insecure-cookies`) | Browser SSO login via Web UI |

> The agent API (`/api/v1/agents/*`) uses a separate per-agent credential path.
> PATs and OIDC tokens cannot authorize a new agent.
> Agents authenticate with an enrolled `uca_...` access token obtained via
> agent enrollment (see [Agents](agents.md)); it is not subject to SSO.

**Every credential belongs to an account.** There is no static, always-admin token: the controller's
`UNIFIED_TOKEN` was removed (it is ignored with an error log; see
[Migrating: internal accounts](migrations/2026-11-27-internal-accounts.md)). Two kinds of account exist:

| Account | Created | Permissions | Signs in with |
|---|---|---|---|
| **Human** | The first time a person signs in with SSO (and passes the admission check) | `oidc.roleMap` / `userMap` / `defaultRole` / `permissions`, evaluated against the account's email, `sub` and groups | SSO (browser, CLI device flow), or a PAT they created |
| **Service** | Declared in the controller config (`serviceAccounts`) | The `permissions` of its entry; the built-in `admin` always holds the admin bundle | A PAT only |

Whether SSO is active is determined by whether OIDC configuration (`UNIFIED_OIDC_*`) is passed to the controller.

- **No OIDC config** → Only method 1 is active (`/api/v1/auth/oidc-*` returns 404). The first admin gets in
  with the one-time **initial admin token** (see [Non-SSO setup](#non-sso-setup-initial-admin-token-and-service-accounts)).
  The controller starts when the bootstrap is done or when it can generate (or was given) that token;
  otherwise it exits with an error such as `cannot write the initial admin token: no writable config or data directory; set UNIFIED_INITIAL_ADMIN_TOKEN`.
- **OIDC configured** → All three methods are active. No initial token is generated: the first admin comes
  from `oidc.userMap` / `roleMap`, and `<controller binary> admin recover` remains as the emergency way in.
- When both are in use they are not mutually exclusive: e.g. CI uses a service-account PAT while humans use SSO.

An admin can disable a human account (`unified-cli account disable <id>`, permission `account.manage`), which
refuses all of its PATs and sessions at once. See [Authorization](authorization.md#service-accounts) for service accounts.

---

## Non-SSO Setup (initial admin token and service accounts)

Minimal setup. The first admin gets in once with the **initial admin token**, then daily use is
**service-account PATs**. Nothing is a standing admin token.

### Starting the controller

On the first start where the bootstrap has not been done and SSO is not configured, the controller
generates the initial admin token (`uci_` plus 40 hex characters) and writes it to a file, mode `0600`:
`initial-admin-token` in the config file's directory when you pass `-f`, otherwise in the data
directory (`--data-dir`). The log states the path, never the value. To choose the value yourself, set
`UNIFIED_INITIAL_ADMIN_TOKEN` on the controller (as the Compose files and the Helm chart do).
Only one replica generates it; the others log that another replica did.

```bash
cp .env.example .env          # sets a fixed UNIFIED_INITIAL_ADMIN_TOKEN for the local dev stack
docker compose up -d
```

The controller in `docker-compose.yaml` starts with (excerpt):

```yaml
environment:
  UNIFIED_INITIAL_ADMIN_TOKEN: ${UNIFIED_INITIAL_ADMIN_TOKEN:-uci_dev0000000000000000000000000000000000000}
  # UNIFIED_OIDC_* not set → SSO disabled
```

### Bootstrap: exchange the initial token for an admin PAT

```bash
export UNIFIED_SERVER=http://localhost:8080
unified-cli bootstrap --initial-token-file ./initial-admin-token   # or: --initial-token <value>, or UNIFIED_INITIAL_ADMIN_TOKEN
# => prints the admin PAT on stdout
```

`POST /api/v1/bootstrap` needs no credentials. It returns a PAT of the built-in `admin` account, valid for 30 days.
After the exchange the stored hash is erased, the file is deleted when the controller can delete it, and the value is
useless. The endpoint is rate limited and answers `invalid or already used initial token` (401) for both a wrong and a
used value, and `too many bootstrap attempts` (429). The Docker Compose stacks do this step for you in the
`agent-enroll` one-shot and keep the PAT in the `admin-state` volume (see [Installation](../getting-started/installation.md#docker-recommended-for-production)).
If the exchange consumed the token but failed to create the PAT, or you lost the admin PAT, use
`<controller binary> admin recover`, run with the same configuration as the server (see [Authorization: Built-in admin account and recovery](authorization.md#built-in-admin-account-and-recovery)).

### CLI access

Pass the PAT via environment variable, flag, or config file (`UNIFIED_TOKEN` here is the CLI's own
variable: the PAT the CLI sends. The controller does not read it).

```bash
# Environment variable
export UNIFIED_SERVER=http://localhost:8080
export UNIFIED_TOKEN=<the admin PAT>
unified-cli apply -f examples/hello.yaml

# Or via flags
unified-cli apply -f examples/hello.yaml \
  --server http://localhost:8080 --token <the admin PAT>

# Or via config file ~/.config/unified-cd/config.yaml
#   server: http://localhost:8080
#   token: <the admin PAT>
unified-cli apply -f examples/hello.yaml
```

### Web UI access

- Vite dev server: `http://localhost:5173/ui/`
- Controller directly: `http://localhost:8080/ui/`

With SSO disabled, "Login with SSO" does not work (`/api/v1/auth/oidc-login` returns 404).
Paste a PAT into the token form on the Connection card. With SSO configured the form is hidden and the
controller refuses PATs from the browser (see [Web UI under SSO](#web-ui-token-form-under-sso)).

### Service accounts and PATs for automation

Do not hand the admin PAT to CI. Declare a service account in the controller config and issue its PAT:

```yaml
serviceAccounts:
  ci-bot:
    permissions:
      global: [viewer, token.create]   # token.create lets CI rotate its own PAT
      folders:
        team-a: developer
```

```bash
unified-cli token create ci-bot-token --account ci-bot --server http://localhost:8080 --token <the admin PAT>
# => displays exc_xxxxxxxx... once. Use this as the Bearer token going forward.
# Expires after tokens.defaultLifetime (2160h) unless set: --expires-in 720h
```

PATs are stored as SHA-256 hashes in the DB and managed via `token list` / `token delete`.
Each PAT created through the API records who created it (`created_by`, shown as `createdBy` by `token list`):
`pat:<id>`, `oidc:<sub>`, or `bootstrap` / `recovery` for the two admin entry points, the same ids the audit log uses as `actorId`. The `token.create`
audit row also carries the new PAT's id in `details.patId`, so a `pat:<id>` actor in later rows can be traced to
its creation even after the PAT is deleted (see [Audit log](audit.md#actor-identity)).
`token list` shows each PAT's account (`sa:<name>` for a service account), ceiling and expiry.
A service-account PAT can create its own successor (`unified-cli token create ... ` with the old PAT), so CI
rotates its token without an admin. The service account needs `token.create` (as in the example above) or
`serviceaccount.token`; with neither, the PAT cannot create tokens at all.

> **Production note**: The repo-root `docker-compose.yaml` ships a fixed `UNIFIED_INITIAL_ADMIN_TOKEN`
> (`uci_dev000...`) so the local dev stack works with no setup. It is a published value: anyone who can reach
> that controller before you exchange it can take the admin account. Never use it anywhere reachable from a
> network. The production compose in `deployments/docker/` has no default and requires you to set it
> (`echo "uci_$(openssl rand -hex 20)"`); the Helm chart generates one in the cluster.

## PAT accounts and ceilings

Every PAT belongs to an **account**: the human account of the SSO user who created it (a browser session or
a CLI device-flow login), or a service account named with `--account`. At use, the PAT's permissions are
recomputed on every request as *the account's permissions under the current config, intersected with the
PAT's optional ceiling*:

- **Ceiling.** `--role <role>` bounds the token to that bundle; `--permission <name>` (repeatable)
  bounds it to a list. With neither, the PAT carries everything its account has. A ceiling above what
  the creator holds is refused with a `400`, never silently weakened (for example
  `cannot grant role "developer": it exceeds your global role "viewer"; use --permission to grant folder permissions you hold`).
- **A PAT never exceeds its account**, globally or on any folder. Removing the person from `roleMap` /
  `userMap` / `permissions`, or a service account from `serviceAccounts`, takes effect for all of its PATs at the
  next controller start, with no re-issue.
- **Disabling an account** (`unified-cli account disable <id>` for a human; removing the entry from
  `serviceAccounts` for a service account, or `serviceAccounts.admin.enabled: false`) refuses all of its PATs
  and sessions with `forbidden: account disabled`.
- **Group changes at the IdP** reach a PAT when its person next logs in through the browser: every
  browser login refreshes the account's email and group snapshot, even when the login itself is refused
  (a person who lost their last group and is refused with `forbidden: no role assigned` still has their
  stored groups cleared, so their PATs lose the group grants). A refused identity that has no account yet
  is not given one. Silent session refresh does not refresh the account. The CLI id_token path refreshes it at most
  once a minute per person per controller replica, also when the request is refused (unless the token carries no roles claim at all, which says nothing about groups). This only happens when the person logs in or sends
  an id_token again, so for offboarding do not wait for it: disable the account with
  `unified-cli account disable <id>`, which refuses its PATs and sessions at once.
- **If OIDC is removed from the config**, a human's PATs fail closed (`forbidden: no role`). Service-account
  PATs keep working: they do not depend on SSO.
- **Lifetime.** Every new PAT expires: `tokens.defaultLifetime` (default 2160h, 90 days) when `--expires-in` is
  omitted, at most `tokens.maxLifetime` (default 8760h, 365 days; `0` removes the cap). PATs of the built-in
  `admin` account are capped at 720h. PATs created before the upgrade keep their own expiry. The controller
  logs a daily warning for PATs expiring within 7 days and exports the gauge `unifiedcd_pats_expiring_soon`.
- **PAT from PAT.** A PAT may create PATs only for its own account, within its own ceiling and the lifetime
  limits (self-rotation needs `token.create` on the service account). Creating one for another account needs
  `token.manage` or `serviceaccount.token`, and never targets `admin`. A holder of `serviceaccount.token` can mint PATs
  carrying any non-admin service account's grants, so it is effectively the union of all service-account grants.
- A PAT created from an OIDC bearer id_token that carries no roles claim while the config has
  group-keyed grants is refused with `403`. The exact strings and fixes are in
  [Troubleshooting](../troubleshooting/controller-and-database.md#token-creation-is-refused-cannot-create-a-token).
- Each user lists and revokes only their own PATs (`token.create`); `serviceaccount.token` also lists and revokes
  the PATs of every service account except `admin`; `token.manage` (admin) sees and revokes everyone's.
- **Changing the IdP.** Accounts are matched by `sub` and bound to the issuer that created them (`oidc.adoptIssuers` lets you take accounts over from a former issuer); see [Switching identity providers](#switching-identity-providers).

### Switching identity providers

A human account is bound to the OIDC issuer that created it. A login finds its account by `sub`, then compares the
issuer stored on the account with the configured `oidc.issuer`:

| Stored issuer | Result |
|---|---|
| Equal to `oidc.issuer` | The login proceeds. |
| Listed in `oidc.adoptIssuers` | The account is **adopted**: the login proceeds, the stored issuer is rewritten to `oidc.issuer`, and the controller logs `account adopted from issuer` when it happens (two simultaneous first logins of the same account can each log it). |
| Anything else, including an empty issuer | The login is refused with `403` and the account is not modified. |

Rows that have no issuer are the accounts that migration 036 created for PATs and sessions that existed before accounts did
(people who only use PATs may never sign in again). The controller **binds them once at start**: when OIDC is configured it
sets the issuer of every human account that has none to the `oidc.issuer` configured at that moment, and logs
`bound human accounts without an issuer to the configured issuer` with the count. The statement is idempotent and safe on
several replicas. After that start an empty issuer counts as foreign like any other. Consequence: the issuer you have
configured when you first start this version becomes the owner of every old account, so **upgrade before you change
`oidc.issuer`**, not in the same step. If the binding fails, the controller logs an error and keeps adopting accounts
without an issuer until its next start.

The refusal message is `forbidden: this account belongs to a different identity provider; an administrator must add the old issuer to oidc.adoptIssuers (same person) or delete the old account (different person)`.
It is returned for browser login, for OIDC bearer id_tokens (the CLI device flow ends in a bearer id_token, so its refusal
shows on the first API call) and, as the error code `account_issuer_mismatch`, for the CLI browser login, whose
`unified-cli login --browser` prints the same explanation. The controller logs one JSON line per refusal (never a token):

```json
{"time":"...","level":"WARN","msg":"login refused: account belongs to a different OIDC issuer","account":"<account id>","storedIssuer":"<old issuer>","configuredIssuer":"<oidc.issuer>"}
```

at most once per account every 10 minutes. A refused identity does not refresh the account's e-mail or group
snapshot and does not move `last_seen_at`. The check and the write are one SQL statement, so two logins racing
cannot both claim an account. A refused bearer id_token is remembered for 1 minute, so a client that keeps retrying does
not hit the database on every request. `unified-cli account list` shows the stored issuer.

`oidc.adoptIssuers` is a list of issuer URLs (absolute `http(s)` URLs, compared exactly with the stored value, so
spell them as the old `oidc.issuer` was spelled). Env: `UNIFIED_OIDC_ADOPT_ISSUERS`, comma-separated; a non-empty
config-file list replaces the env list. At start the controller warns about an entry equal to `oidc.issuer` and about
one that differs from it only by a trailing slash or letter case.

Pick the case that matches your switch:

- **Same `sub` values for the same people (adopt).** A Keycloak realm that is renamed or re-imported under another
  name keeps user IDs but changes the issuer URL (`https://kc.example.com/realms/old` to
  `https://kc.example.com/realms/new`). Set the new issuer and list the old one:

  ```yaml
  oidc:
    issuer: https://kc.example.com/realms/new
    adoptIssuers:
      - https://kc.example.com/realms/old
  ```

  Each person keeps their account, PATs and disabled flag at their next login. Remove the entry once everyone who
  matters has signed in; accounts still bound to the old issuer are refused again from then on. Only list an issuer
  whose `sub` values you know map to the same people: adoption hands over the account's PATs.
- **Different `sub` values for the same people** (a new IdP, or a Dex connector that was renamed, replaced or given a
  new `id`, because Dex builds `sub` from the connector ID; the Dex part is not verified here). Each person signs in as
  a new human account. The old account keeps its PATs and stays enabled until an admin disables or deletes it, so the
  person now has two accounts, and the old PATs keep their old grants. `userMap` and `permissions.*.users` entries keyed
  by email carry over; entries keyed by `sub` do not. Do not list the old issuer in `adoptIssuers`: there is nothing to adopt.
- **The same `sub` value for different people.** Some IdPs use short numeric or sequential user IDs (GitLab uses
  numeric user IDs, so moving from gitlab.com to a self-managed GitLab can reuse a value). The refusal above protects
  you: person B who signs in with the `sub` that used to be person A's gets the `403` instead of A's account. Leave the
  old issuer out of `adoptIssuers` and **delete A's account** (`unified-cli account delete <id>`, which also deletes A's
  PATs and sessions). B's next login then creates a new account. Disabling A's account is not enough: it protects A's
  PATs but B stays refused while A's row exists.

!!! warning "Deleting is not a ban"
    A deleted account leaves no block behind. If the IdP still admits the person, their next login creates a new,
    enabled account, even when the deleted account was disabled. To keep someone out, keep their account
    **disabled** (or remove them from the IdP or from the permissions); delete an account only to clean up, or to
    free its `sub` for a different person as above.

At startup, after the accounts without an issuer are bound, the controller counts the human accounts whose stored issuer is
neither the configured `oidc.issuer` nor listed in `oidc.adoptIssuers`. If there are any, it logs one warning that names
up to five of those issuers and marks the ones that differ from `oidc.issuer` only by a trailing slash or letter case;
see [Troubleshooting](../troubleshooting/controller-and-database.md#login-refused-this-account-belongs-to-a-different-identity-provider).

**Existing sessions and PATs.** Sessions of an account bound to the old issuer end at their next refresh at the IdP
(normally within about an hour; at the latest 24 hours after the IdP last vouched for them), because their refresh
tokens belong to the old IdP. PATs are different: they keep resolving their grants from the stored
account, as before, because the person who created them was authenticated by the old IdP. Switching issuers therefore
does not revoke PATs. To cut off an old account at once, disable it (`unified-cli account disable <id>`), which
refuses all its PATs and sessions immediately, or delete it (`unified-cli account delete <id>`), or revoke its PATs
(`unified-cli token list`, then `unified-cli token delete <id>`; this needs `token.manage`, which sees every user's tokens).

Before re-enabling an account for a different person (`unified-cli account enable <id>`), revoke its PATs: re-enabling
reactivates the previous owner's PATs, which then act with the new person's grants. Deleting the account avoids this.

Before you switch IdPs, list the accounts (`unified-cli account list`), decide per case above, and delete or disable
every old human account you do not adopt. A disabled account that a login maps to refuses that person with
`forbidden: account disabled`. For the exact messages, see
[Troubleshooting](../troubleshooting/controller-and-database.md#login-refused-this-account-belongs-to-a-different-identity-provider).

### Web UI token form under SSO

When browser SSO is configured (OIDC with a client secret), the web UI hides the "enter token manually" form, and the
controller refuses a PAT on requests that carry browser fetch metadata (`Sec-Fetch-Site`) with
`personal access tokens are not accepted from the browser while SSO is configured; sign in with SSO` (401).
Browsers send no `Sec-Fetch-*` headers to plain-http, non-localhost origins, so the policy does not apply there.
Node.js `fetch` sends `Sec-Fetch-Mode` but not `Sec-Fetch-Site`, so it is not treated as a browser.
OIDC configured without a client secret (CLI/device-only SSO) offers no browser sign-in, so the form stays.
CLI and API clients keep using PATs, and session cookies and OIDC id_tokens are unaffected. This is a policy for
the web UI, not a security boundary: someone holding a service-account PAT can still call the API with `curl`;
expiry, `last_used_at` and the audit log are the controls for that. Set `ui.allowTokenEntry: true`
(`UNIFIED_UI_ALLOW_TOKEN_ENTRY=1`) to bring the form back while SSO is configured, for example during an IdP
outage. Without browser SSO the form always stays.

## Agent authentication and enrollment

Agents are not human API clients. Every new VM, cloud VM or Kubernetes agent has a
separate controller identity; a credential for one identity cannot make calls
as another identity or write a run claimed by another agent.

- VM enrollment credentials (`uce_`) are one-time, displayed only when
  created, and exchanged at `POST /api/v1/agents/enroll`. The agent receives a
  one-hour access credential (`uca_`) and a rotating 30-day refresh credential
  (`ucr_`) stored in its protected credential file. Access credentials cannot
  renew themselves.
- Kubernetes agents exchange a projected ServiceAccount token with audience
  `unified-cd-agent-enrollment`. TokenReview and a live bound Pod check select
  a controller policy; the agent gets an in-memory access credential only, no
  refresh credential or shared Secret.
- VMs on AWS, GCP and Azure can exchange a cloud identity proof (a signed
  STS `GetCallerIdentity` request, a Google instance identity token or an
  Azure managed-identity token) against a controller policy. They get an
  in-memory access credential only, like Kubernetes agents. Each provider was
  verified only against simulated responses in this release. See [Cloud VM
  enrollment](agents.md#cloud-vm-enrollment-aws-gcp-azure).
- A provisioning script that mints VM enrollment credentials should use an
  [enrollment-only PAT](authorization.md#enrollment-only-pats) (`agent.enroll`)
  rather than `agent.manage`.
- The controller stores only SHA-256 hashes, never plaintext credentials.
  Labels and capabilities are granted by the enrollment/policy, not trusted
  from an agent request.

Admin lifecycle endpoints are under `/api/v1/agent-enrollments`,
`/api/v1/agent-identities`, and `/api/v1/agent-enrollment-policies`.

Production deployments must use HTTPS. The repository-root Compose setup is
development-only. mTLS certificate authentication is future work and is not
provided by this release.

---

## SSO Setup (OIDC / Dex)

For local development, Dex is used as the OIDC IdP.
The controller acts as a reverse proxy for Dex, exposing **a single URL `http://localhost:8080`**.

### Architecture

```
Browser / CLI
      │  http://localhost:8080
      ▼
┌─────────────────────────────┐
│ controller (:8080)          │
│  /ui/*        → Web UI      │
│  /api/v1/*    → Admin API   │
│  /dex/*       → Dex proxy   │──► dex (:5556)  issuer=http://localhost:8080/dex
│  /device/callback → /dex/...│
└─────────────────────────────┘
```

Key points:

- **Issuer is `http://localhost:8080/dex`**. Dex uses the issuer path (`/dex`) as a prefix for all routes
  (`/dex/auth`, `/dex/token`, `/dex/device/code`, ...).
- The controller forwards `/dex/*` to Dex unchanged.
- Internal container discovery uses `UNIFIED_OIDC_ISSUER_INTERNAL=http://dex:5556/dex`,
  while the browser-visible URL remains `http://localhost:8080/dex` (via `hostRewriteTransport`).
- After device flow approval, Dex redirects to bare `/device/callback`, so the controller
  rewrites this to `/dex/device/callback` before proxying.

### Two OIDC clients

`dex-config.sso.yaml` defines two clients for different purposes:

| Client | Type | Secret | Purpose |
|--------|------|--------|---------|
| `unified-cd` | confidential | yes | Browser SSO for Web UI (Authorization Code Flow) |
| `unified-cd-cli` | public | no | CLI device flow (RFC 8628) |

> The CLI uses a separate **public client without a secret** because Dex's device flow
> unconditionally validates `client.Secret == deviceReq.ClientSecret`. Using a public client
> avoids distributing the confidential client secret through the CLI (a public endpoint).

### Starting with SSO

```bash
docker compose -f docker-compose.yaml -f docker-compose.sso.yml up -d
```

Environment variables added by `docker-compose.sso.yml`:

```yaml
environment:
  UNIFIED_OIDC_ISSUER: http://localhost:8080/dex
  UNIFIED_OIDC_ISSUER_INTERNAL: http://dex:5556/dex   # for container-internal discovery (include /dex)
  UNIFIED_OIDC_CLIENT_ID: unified-cd                  # confidential client for browser SSO
  UNIFIED_OIDC_CLIENT_SECRET: unified-cd-secret
  UNIFIED_OIDC_DEVICE_CLIENT_ID: unified-cd-cli       # public client for CLI device flow
```

> **Development only.** The controller proxies `/dex/*` to Dex, and `dex-config.sso.yaml` defines a static user
> (`admin@example.com` / `password`), so anyone who can reach the controller port can sign in with it. The overlay
> therefore publishes the controller on `127.0.0.1:8080` only (`ports: !override`, which needs Docker Compose v2.24.4 or
> newer, not verified here; check with `docker compose -f docker-compose.yaml -f docker-compose.sso.yml config | grep host_ip`); agents or CLIs on other hosts cannot reach this setup. Change the static password before you widen that.

> **Important**: After changing `dex-config.sso.yaml`, restart Dex explicitly.
> Dex only reads its config at startup and does not detect bind-mounted file changes automatically.
> `docker compose ... up -d` alone may not recreate the Dex container.
> ```bash
> docker compose -f docker-compose.yaml -f docker-compose.sso.yml restart dex
> ```

### Web UI login (browser SSO)

1. Open `http://localhost:8080/ui/`
2. Click "Login with SSO" → `/api/v1/auth/oidc-login` sets a short-lived login cookie (see below) and redirects to Dex, with a PKCE S256 challenge
3. Authenticate on the Dex login screen (default local dev user: `admin@example.com` / `password`)
4. `/api/v1/auth/oidc-callback` requires the login cookie of the browser that started the login, exchanges the code (sending the PKCE verifier), issues a session and sets the session Cookie (`__Host-ucd_session`; `ucd_session` with `--insecure-cookies`). If the IdP answers the callback with an error instead of a code (for example the user pressed Cancel), the callback answers `400 sign-in was refused by the identity provider (<code>)`, where `<code>` is the IdP's lowercase `error` value (for example `access_denied`) and is left out when it is not a plain lowercase code. The IdP's `error_description` is written to the controller log, never to the response. Failures of discovery, token exchange and id_token verification likewise answer a fixed message (`identity provider is unavailable`, `token exchange failed`, `id_token verification failed`); the cause is in the controller log
5. Subsequent API calls authenticate via the Cookie (method 3)

**The login is bound to the browser that started it.** `/api/v1/auth/oidc-login` stores the login state in
PostgreSQL together with the SHA-256 of a random nonce and the PKCE code verifier, and sets the nonce in a
`HttpOnly`, `SameSite=Lax` cookie valid for 10 minutes (`__Host-ucd_login_<suffix>` with `Path=/` when cookies are
`Secure`; `ucd_login_<suffix>` scoped to `/api/v1/auth/oidc-callback` with `--insecure-cookies`; `Lax` because the IdP's
redirect back is a cross-site top-level navigation). The suffix derives from the login's state, so several tabs
that start a login together each keep a working cookie, and the callback clears only its own. The callback refuses with `403` and
`sign-in was not started in this browser: open the web UI and sign in again in the same browser`
unless that cookie is present and matches, before it reads an IdP error or exchanges the code, and it clears the
cookie. This stops login CSRF: a link that finishes an attacker's login in your browser no longer signs you in
as the attacker. The PKCE verifier never leaves the controller, so a leaked authorization code cannot be
redeemed with a state the attacker started. The state is in PostgreSQL and the cookie travels with the browser,
so the callback may reach a different replica than the login. IdPs without PKCE support ignore the extra
parameters; there is no setting. Because the cookie is host-only, open the web UI on the host of
`oidc.externalUrl` (see [Cookie names and the host you open](#cookie-names-and-the-host-you-open)).

A session is signed in while a user keeps using it, within three limits, all kept in PostgreSQL so any replica can
serve it:

- **Idle window: 24 hours.** An accepted request moves the session's idle expiry to 24 hours from that request
  (written at most once a minute). A user who uses the web UI at least once every 24 hours, for example an
  office-hours user who signs in at 09:00 and returns at 08:00 the next day, is not signed out for being idle.
  A session unused for 24 hours is expired.
- **IdP re-check: about hourly while active.** When the IdP issued a refresh token at login, a request that finds
  the session was last verified at the IdP an hour ago or more refreshes it there (a silent refresh) and records
  the time. A session is **never valid more than 24 hours after its last successful verification**, however active
  the user is, so an IdP outage longer than 24 hours (or a refresh token the IdP keeps refusing) ends sessions.
- **Absolute lifetime: `oidc.sessionMaxLifetime`** (default `168h`, 7 days; at least `1h`; env
  `UNIFIED_OIDC_SESSION_MAX_LIFETIME`). Neither activity nor a refresh moves it. At login time plus this value the
  session ends and the next request gets `401`, after which the web UI sends the user to sign in again. The
  session cookie is set to expire at the same moment, so the browser drops it then and not earlier. The
  server, not the cookie, decides whether a session is valid. A stream that was already open (for example run
  events) is not cut at that moment; it ends with the connection.

A session whose IdP issued no refresh token cannot be re-checked at the IdP, so it never slides and is never
extended: it ends 24 hours after login, or at `oidc.sessionMaxLifetime` if that is shorter (see
[Identity providers](identity-providers.md) for the settings that make each IdP issue one).
Expired sessions are deleted when a request finds them and by an hourly sweep on every replica. Migration 039
(automatic) gives existing sessions a deadline of 7 days after their login and treats their last idle-expiry
refresh as the last verification. During a rolling upgrade, a session created by a replica that has not been
upgraded yet gets a 7-day absolute lifetime whatever `sessionMaxLifetime` says.

A failed silent refresh does not end the session unless the refresh token is dead. The IdP answering
`invalid_grant` (the token expired or was revoked), or a stored token that is corrupt (it fails its binding,
version or key-provider check), ends the session with `401 session refresh failed`. Any other failure, such as a
network error, a timeout, a `5xx`, a discovery failure or an unreachable KMS or Vault, keeps the session: the
request is served from the session as it is, the controller logs
`oidc: could not refresh a web session at the identity provider; the session is kept and the refresh is retried later`
at `WARN`, and the next attempt waits at least a minute. If the IdP rejects the controller's own client
(`invalid_client`, `unauthorized_client`) the session is also kept and the controller logs
`oidc: the identity provider rejected the controller's client while refreshing a web session; the session is kept (check oidc.clientId and oidc.clientSecret)`
at `ERROR`. A kept session is still bound by the 24 hours since its last successful verification. Only one replica
refreshes a given session at a time (a claim in PostgreSQL), so a refresh token that the IdP rotates on every use
is not spent twice. See
[Troubleshooting](../troubleshooting/controller-and-database.md#web-sso-users-are-signed-out-or-session-refresh-fails).

Logout via `POST /api/v1/auth/logout`.

A session stores the caller's `rolesClaim` values (groups) captured at login, not a fixed role.
Permissions are recomputed from those stored claims and the **current** config on every request,
so editing `roleMap` / `userMap` / `permissions` affects live sessions after a controller restart
without a re-login. The stored claims are replaced on every silent refresh from the refreshed id_token: a token
without the roles claim means the user has no groups, so a removed membership does not live on in the session
(the user is then refused with `forbidden: no role assigned`). Two cases keep the stored claims instead: the IdP
signalled a groups overage (see [Identity providers](identity-providers.md), Entra ID), where it withheld the
groups rather than the user having none, and a refresh response with no id_token or one that does not verify.
Group changes at the IdP therefore appear at the next login or refresh, which for an active user is within about
an hour. (The CLI id_token path below treats a token without the roles claim differently: it says nothing about
groups there. Both rules can only remove grants.)
The session belongs to the person's human account; a disabled account is refused with `forbidden: account disabled`.

The Web UI reads the caller's effective permissions from `GET /api/v1/auth/me`, which answers
for any authenticated principal (PAT, OIDC bearer or session) and returns `name`, `kind`, `role`
(empty for a user admitted only by folder grants), `permissions` (`global` list and a `folders` map
containing only folders where a grant matched the caller) and, when known, `sub`, `email` and
`accountId` (the id of the caller's account, which the Accounts page uses to hide its Delete button on your own row).
`unified-cli whoami` prints the same answer for the CLI's current token (identity, auth method and permissions, never the token itself).

### CLI login (device flow)

```bash
unified-cli login --server http://localhost:8080
```

1. CLI fetches issuer, `deviceClientId`, and endpoints from `/api/v1/auth/oidc-config` and the scopes to request (`openid`, `email`, `profile`, plus `oidc.rolesClaim` (`groups` when unset) as one more scope when that name is a bare word without `/`, `:` or `.`, so that IdPs such as Dex emit groups; `oidc.scopes` replaces the whole list, which is how you drop a scope the IdP rejects; an older CLI requests only the first three)
2. Starts device authorization and displays the URL to open in a browser. When the IdP returns a ready-made link that includes the user code (`verification_uri_complete`), that link is shown. Some IdPs, notably Microsoft Entra ID, return only the plain verification page; the CLI then shows that URL and asks you to enter the printed user code there (`Open the following URL in your browser and enter the code XXXX-XXXX:`)
3. Authenticate with `admin@example.com` / `password` and approve
4. CLI receives the **id_token (JWT)** and saves it to `~/.config/unified-cd/config.yaml`
5. Subsequent `apply` etc. authenticate using the stored id_token (method 2)

```bash
# After login, no token flag needed
unified-cli apply -f examples/hello.yaml --server http://localhost:8080
```

#### Token lifetime and automatic refresh

The saved id_token expires on the IdP's schedule (Dex default about 24 hours; Google's is expected to be about 1 hour, which is not verified). When the IdP also issued a **refresh token**, `login` saves it too (config fields `refreshToken`, `tokenExpiry`, `loginClient`, `loginRelay`; the file stays mode `0600`), and the CLI refreshes the id_token by itself:

- Before every command that talks to the controller, the CLI checks `tokenExpiry`. If the token expires within 60 seconds, it refreshes first and runs the command with the new token. The expiry is the `exp` claim of the id_token.
- The same check runs before **every request** a command makes (at most one proactive refresh every 30 seconds), so a long-running command (`run trigger --wait`, `run wait`, `logs -f`, ...) keeps working when the id_token expires mid-command (Keycloak's default is 5 minutes; Entra, Okta and Google are expected to be about 1 hour). If the controller still answers `401` to a `GET` or `HEAD`, the CLI refreshes once and retries that request once. A request that changes state (`POST`, `PUT`, `PATCH`, `DELETE`) is never retried after a `401`, because it may already have taken effect; a refresh before sending is fine for every method.
- Concurrent commands take an exclusive lock file next to the config (`<config>.lock`), re-read the config and use the token another process already refreshed. A refresh gives up after 15 seconds.
- A device-flow login against a controller **without** `deviceClientSecret` refreshes directly at the IdP's token endpoint as a public client. Logins that went through the relay (`deviceClientSecret` set) and `--browser` logins refresh through the controller (`POST /api/v1/auth/cli/refresh`).
- Refresh is **skipped** when the token comes from `--token` or the CLI's `UNIFIED_TOKEN` variable, and when the effective server (`--server` / `UNIFIED_SERVER`) differs from the `server` stored in the config file. The stored refresh token belongs to the stored server and is never sent anywhere else.
- If a refresh fails, the CLI keeps the old token, prints `token refresh failed: <reason>; run "unified-cli login" again` to stderr once, and still runs the command (a long-running command prints it at most once and does not try again). The server's `401` is the final word.
- If the IdP issued no refresh token, `login` prints `the identity provider issued no refresh token; you will need to log in again when the token expires` and the behavior is the old one: run `login` again after expiry. See [Identity providers](identity-providers.md) for the settings that are expected to make each IdP issue one (`offline_access`, Google `authParams`); the vendor behavior is [unverified](identity-providers.md#unverified-idp-behavior).
- If the IdP completes a device login without an id_token, `login` fails with `login failed: the identity provider returned no id_token` and saves nothing: the controller accepts only an id_token as the Bearer credential, never the access token. Check that `openid` is in the requested scopes and that the issuer is an OpenID Connect provider.

For the CLI, the controller keeps no refresh tokens: the relay forwards them and stores nothing, and a refresh does not check admission by itself; each request is still checked against the claims of the id_token it carries. The controller does store refresh tokens for **web sessions** (encrypted and bound to the session; see [Web UI login](#web-ui-login-browser-sso)), and briefly for a `login --browser` in progress (encrypted, inside the one-time code, which lives 2 minutes).

### CLI login with a device client secret (relay)

Some IdPs (Google's "TVs and limited-input devices" client) require a client secret for the device flow. The CLI must not hold it, so set `oidc.deviceClientSecret` (or `UNIFIED_OIDC_DEVICE_CLIENT_SECRET`) on the controller. It requires `deviceClientId`; the controller refuses to start without it (`oidc.deviceClientSecret requires oidc.deviceClientId`). Then:

- `GET /api/v1/auth/oidc-config` reports `deviceRelay: true` (and `revocationEndpoint` when the issuer has one). It never contains the secret.
- `unified-cli login` runs the device flow through the controller's relay endpoints, which add the secret and talk only to the configured issuer's own endpoints. They pass the IdP's OAuth error codes (`authorization_pending`, `slow_down`, `expired_token`, `invalid_grant`) through unchanged.

| Endpoint | Purpose |
|---|---|
| `POST /api/v1/auth/cli/device/start` | Start the device authorization |
| `POST /api/v1/auth/cli/device/token` | Poll once for the token (`{deviceCode}`) |
| `POST /api/v1/auth/cli/refresh` | Refresh an id_token (`{refreshToken, client}`, `client` is `device` or `browser`); 404 when OIDC is off or the named client has no secret configured (for example `browser` without `clientSecret`) |
| `POST /api/v1/auth/cli/revoke` | Revoke a refresh token (`{refreshToken, client}`); 404 when the issuer has no revocation endpoint, OIDC is off, or the named client has no secret configured |
| `GET /api/v1/auth/cli/browser/start` | Browser login: validate the loopback redirect and PKCE challenge and show the confirmation page (see below) |
| `POST /api/v1/auth/cli/browser/continue` | Browser login: the confirmation form; sends the browser to the IdP (form field `state`, requires the `ucd_cli_login` cookie, sets the `ucd_cli_cb` cookie; see the cookie names below) |
| `POST /api/v1/auth/cli/browser/exchange` | Redeem a browser-login one-time code (`{code, codeVerifier}`) |

These endpoints are unauthenticated and rate limited **per client IP**, separately for each endpoint (device token polling: burst 50, one request per 100 ms; refresh: burst 50, one per 200 ms; device start, revoke, browser continue and browser exchange: burst 20, one per second), sized so that about 50 users behind one address can log in at once. A rate-limited call gets `429` with `rate_limited`. Behind a reverse proxy or load balancer, set `trustedProxies` (see [High availability](high-availability.md) and the [trusted proxies migration](migrations/2026-11-09-trusted-proxies.md)); otherwise every request is attributed to the proxy and all users share one bucket. The relay never logs tokens, device codes or refresh tokens.

An old CLI against such a controller keeps working when no secret is set (the direct device flow is unchanged); a new CLI against an old controller falls back to the direct flow because the new `oidc-config` fields are absent. Once `deviceClientSecret` is set, an old CLI can no longer log in: it cannot authenticate as a confidential client and talks to the IdP directly, so it must be upgraded. A new CLI refuses `--issuer` / `--client-id` against such a controller (`--issuer and --client-id cannot be used when the server relays the device flow`).

A login that used `--issuer` or `--client-id` stores no refresh token (and no `loginClient`), because refresh and revoke through the controller would act as the controller's client rather than the one you named. Such a token simply expires; log in again.

### CLI login with the browser (`--browser`)

```bash
unified-cli login --browser --server https://unified-cd.example.com
```

This uses the controller's existing browser SSO and the existing web client, so no extra IdP client is needed. It is offered when the controller has `clientSecret` set (`browserSSOEnabled: true` in `oidc-config`) and it requires the controller key manager (otherwise `/api/v1/auth/cli/browser/start` answers 503 `browser login requires the controller key manager`).

1. The CLI listens on `127.0.0.1:<random port>` and opens `GET /api/v1/auth/cli/browser/start?redirect=http://127.0.0.1:<port>/callback&challenge=<PKCE S256>` in your browser (the URL is also printed).
2. The controller accepts only a loopback `redirect` (`http://127.0.0.1:<port>/callback` or `http://[::1]:<port>/callback`) and a base64url S256 challenge. It does **not** go to the IdP yet: it shows a **confirmation page** ("Sign in unified-cli on this computer (port N)? Only continue if you just ran `unified-cli login --browser` in a terminal on this computer.") with a Continue button and a Cancel link, and sets a short-lived `ucd_cli_login` cookie (random nonce, `HttpOnly`, `SameSite=Strict`, `Secure` unless `--insecure-cookies`, valid 10 minutes, scoped to `/api/v1/auth/cli/browser/`). When cookies are `Secure` the cookie is named `__Host-ucd_cli_login` and has `Path=/` and no `Domain` instead; see [Cookie names and the host you open](#cookie-names-and-the-host-you-open).
3. Continue posts to `/api/v1/auth/cli/browser/continue`, which sends the browser through the normal IdP login (with a PKCE S256 challenge, see below) only if the cookie of that same browser matches the login attempt. Otherwise it answers 403 `confirmation required: open the link printed by unified-cli login --browser on this computer`. When it accepts, it also sets a second short-lived cookie, `ucd_cli_cb` (random nonce, `HttpOnly`, `SameSite=Lax` because the IdP-to-controller hop is a cross-site top-level navigation, `Secure` unless `--insecure-cookies`, valid 10 minutes, scoped to `/api/v1/auth/oidc-callback`; `__Host-ucd_cli_cb` with `Path=/` when `Secure`); only its SHA-256 is stored with the login attempt.
4. The IdP callback (`/api/v1/auth/oidc-callback`) first requires the `ucd_cli_cb` cookie of that same browser. Without it, or with the cookie of another attempt, it answers 403 `confirmation required: ...`, does not exchange the IdP code, issues no one-time code and does not redirect to the loopback (not even with an error). With it, the same admission check as the web login runs, without creating a session. The controller stores the tokens encrypted under a **one-time code** (stored hashed, valid for 2 minutes) and redirects the browser to the loopback address with `?code=...`. If the user is refused (no role) or the IdP returns an error, the browser is redirected to the loopback with `?error=access_denied` (or the IdP's lowercase error code) instead, and the CLI stops with `browser login was refused: <code>`.
5. The CLI redeems the code at `/api/v1/auth/cli/browser/exchange` together with the PKCE verifier. The code is single use: any attempt, including one with a wrong verifier, consumes it.

There are two separate PKCE pairs. The CLI-to-controller pair (steps 1 and 5) protects the one-time code on the loopback. The controller-to-IdP pair protects the IdP authorization code: for every login the controller generates a fresh code verifier, stores it in PostgreSQL with the login state, sends only its S256 `code_challenge` to the IdP at Continue, and sends the verifier when it redeems the IdP code at the callback. The verifier never leaves the controller, is never logged and is not returned to the browser or the CLI. An IdP client that requires PKCE (for example Keycloak with "Proof Key for Code Exchange Code Challenge Method" set to S256, or Okta) therefore accepts this login, and a leaked IdP code is useless without the verifier. A login that was started on a controller older than this change and finishes after the upgrade carries no verifier and completes without PKCE. During a rolling upgrade the opposite split can fail once: if a `--browser` login is started on a new replica (which stores a verifier) and the Continue request reaches an old replica (which sends no challenge), the IdP rejects the code exchange: the callback answers the fixed body `token exchange failed`, and the IdP's error code (here `invalid_grant`) is only in the controller log, in the `WARN` line `oidc callback: token exchange failed` (attribute `error`). Retrying `login --browser` works, including while the rollout is still running.

The confirmation step exists because a loopback redirect cannot prove who is listening on the port (RFC 8252 section 8.6). Without it, anyone who can bind a local port could send you a start link on the real controller domain; with an existing IdP session the login would finish silently and your code would go to their port. The confirmation page alone is not enough, because an attacker can script the start and continue requests with their own cookies and give the resulting IdP link to you. That is why the callback cookie exists: the one-time code is only issued to the browser that went through the confirmation, so an IdP link opened in a different browser is refused with 403 and nothing is sent to anyone's loopback port. The remaining precondition is that someone who can also drive your own browser through the confirmation page (for example by tricking you into pressing Continue) is not stopped by this; only press Continue when you just ran `login --browser` yourself.

#### Cookie names and the host you open

| Cookies | `ucd_cli_login` | `ucd_cli_cb` |
|---|---|---|
| `Secure` (default) | `__Host-ucd_cli_login`, `Path=/` | `__Host-ucd_cli_cb`, `Path=/` |
| `--insecure-cookies` | `ucd_cli_login`, `Path=/api/v1/auth/cli/browser/` | `ucd_cli_cb`, `Path=/api/v1/auth/oidc-callback` |

The `__Host-` prefix makes a browser refuse the cookie unless it is `Secure`, has `Path=/` and carries no `Domain`. A sibling subdomain, or a plain-http page on the same host, therefore cannot plant a cookie that the controller would accept. The prefix requires `Secure`, so a deployment on plain HTTP with `--insecure-cookies` keeps the plain names and narrow paths. Both cookies are only ever read by the CLI login endpoints; the web login ignores them. The web login has its own cookies, `ucd_login_<suffix>`, one per login, with the same naming rule (`__Host-ucd_login_<suffix>`, `Path=/` when `Secure`; `ucd_login_<suffix>`, `Path=/api/v1/auth/oidc-callback` with `--insecure-cookies`, `SameSite=Lax`, 10 minutes), which only the web callback reads. With the `__Host-` prefix they have `Path=/`, so the browser sends them with every request to the same host for up to 10 minutes; this matters if a proxy or load balancer logs `Cookie` headers.

The web session cookie follows the same rule: it is `__Host-ucd_session` when cookies are `Secure` and keeps the plain name `ucd_session` with `--insecure-cookies`. After an upgrade from a release that used `ucd_session` for `Secure` cookies, the controller still accepts a `ucd_session` cookie when no `__Host-ucd_session` cookie is sent, but only for a session that was not issued under the `__Host-` name. Migration 040 adds `sessions.host_cookie` (default `false`); the controller sets it to `true` for every session it issues with `Secure` cookies. Sessions of earlier releases, including ones created by replicas that are not upgraded yet during a rolling upgrade, stay `false`, so they stay signed in and the rollout needs no extra sign-in. The other direction is not covered: an old replica only reads `ucd_session`, so a session created on an upgraded replica (`__Host-ucd_session`) looks signed out whenever a request reaches an old replica, and a logout handled by an old replica does not end it. This lasts until the rollout ends; session affinity or a short rollout avoids it. A `ucd_session` cookie that presents a `host_cookie = true` session is ignored, however long ago it was created and across controller restarts: such a session was only ever handed out as `__Host-ucd_session`, so the legacy-named cookie was set by someone else (for example a sibling subdomain). Logout clears both names, although it cannot remove a cookie that was set with a `Domain` attribute. The fallback is removed after v0.24, after which a session started before the upgrade needs a new sign-in. The window in which a legacy-named cookie can still carry a session issued before the upgrade equals `oidc.sessionMaxLifetime` (7 days by default), so keep it at the default during the upgrade window if you want that window short. Do not run migration 040 down and up again on a live system (for example a downgrade to v0.23.1 followed by a re-upgrade): it resets `host_cookie` to `false` on every live session, which makes all of them acceptable under the legacy cookie name again for their remaining lifetime. After such a cycle, end the sessions (users log out and in) or lower `sessionMaxLifetime` and wait.

Because the cookies are host-only, the browser must open the start link on the same host that the IdP later returns to: the host of `oidc.externalUrl` (`UNIFIED_OIDC_EXTERNAL_URL`), which is the host in the redirect URI. Without `externalUrl`, the callback host is the host you opened, so the two cannot differ. Run `unified-cli login --browser --server <url>` with a `--server` whose host matches `externalUrl`, for example `https://unified-cd.example.com` and not a second hostname, an IP address or an internal service name that reaches the same controller. Otherwise the confirmation cookie is set for one host and the IdP callback arrives at another, and the login ends with 403 `confirmation required: ...` (see [Troubleshooting](../troubleshooting/controller-and-database.md)).

The controller reuses the IdP discovery document for the CLI relay and browser-login endpoints for 10 minutes and never caches a failed discovery, so a changed IdP configuration reaches these endpoints within 10 minutes, or immediately after a controller restart. The web login always discovers anew.

The CLI waits 5 minutes for the browser. The IdP's redirect travels through the browser to `http://127.0.0.1:<port>/callback`, a listener that the CLI opens on its own machine, so the browser must run on the **same machine as the CLI** (or reach that loopback port through forwarding). Two setups where it does not, and where the default device flow (plain `unified-cli login`, no `--browser`) is the right choice: over **SSH** (the browser is on your local machine, the listener on the remote host, so the redirect cannot arrive; there is no hint, the CLI just waits out the 5 minutes and ends with `timed out after 5m0s waiting for the browser login`), and from **WSL** when the URL is opened in a Windows browser (this works only while WSL forwards `localhost` to the Windows side, which is a WSL networking setting that depends on the WSL version and networking mode (not verified here); `xdg-open` is often missing in WSL, in which case the CLI prints `could not open the browser automatically; open the URL above manually`). `--browser` cannot be combined with `--issuer` or `--client-id`. The controller accepts id_tokens issued to either `deviceClientId` or `clientId` as bearer tokens, so browser-login tokens work for API calls. A controller older than this feature answers 401 or 404 to the start URL; the CLI then prints `this server does not support browser login for the CLI; upgrade the controller or use the device flow`.

`oidc.authParams` adds extra parameters to this login's authorization request (and to the web login's), for example `access_type: offline` for Google.

### CLI logout

```bash
unified-cli logout
```

Revokes the stored refresh token at the IdP when the server advertises a `revocation_endpoint` (directly for a direct device login, through `/api/v1/auth/cli/revoke` for relayed and browser logins), then clears `token`, `refreshToken`, `tokenExpiry`, `loginClient` and `loginRelay` from the config. `server` and extra `headers` are kept. If revocation fails the CLI prints `warning: could not revoke the refresh token: <reason>` and still clears the local tokens. If a refresh token was stored but there is no revocation path (an older controller, or an IdP without RFC 7009 revocation) it prints `warning: the identity provider has no revocation endpoint; the refresh token stays valid until it expires`. After a PAT login, `logout` only clears the token.

### Cookies over plain HTTP (`--insecure-cookies`)

Session cookies (`__Host-ucd_session`) are `Secure` by default, so browsers will only send them back over
HTTPS. If you deploy on plain HTTP with a non-`localhost` host (`localhost` gets a browser exemption),
the browser silently drops the cookie after `oidc-callback` sets it. With SSO this manifests as an
endless login redirect loop: the callback appears to succeed, but the next request has no session, so
the UI redirects back to Dex, which redirects back to the callback, forever. If you must run such a
deployment (e.g. an internal network without TLS), pass `--insecure-cookies`
(env `UNIFIED_INSECURE_COOKIES`, config file `insecureCookies`) to drop the `Secure` attribute. Prefer
terminating TLS in front of the controller instead whenever possible. The `__Host-` prefix needs
`Secure`, so with `--insecure-cookies` the session cookie is named `ucd_session`.

### Production / External IdP

For IdPs other than Dex (Auth0, Keycloak, Okta, etc.), see [Identity provider setup](identity-providers.md) for per-IdP registration steps, group-claim configuration and example `oidc:` blocks. In short:

- Set `UNIFIED_OIDC_ISSUER` to the IdP's issuer URL (no `/dex` proxy needed, `ISSUER_INTERNAL` can be empty).
- Create one confidential client for browser SSO and one public client for CLI device flow.
  Set them via `UNIFIED_OIDC_CLIENT_ID` / `UNIFIED_OIDC_CLIENT_SECRET` / `UNIFIED_OIDC_DEVICE_CLIENT_ID`.
- Set `UNIFIED_OIDC_EXTERNAL_URL` (`oidc.externalUrl`) to the controller's public `https://` URL. Without it the
  redirect URI is built from the `Host` header of the login request over plain `http`, so the registered redirect
  URI has to match whatever host a browser used, and a request with a forged `Host` header gets an authorization
  URL pointing at that host. The controller does not refuse to start; it logs one warning at startup (`oidc: oidc.externalUrl is not set, so the browser sign-in redirect URI is built from the request Host over http; ...`) when browser SSO is configured without it.
- If the IdP has no public client support, omit `UNIFIED_OIDC_DEVICE_CLIENT_ID` and the CLI will
  fall back to `UNIFIED_OIDC_CLIENT_ID` (device flow with a confidential client depends on IdP support).

---

## CLI Configuration Resolution Order

`server` and `token` are resolved in the following priority order (higher overrides lower):

1. Config file `~/.config/unified-cd/config.yaml` (override with `--config`)
2. Environment variables `UNIFIED_SERVER` / `UNIFIED_TOKEN` (the PAT the CLI sends; applied only when config file field is empty)
3. Flags `--server` / `--token` (highest priority)

The token obtained via `unified-cli login` is written to the config file (the path given by `--config`, if any), so after login
you only need `--server` (or `server` in the config file) without specifying a token. `login` keeps any existing `headers` in that file. Automatic refresh applies only to a token that comes from the config file, and only when the effective server matches the one stored there.

---

## Troubleshooting

| Symptom | Cause and fix |
|---------|---------------|
| `server: unauthorized` (apply etc.) | PAT not set, expired or revoked. For non-SSO: check the CLI's `UNIFIED_TOKEN` and `unified-cli token list` for its expiry (every PAT expires). For SSO: re-run `unified-cli login`. id_tokens expire on the IdP's schedule (Dex ~24h) and are refreshed automatically only when the IdP issued a refresh token; see [CLI login](#cli-login-device-flow) and [Troubleshooting: CLI login](../troubleshooting/controller-and-database.md#cli-login-and-token-refresh-problems). |
| `OIDC provider discovery error: HTTP 404` | Controller is old or OIDC is not configured. Verify SSO compose is running and `/api/v1/auth/oidc-config` returns JSON. |
| `Unregistered redirect_uri ("/device/callback")` | Dex is running with old config. Run `docker compose ... restart dex`. Check that `/device/callback` is registered in `dex-config.sso.yaml`. |
| `invalid_client / Invalid client credentials` (device callback) | CLI is using the confidential client. Verify `UNIFIED_OIDC_DEVICE_CLIENT_ID=unified-cd-cli` (public, no secret) is set and that client exists in Dex. |
| `this identity provider does not advertise a device authorization endpoint, so the device login is not available; use "unified-cli login --browser" instead` | The IdP's discovery document has no `device_authorization_endpoint`, so the device flow cannot work with it (the controller's relay answers `400 device_flow_unsupported`). It is not an outage: an unreachable IdP still fails as before (`device authentication error: server returned 502` via the relay, `OIDC provider discovery error: ...` on the direct path). Use `unified-cli login --browser`, which needs `oidc.clientSecret`. |
| `404` on device authorization | `/dex/*` proxy is not active. Check `UNIFIED_OIDC_ISSUER_INTERNAL` is set (a WARN log is emitted at startup if it is missing). |
| `403 forbidden: no role assigned` after SSO login, or `403 forbidden: no role` on a bearer token | Nothing in `roleMap` / `userMap` / `defaultRole` matched the caller **and** no `oidc.permissions` entry matched. See [Authorization: How a caller's permissions are resolved](authorization.md#how-a-callers-permissions-are-resolved) and run `unified-cli authz explain`. |
| Config changes not taking effect | Controller or Dex needs a restart. Dex does not detect file changes automatically — run `restart dex`. |

### Diagnostic commands

```bash
# Check OIDC config is published
curl -s http://localhost:8080/api/v1/auth/oidc-config | jq

# Dex discovery (via proxy)
curl -s http://localhost:8080/dex/.well-known/openid-configuration | jq

# Config loaded by Dex
docker compose -f docker-compose.yaml -f docker-compose.sso.yml exec dex cat /etc/dex/config.yaml

# Controller OIDC startup logs
docker compose -f docker-compose.yaml -f docker-compose.sso.yml logs controller | grep -i oidc
```
