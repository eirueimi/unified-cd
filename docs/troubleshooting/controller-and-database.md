# Controller and Database

## `token name "env:..." is reserved`

**Symptom**

`unified-cli token create env:something` (or `POST /api/v1/tokens`, or `unified-cli bootstrap --name env:x`) fails with `token name "env:something" is reserved`.

**Cause and fix**

The `env:` and `system:` name prefixes are reserved (for PAT names, and for service-account names in `serviceAccounts`). Choose a name that does not start with either. Older versions synced `UNIFIED_TOKEN` into a PAT named `env:UNIFIED_TOKEN`; that no longer happens, and the internal-accounts migration deleted such rows (see [Migrating: internal accounts](../operator-manual/migrations/2026-11-27-internal-accounts.md)).

## Controller refuses to start with an `oidc.permissions` error

**Symptom**

The controller exits at startup and logs `config file` with one of these errors (the first problem found is reported):

| Error | Cause |
|---|---|
| `oidc.permissions.folders["team-a"].groups["my-org:team-a"]: unknown permission or role "jobs.read"` | A grant names something that is not one of the 32 permissions or `viewer` / `developer` / `admin` (a typo) |
| `oidc.permissions.folders["team-a"].groups["my-org:team-a"]: permission "secret.write" is global-only and cannot be granted on a folder` | A global-only permission appears in a folder entry |
| `oidc.permissions.folders["team-a//x"]: invalid folder: segments must be non-empty and must not be "." or ".."` | An empty, `.` or `..` segment in a folder key |
| `oidc.permissions.folders["team-*"]: invalid folder: folders are literal job-name prefixes, "*", "?", "[" are not allowed` | A wildcard in a folder key |
| `oidc.permissions.folders["team a"]: invalid folder: whitespace is not allowed` | Whitespace in a folder key |
| `oidc.permissions.folders: "team-a" and "/team-a/" are the same folder` | Two keys that are the same folder after trimming `/` |
| `oidc.permissions.folders["team-a"]: no groups or users` | A folder entry with neither |
| `oidc.permissions.global.groups["my-org:x"]: empty grant` | A key with no value (or `[]`) |
| `oidc.permissions: unknown field "deny"` | An unknown key; only `global` and `folders` exist (and `groups` / `users` below them) |
| `oidc.permissions is set but oidc.issuer is not` | The block needs an OIDC issuer; every grant matches an OIDC identity |
| `oidc.roleMap["my-org:devs"]: unknown role "develper" is ignored (valid: admin, developer, viewer)` | With a `permissions` block present, a `roleMap` value that is not a role is an error |

Structural mistakes give `oidc.permissions...: must be a mapping`, `...: duplicate key "<key>"`, `...: keys must be scalars` or `...: grant must be a role or permission name or a list of them`.

**Fix**

Correct the key named in the error and restart. `unified-cli authz show` prints the resolved result once the controller is up. The reference and examples are in [Authorization](../operator-manual/authorization.md#configuring-grants-oidcpermissions).

## Apply fails with `request YAML has N documents`

**Symptom**

`POST /api/v1/jobs` (or `/schedules`, `/webhooks`, `/appsources`, `/vars`,
`/agent-volumes`, `/pod-templates`) returns HTTP 400:

```
invalid yaml: request YAML has 2 documents; send one resource per request (unified-cli apply -f splits a multi-document file)
```

**Cause**

The endpoint applies one resource per request. Earlier versions read only the
first document and silently dropped the others. Empty documents (a leading
`---`, a comment-only document) do not count. A request with no non-empty document is
refused with `invalid yaml: request YAML contains no YAML document`.

**Fix**

Send one resource per request, or use `unified-cli apply -f <file>`, which
splits a multi-document file and sends each document separately. See
[Multi-document YAML](../operator-manual/migrations/2026-12-15-multi-document-yaml.md).

## Startup warning: unknown role in `roleMap` is ignored

**Symptom**

The controller logs `oidc.roleMap["my-org:devs"]: unknown role "develper" is ignored (valid: admin, developer, viewer)` at startup and users in that group get the `defaultRole` (or nothing).

**Cause and fix**

A `roleMap` value that is not `admin`, `developer` or `viewer` never matches. Without an `oidc.permissions` block this is only a warning (refusing to start would break existing setups); with the block it is a startup error. Fix the spelling. Only `roleMap` is checked: an unknown `userMap` role denies that user.

## Accounts and the initial admin token

Every credential belongs to an account (see [Authentication](../operator-manual/authentication.md)). These are the exact messages, with the fix. The upgrade steps are in [Migrating: internal accounts](../operator-manual/migrations/2026-11-27-internal-accounts.md).

### Controller start and log messages

| Message | Cause and fix |
|---|---|
| `UNIFIED_TOKEN is no longer used by the controller and is ignored; see docs/operator-manual/migrations/2026-11-27-internal-accounts.md` (error log, the controller keeps starting) | `UNIFIED_TOKEN`, `--token` or `token:` is still set on the controller. It does nothing: remove it and use a service-account PAT in clients (the CLI's own `UNIFIED_TOKEN` is unaffected). |
| `cannot write the initial admin token: no writable config or data directory; set UNIFIED_INITIAL_ADMIN_TOKEN` (the controller exits) | A non-SSO controller has to write the generated initial token to a file but neither the config file's directory (`-f`) nor `--data-dir` is writable. Make one writable, or set `UNIFIED_INITIAL_ADMIN_TOKEN` so no file is needed. |
| `initial admin token written to <path>; exchange it with "unified-cli bootstrap"` | Expected on the first start of a non-SSO install: run `unified-cli bootstrap --initial-token-file <path>` once. The log never contains the value. |
| `the initial admin token was generated by another controller replica` | Expected on all replicas but one; the file is on that replica's disk. In HA set `UNIFIED_INITIAL_ADMIN_TOKEN` on every replica instead. |
| `UNIFIED_INITIAL_ADMIN_TOKEN is ignored: an initial admin token was already issued` | The database already holds an initial token. Remove the variable. |
| `UNIFIED_INITIAL_ADMIN_TOKEN is too short: use at least 24 characters` (the controller exits) | A provided initial token needs at least 24 characters. Use `uci_$(openssl rand -hex 20)`. |
| `UNIFIED_INITIAL_ADMIN_TOKEN is the published development value; set your own value or UNIFIED_DEV_MODE=1 for a throwaway setup` (the controller exits) | The value is the fixed one from the repo-root `docker-compose.yaml`, which anyone can read. Set your own value, or set `UNIFIED_DEV_MODE=1` for a throwaway stack. |
| `the built-in admin service account is enabled while SSO is configured; set serviceAccounts.admin.enabled: false once SSO works` (warning) | SSO is configured and `admin` is still enabled. Once an SSO admin can sign in, set `serviceAccounts.admin.enabled: false`; `<controller binary> admin recover --enable-admin` is the way back in. |
| `bound human accounts without an issuer to the configured issuer` (info, attribute `count`) | Expected once, on the first start of this version with OIDC configured: accounts that had no issuer now belong to the configured `oidc.issuer`. See [Switching identity providers](../operator-manual/authentication.md#switching-identity-providers). |
| `oidc.adoptIssuers lists the configured issuer; the entry has no effect` / `oidc.adoptIssuers entry differs from oidc.issuer only by a trailing slash or letter case; ...` (warning) | Remove the entry, or spell it exactly as the old `oidc.issuer` was spelled (issuers are compared byte for byte). |
| `human accounts are bound to an issuer that differs from oidc.issuer and is not in oidc.adoptIssuers; issuers are compared exactly; these accounts will be refused at login; add the old issuer to oidc.adoptIssuers or fix oidc.issuer` (warning, attributes `accounts`, `configuredIssuer`, `storedIssuers`) | Logged once at startup. `accounts` people cannot sign in until you act. `storedIssuers` lists up to five stored issuers with their account counts and marks those that differ from `oidc.issuer` only by a trailing slash or letter case (then `oidc.issuer` was probably respelled: restore the old spelling, or add the old one to `oidc.adoptIssuers`). See [Login refused](#login-refused-this-account-belongs-to-a-different-identity-provider). |
| `personal access tokens expire within 7 days` (warning, attributes `count` and `ids`; also the gauge `unifiedcd_pats_expiring_soon`) | Rotate those PATs; see `unified-cli token list` for the dates. PATs of accounts disabled in the database and PATs minted by `admin recover` are not counted; PATs of the built-in `admin` are counted even while the configuration disables it. |
| `bootstrap: create PAT (the initial token is already consumed; use '<controller binary> admin recover')` (error log) | The exchange consumed the initial token but the PAT could not be created. Run `<controller binary> admin recover`. |

### Config validation errors (the controller exits and logs `config file`)

| Error | Cause |
|---|---|
| `serviceAccounts["Bad_Name"]: invalid name: must be a DNS label and must not start with "env:" or "system:"` | A service-account name that is not a DNS label, or that uses a reserved prefix |
| `serviceAccounts["admin"]: only "enabled" may be set for the built-in admin account` | `permissions` on the built-in `admin` |
| `serviceAccounts["ci"].permissions: unknown field "x"` | A key other than `global` and `folders` under `permissions` |
| `serviceAccounts["ci"].permissions.global: unknown permission or role "jobs.read"` | A typo in a grant |
| `serviceAccounts["ci"].permissions.folders["team-a"]: permission "secret.write" is global-only and cannot be granted on a folder` | A global-only permission on a folder |
| `serviceAccounts["ci"].permissions.folders["team-a"]: empty grant` | A folder with no value |
| `serviceAccounts["ci"].permissions.folders: "team-a" and "/team-a/" are the same folder` | Two keys that are the same folder after trimming `/` |
| `tokens.defaultLifetime must be positive` / `tokens.maxLifetime must not be negative` | A zero or negative `defaultLifetime`, or a negative `maxLifetime` |
| `tokens.defaultLifetime must not exceed tokens.maxLifetime` | `defaultLifetime` above a non-zero `maxLifetime` (the defaults are 2160h and 8760h) |
| `tokens.defaultLifetime must be a duration such as 2160h (or 0): ...` / `UNIFIED_TOKENS_MAX_LIFETIME must be a duration such as 2160h, got "..."` | An unparsable duration |
| `tokens: unknown field "..."` | A key other than `defaultLifetime` and `maxLifetime` |

### API and CLI errors

| Message | Status | Cause and fix |
|---|---|---|
| `forbidden: account disabled` | 403 | The caller's account is disabled: a human disabled with `unified-cli account disable`, a service account removed from `serviceAccounts`, or the built-in `admin` while `serviceAccounts.admin.enabled` is `false` (and no `admin recover --enable-admin` lease is running). Re-enable the human (`unified-cli account enable <id>`), restore the config entry, or recover. A person's CLI id_token is refused within 1 minute on replicas other than the one that handled the disable. |
| `forbidden: no role` | 403 | The account holds nothing: a person no `roleMap` / `userMap` / `defaultRole` / `oidc.permissions` entry admits, or a service account without `permissions`. Add a grant and restart the controller. |
| `account store error` | 500 | The database failed while the controller loaded the caller's account (for a PAT, a session or an OIDC bearer token). It is not a disabled account: check the controller log line `load account for PAT failed` or `load account for session failed` and the database. |
| `invalid or already used initial token` | 401 | `unified-cli bootstrap` with a wrong value, or one that was already exchanged (the two are indistinguishable on purpose). Use `<controller binary> admin recover`. |
| `too many bootstrap attempts` | 429 | More than 5 bootstrap attempts per minute from one client address. Wait a minute. |
| `the built-in admin account is disabled; enable it or use the recovery command` | 409 | `unified-cli bootstrap` while `serviceAccounts.admin.enabled` is `false` and no recovery lease is running. The initial token is **not** consumed. Set `serviceAccounts.admin.enabled: true` (restart), or use `<controller binary> admin recover --enable-admin`. |
| `personal access tokens are not accepted from the browser while SSO is configured; sign in with SSO` | 401 | A PAT was sent by the web UI (a request carrying `Sec-Fetch-Site`) while browser SSO is configured. Sign in with SSO; CLI and API clients (including Node.js `fetch`, which does not send `Sec-Fetch-Site`) are not affected. Browsers send no `Sec-Fetch-*` headers to plain-http, non-localhost origins, so the policy does not apply there. To allow it, set `ui.allowTokenEntry: true`. |
| `expiresIn exceeds tokens.maxLifetime (<max>)` | 400 | `--expires-in` above the maximum (default 8760h). Ask for less, or raise `tokens.maxLifetime` (`0` removes the upper bound; a PAT always expires). |
| `expiresIn exceeds the 720h limit for the built-in admin account` | 400 | PATs of `admin` are capped at 720h whatever `tokens.maxLifetime` is. |
| `unknown service account "<sa>"` | 400 | `token create --account` names no enabled service account. Check `unified-cli serviceaccount list` and the controller's `serviceAccounts`. |
| `PATs for the built-in admin account can only be obtained through the initial token or the recovery command` | 400 | `--account admin` from another account. Use `unified-cli bootstrap` or `<controller binary> admin recover`. |
| `creating a token for another account requires the token.manage or serviceaccount.token permission` | 403 | `--account` without either permission. |
| `service accounts are enabled and disabled in serviceAccounts` | 400 | `account disable` / `account enable` on a service account. Edit the controller config and restart. |
| `account not found` | 404 | An unknown account id for `account disable` / `account enable` / `account delete`. |
| `service accounts are declared in serviceAccounts and cannot be deleted` | 400 | `account delete` on a service account. Remove it from the controller config instead. |
| `an account cannot delete itself` | 400 | `account delete` with the id of the account the request is made as. Use another admin. |

### Recovery command (`<controller binary> admin recover`)

| Message | Cause and fix |
|---|---|
| `--ttl must not exceed 24h` | The maximum lifetime of a recovery PAT is 24h (default 1h). |
| `--ttl must be positive` | A zero or negative `--ttl`. |
| `the built-in admin account is disabled in the configuration; pass --enable-admin` | `serviceAccounts.admin.enabled` is `false`. `--enable-admin` enables `admin` until the PAT expires; the config stays the long-term authority. |
| `dsn is required (--dsn, UNIFIED_DB_DSN, or config file)` | The command uses the controller's configuration, so run it where the database settings are, with the same `-f` file and environment as the server (`docker compose exec`, `kubectl exec`). |

## Startup warning: `oidc.permissions is set but oidc.clientId is not`

**Symptom**

The controller logs `oidc.permissions is set but oidc.clientId is not; no OIDC caller can authenticate`.

**Cause and fix**

OIDC is only active when both `oidc.issuer` and `oidc.clientId` are set, so the grants are dead configuration. Set the client ID (and secret for browser SSO).

## `403 forbidden: missing permission "..."`

**Symptom**

A call fails with `403 forbidden: missing permission "run.trigger" on job "team-a/build"` (a folder-scopable permission) or `403 forbidden: missing permission "secret.write"` (a global-only one).

**Cause**

The caller can read the target (or the permission is global-only) but does not hold the named permission, globally or on an ancestor folder of that job. Folder `team-a` covers `team-a/x` and `team-a/sub/x`, not `team-ab/x` and not a root-level job.

**Fix**

Ask which permission the caller holds where: `unified-cli authz explain --user <email> --job <job>` (needs `authz.read`). Grant the permission in `oidc.permissions` and restart. The denial is also in the [audit log](../operator-manual/audit.md#denied-reads) with `permission` and `scope`.

## A job or run returns 404 although the caller expects to read it

**Symptom**

A job that exists, or a run ID that is correct, returns `404` for one caller and works for another. It is absent from that caller's job list.

**Cause**

The caller has no `job.read` on that job, and a hidden job answers exactly like a missing one so existence is not leaked. A new team member with only global `viewer` permissions on a deployment that uses `defaultRole: deny` sees the same.

**Fix**

Grant `job.read` (or a bundle containing it) on the job's folder. Check with `unified-cli authz explain --user <email> --job <job>`; the audit log records the hidden `404` as a denied `job.read`.

## `403 forbidden: no permissions` / `token owner has no permissions`

**Symptom**

Every call from a caller that authenticates fine returns `403 forbidden: no permissions` (browser session or CLI login) or `403 forbidden: token owner has no permissions` (a PAT whose ceiling leaves nothing).

**Cause**

The identity authenticated, but nothing in the **current** config grants it anything: it was removed from `roleMap` / `userMap` / `permissions`, its groups changed, or (for a PAT) its ceiling now leaves nothing of what its account holds. Permissions are recomputed on every request.

**Fix**

Restore the grant, or have the user log in again if their groups changed at the IdP (a browser login refreshes the group snapshot of their PATs). Check with `unified-cli authz explain`.

## Controller logs `the identity provider reported a groups overage`

**Symptom**

The controller log shows a warning (attributes `sub` and `rolesClaim`), and the user gets no group-based role or permissions:

```
oidc: the identity provider reported a groups overage; group-based roles and permissions are not applied for this login (see identity-providers.md "Entra ID")
```

**Cause**

Microsoft Entra ID replaced the `groups` claim with an overage marker because the user belongs to more than 200 groups. The login continues without group values.

**Fix**

Use App Roles, or limit the token to groups assigned to the application. See [Microsoft Entra ID](../operator-manual/identity-providers.md#microsoft-entra-id).

## `403 forbidden: no role` / `forbidden: no role assigned`

**Symptom**

An SSO login ends in `403 forbidden: no role assigned`, or a CLI bearer token, PAT or session gets `403 forbidden: no role`.

**Cause**

For SSO: nothing in `userMap` / `roleMap` / `defaultRole` produced a role **and** no `oidc.permissions` entry matched the identity. For a PAT, a session or a bearer token the account holds nothing: a person who is no longer admitted, or a service account declared without `permissions`. (`forbidden: account disabled` is a different refusal; see [Accounts and the initial admin token](#accounts-and-the-initial-admin-token).) A refused SSO login or bearer id_token still refreshes the stored email and groups of an existing account, so the person's PATs lose grants that came from groups they no longer have.

**Fix**

Map the user's group or email to a role or a grant, or set `defaultRole`; give a service account `permissions` in `serviceAccounts`; then restart the controller.

## Login refused: `this account belongs to a different identity provider`

**Symptom**

An SSO login or an OIDC bearer id_token request (including the first API call after a CLI device-flow login) gets `403` with

```
forbidden: this account belongs to a different identity provider; an administrator must add the old issuer to oidc.adoptIssuers (same person) or delete the old account (different person)
```

`unified-cli login --browser` ends with `browser login was refused: the account belongs to a different identity provider; ...` (the redirect carries the error code `account_issuer_mismatch`, not `access_denied`).

The controller logs one JSON line per refused account, at most once every 10 minutes:

```json
{"time":"...","level":"WARN","msg":"login refused: account belongs to a different OIDC issuer","account":"<account id>","storedIssuer":"<old issuer>","configuredIssuer":"<oidc.issuer>"}
```

**Cause**

The account for this `sub` is bound to another issuer than the configured `oidc.issuer`, usually after `oidc.issuer` was changed. The refusal stops a different person with a colliding `sub` from inheriting the account's PATs. The account is not modified. An account that had no issuer is bound to the issuer configured when this version first started. If `oidc.issuer` was changed in the same step as the upgrade, those old accounts were bound to the **new** issuer, so this refusal does not protect them: a person with a colliding `sub` inherits such an account silently. Check `unified-cli account list` (ISSUER column) and delete accounts that belong to other people.

At startup the controller also logs one warning for all such accounts, before anyone tries to sign in:

```
human accounts are bound to an issuer that differs from oidc.issuer and is not in oidc.adoptIssuers; issuers are compared exactly; these accounts will be refused at login; add the old issuer to oidc.adoptIssuers or fix oidc.issuer
```

Its `storedIssuers` attribute lists up to five stored issuers with their account counts and flags those that differ from `oidc.issuer` only by a trailing slash or letter case.

**Fix**

Take `storedIssuer` from the log line. If the `sub` values are the same people (for example a renamed Keycloak realm), add it to `oidc.adoptIssuers` (env `UNIFIED_OIDC_ADOPT_ISSUERS`) and restart the controller; the next login adopts the account. If it is a different person, delete the old account with `unified-cli account delete <id>` (the id is the `account` field; it also deletes that account's PATs and sessions); the person's next login creates a new account (deleting is not a ban: it also lets a person you disabled sign in again). Disabling the old account is not a fix: it keeps refusing the new person. See [Switching identity providers](../operator-manual/authentication.md#switching-identity-providers).

## Web SSO login ends in `sign-in was not started in this browser`

**Symptom**

The browser shows `403 sign-in was not started in this browser: open the web UI and sign in again in the same browser` after the IdP login (from `/api/v1/auth/oidc-callback`). Nothing is signed in.

**Cause**

The web login is bound to the browser that started it: `/api/v1/auth/oidc-login` sets a `__Host-ucd_login_<suffix>` cookie per login (`ucd_login_<suffix>` with `--insecure-cookies`) and the callback requires it. It is missing or does not match when the login was opened in one browser or profile and finished in another, when the link was opened from another program, when the login is older than 10 minutes or was already completed (the state is single use, so reloading the callback URL or using the browser Back button after a successful login shows it too), when cookies are blocked, on plain HTTP without `--insecure-cookies` (the cookie is `Secure`), or when the host in the address bar is not the host of `oidc.externalUrl` (the cookie is host-only). It can also be someone else's login link being finished in your browser, which is exactly what the check refuses. During a rolling upgrade from a version without this check, a login started on an old replica has no stored binding and is refused the same way.

**Fix**

Open the web UI on the `oidc.externalUrl` host, click "Login with SSO" and finish the IdP login in the same browser tab. Retry once the rollout has finished. See [Authentication: Web UI login](../operator-manual/authentication.md#web-ui-login-browser-sso).

## Web SSO users are signed out or session refresh fails

**Symptom**

- Browser users are asked to sign in again after a few days even though they use the web UI every day.
- API calls from the browser return `401 unauthorized` or `401 session refresh failed`.
- The controller log contains one of these (fixed text, safe to grep or alert on):
  - `WARN oidc: could not refresh a web session at the identity provider; the session is kept and the refresh is retried later`
  - `ERROR oidc: the identity provider rejected the controller's client while refreshing a web session; the session is kept (check oidc.clientId and oidc.clientSecret)`
  - `INFO oidc: the identity provider no longer accepts a session's refresh token; the session was ended and the user must sign in again`

**Cause**

A web session ends at the first of: its **absolute lifetime** (`oidc.sessionMaxLifetime`, 7 days by default, counted from login and never extended by activity), 24 hours without a request, 24 hours since the IdP last vouched for it (it is re-checked about hourly while in use), or a refresh token the IdP refuses. A sign-in after 7 days is therefore expected, not a fault. Sessions created before upgrading to the version with this setting got a 7-day deadline from their login time. A session whose IdP issued no refresh token ends 24 hours after login.

The log lines mean:

- The `WARN` line: the refresh at the IdP failed for a reason other than a dead token (network, timeout, `5xx`, discovery). The session is kept and the request is served; the controller tries again no sooner than a minute later. It repeats while the IdP is unreachable, and users are signed out only if that lasts 24 hours after the session's last successful check. Repeated `WARN` lines for one session while other sessions refresh fine can mean the IdP no longer accepts that user (some IdPs answer an error other than `invalid_grant` when an upstream account was removed); the session then ends within 24 hours. The log fields name the session ID and the reason (`network`, `discovery`, `idp`, `claim`, `decrypt`).
- The `ERROR` line: the IdP rejected the controller's own client (`invalid_client` or `unauthorized_client`), usually a wrong or rotated `oidc.clientSecret`, or a disabled client at the IdP. Sessions are kept, so existing users keep working for up to 24 hours after their last successful check, and then cannot sign in either.
- The `INFO` line and `401 session refresh failed`: the IdP answered `invalid_grant` (the refresh token expired, was revoked, or was used twice by something else), or the stored token is corrupt (it fails its binding, version or key-provider check, for example after switching between the local key and a KMS). That one user signs in again. A wrong key or an unreachable KMS or Vault is not recognised as corrupt: the session is kept with a `WARN` (`reason` `decrypt`) and ends within 24 hours.

**Fix**

- To keep users signed in longer, raise `oidc.sessionMaxLifetime` (or `UNIFIED_OIDC_SESSION_MAX_LIFETIME`) and restart; it applies to new logins. Check the IdP's own refresh token lifetime, which also limits the session (some IdPs expire an unused refresh token after a few days).
- For the `WARN` line, check that the controller can reach `oidc.issuer` (or `oidc.issuerInternal`) and that the IdP is healthy.
- For the `ERROR` line, correct `oidc.clientId` and `oidc.clientSecret`, restart, and check the client at the IdP.
- If sessions end after 24 hours, check that the IdP issues a refresh token for the web client (Dex needs `offline_access` in `oidc.scopes`; Google needs `authParams: {access_type: offline}`). See [Identity providers](../operator-manual/identity-providers.md).

## CLI login and token refresh problems

**Symptom**

One of these appears with `unified-cli login`, `login --browser`, or any command after a login:

- `token refresh failed: <reason>; run "unified-cli login" again` (stderr, printed once per command; the command still runs with the old token and then usually gets `server: unauthorized`, also when the failure happens in the middle of a long `--wait` or `logs -f`)
- `the identity provider issued no refresh token; you will need to log in again when the token expires` (stderr after `login`)
- `login failed: the identity provider returned no id_token. ...` (`login`, device flow): the IdP completed the login but sent only an access token. unified-cd authenticates with the id_token and never accepts an access token, so the login fails instead of saving a credential that would be rejected with 401. Check that the `openid` scope is requested (do not drop it from `oidc.scopes`) and that the issuer is an OpenID Connect provider, not a plain OAuth 2.0 one (GitHub, for example, needs Dex in front)
- `this server does not support browser login for the CLI; upgrade the controller or use the device flow`
- `browser login is not configured on this server`
- `browser login failed: server returned 503: browser login requires the controller key manager`
- `browser login failed: server returned 400: redirect must be http://127.0.0.1:<port>/callback or http://[::1]:<port>/callback`
- `browser login failed: invalid_grant` (the one-time code was already used, expired after 2 minutes, or the PKCE verifier did not match)
- `timed out after 5m0s waiting for the browser login`
- `browser login was refused: access_denied` (or another lowercase code from the IdP)
- the browser shows `confirmation required: open the link printed by unified-cli login --browser on this computer` (HTTP 403 from `/api/v1/auth/cli/browser/continue` or from `/api/v1/auth/oidc-callback`)
- the browser shows `invalid or expired state` (HTTP 400 from `/api/v1/auth/cli/browser/continue` or from `/api/v1/auth/oidc-callback`)
- `this identity provider does not advertise a device authorization endpoint, so the device login is not available; use "unified-cli login --browser" instead`
- `--issuer and --client-id cannot be used when the server relays the device flow`
- `device access token error: invalid_grant` / `device access token error: expired_token`
- `device authentication error: server returned 429` (device start), `token refresh failed: server returned 429; run "unified-cli login" again` (refresh) or `browser login failed: server returned 429` (browser code exchange)
- `warning: could not revoke the refresh token: <reason>` (from `logout`)
- `warning: the identity provider has no revocation endpoint; the refresh token stays valid until it expires` (from `logout`)
- the browser shows a connection error on `http://127.0.0.1:<port>/callback` after the IdP login

**Cause**

- `token refresh failed: invalid_grant`: the refresh token was revoked, expired, or already rotated (for example by another machine, or after `logout`); a user whose IdP session ended also gets this. Other reasons are an unreachable IdP or controller.
- `token refresh failed: identity provider returned no id_token` (direct refresh) or `token refresh failed: invalid_grant` right after a login that did get a refresh token (relay, where the controller answers `invalid_grant` when the refresh response has no id_token): the IdP's refresh response carried an access token but no id_token. unified-cd cannot use an access token as a credential, so the CLI cannot renew its login and you must run `unified-cli login` again each time the id_token expires. Google is the IdP where this is suspected (not verified); see [Google Workspace](../operator-manual/identity-providers.md#google-workspace).
- No refresh token was issued: the IdP issues one only on request. Okta, Entra ID, Keycloak and Auth0 are expected to need `offline_access` (Auth0 also **Allow Offline Access** on the API), and Dex (GitHub, GitLab, Google through Dex) needs it (documented Dex behaviour), in `oidc.scopes`; Google is expected to need `access_type: offline` (and `prompt: consent`) in `oidc.authParams`, or the TV client for the device flow. These vendor behaviors are [unverified](../operator-manual/identity-providers.md#unverified-idp-behavior); see [Identity providers](../operator-manual/identity-providers.md).
- The old-controller message: the controller predates browser login (it answers 401 or 404 to `/api/v1/auth/cli/browser/start`).
- `browser login is not configured`: `oidc.clientSecret` is not set, so browser SSO is off.
- 503 `browser login requires the controller key manager`: the one-time codes are encrypted, so the controller needs its key manager (`UNIFIED_CONTROLLER_KEY_FILE`, or Vault/OpenBao Transit; see [Secrets](../user-guide/secrets.md#setting-unified_controller_key_file-required)).
- 400 on `start` or a refused loopback redirect: the redirect target must be `http://127.0.0.1:<port>/callback` or `http://[::1]:<port>/callback` and the challenge must be a base64url SHA-256 value. Anything else is refused, including `localhost`. A browser on another machine than the CLI cannot reach the CLI's loopback listener (for example over SSH, or a Windows browser opened from WSL when WSL does not forward localhost); use the device flow there.
- Timeout after 5 minutes: the browser never returned to the CLI. Most often the confirmation page was never accepted, or the browser could not reach the CLI's loopback port (SSH sessions and some WSL setups, where the browser is not on the CLI's machine; use the device flow there). Run `unified-cli login --browser` again.
- `browser login was refused: the account belongs to a different identity provider; ...` (error code `account_issuer_mismatch`): see [Login refused: `this account belongs to a different identity provider`](#login-refused-this-account-belongs-to-a-different-identity-provider).
- `browser login was refused: <code>`: the user has no role (`access_denied`; the web login would show `403 forbidden: no role assigned`) or the IdP returned that OAuth error. Check the controller's roles and the IdP, then run `login --browser` again.
- `this identity provider does not advertise a device authorization endpoint ...` (device login): the IdP's discovery document has no `device_authorization_endpoint`, so the device flow cannot work. It is not an outage (an unreachable IdP still fails as before: `device authentication error: server returned 502` via the relay, `OIDC provider discovery error: ...` on the direct path). Use `unified-cli login --browser`, which needs `oidc.clientSecret` on the controller.
- Browser login: the IdP shows a PKCE error (for example `code_challenge` missing or invalid) or the callback answers the fixed body `token exchange failed` (the IdP's error code, for example `invalid_grant`, is only in the controller log, in the `WARN` line `oidc callback: token exchange failed`): the controller sends an S256 PKCE challenge to the IdP and the matching verifier at the code exchange. An IdP client that rejects PKCE parameters is not expected; check the client's PKCE setting (Keycloak "Proof Key for Code Exchange Code Challenge Method": S256 or empty).
- 403 `confirmation required: ...`: the browser that pressed Continue is not the one that opened the start page (the `ucd_cli_login` cookie is missing or belongs to another attempt). It also happens when the link was opened from another program, when cookies are blocked, on plain HTTP without `--insecure-cookies` (the cookie is `Secure`, and with `Secure` cookies it is named `__Host-ucd_cli_login`), or when the host in the address bar is not the host of `oidc.externalUrl`: the cookies are host-only, so the start link must be opened on the `externalUrl` host (use a `--server` with that host; not a second hostname, an IP address or an internal service name). Open the link printed by `unified-cli login --browser` on this computer, in the browser you will use, and press Continue there. Do not continue a link somebody sent you. The same 403 from `/api/v1/auth/oidc-callback` means the IdP returned to a browser that does not hold the `ucd_cli_cb` cookie set by Continue (the IdP link was opened in another browser or profile, or the browser reached the callback on a different host than the one that set the cookie); nothing was sent to the CLI, so run `unified-cli login --browser` again and finish it in the same browser. During a controller rollout from a version that used the plain cookie names, an in-flight `login --browser` can also get this 403 (the old replica set the plain cookie name, the new one reads `__Host-`); retry the login after the rollout has finished.
- 400 `invalid or expired state`: the login attempt is older than 10 minutes (it expires after 10 minutes, together with its cookies), or its state was already used. Run `unified-cli login --browser` again.
- `--issuer and --client-id cannot be used when the server relays the device flow`: the controller holds `oidc.deviceClientSecret`; run `unified-cli login --server <url>` without those flags.
- 400 `invalid_grant` on `/api/v1/auth/cli/browser/exchange`: the code is single use (any attempt consumes it, including one with a wrong verifier) and valid for 2 minutes. Run `login --browser` again.
- 429 `rate_limited`: each relay endpoint is limited per client IP. A 429 while the CLI polls for the device token is retried automatically (it backs off like `slow_down`), so it never shows up there. Behind a reverse proxy or load balancer without `trustedProxies`, every user shares the proxy's address and one bucket.
- A `logout` revocation warning is harmless for the local state (the tokens are cleared anyway); the refresh token stays valid at the IdP until it expires or you revoke it there. `warning: the identity provider has no revocation endpoint; the refresh token stays valid until it expires` means the IdP (or an older controller) offers no revocation endpoint.

**Fix**

Run `unified-cli login` (or `login --browser`) again. For a missing refresh token, change the scopes or `authParams` as above and log in again. For `429`s behind a proxy, set `trustedProxies` to the proxy's address range (see [High availability](../operator-manual/high-availability.md)). Details: [Authentication: CLI login](../operator-manual/authentication.md#cli-login-device-flow).

## Token creation is refused: `cannot create a token`

**Symptom**

`unified-cli token create` (or the Tokens page) fails with one of:

- `cannot create a token: your OIDC token carries no "groups" claim; log in again so the token includes it, then retry` (403; the claim name is your configured `oidc.rolesClaim`)
- `cannot grant role "developer": it exceeds your global role "viewer"; use --permission to grant folder permissions you hold` (400; `(none)` instead of the quoted role for a user with only folder grants)
- `cannot grant permission "secret.write": you do not hold it` (400; for `agent.enroll` the creator must hold `agent.enroll` or `agent.manage`)
- `expiresIn exceeds tokens.maxLifetime (<max>)` / `expiresIn exceeds the 720h limit for the built-in admin account` (400; see [Accounts and the initial admin token](#accounts-and-the-initial-admin-token))
- `unknown service account "<sa>"` / `PATs for the built-in admin account can only be obtained through the initial token or the recovery command` (400; `--account` names no enabled service account, or `admin`)
- `creating a token for another account requires the token.manage or serviceaccount.token permission` (403)
- `cannot create a token: your identity has no account; log in again, then retry` (403)
- `enrollLabels requires the agent.enroll permission` (400)
- `enrollLabels must not contain empty entries` (400)
- `enrollLabels must not contain duplicates` (400)
- `enrollLabels must be a subset of the creating token's enrollLabels` (403; without `agent.manage` you can only grant labels inside your own enrollment-label bound, and no bound means no labels)
- `the server does not support --enroll-label; the token was revoked; upgrade the controller` (CLI, against an older controller)

**Cause**

A PAT belongs to an account and can never exceed it. The first message is a CLI login whose id_token does not carry the roles claim while the config has group-keyed grants. The controller advertises the scopes the device flow must request (`openid`, `email`, `profile` plus the bare `oidc.rolesClaim`, e.g. `groups`, exactly as the browser login does), and a current `unified-cli login` uses them. A CLI built before this behaviour requests only `openid`, `email` and `profile`, so an IdP that emits groups only on request (Dex does) omits the claim; with a config that has no group-keyed grants an absent claim is simply recorded as no groups and creation works. The 400s are deliberate, nothing is silently reduced: ask for a role or permissions you hold. The `enrollLabels` messages come from `--enroll-label` misuse; see [Authorization: Enrollment-only PATs](../operator-manual/authorization.md#enrollment-only-pats).

**Fix**

Upgrade the CLI and run `unified-cli login` again (a browser session or a re-login with a current CLI carries the groups); use `--permission` instead of `--role` when you have no global role. For a folder-only user, `token.create` must be granted in `oidc.permissions.global`.

## Controller logs `dropping log line for sealed run`

**Symptom**

The controller logs `dropping log line for sealed run` (or `dropping log lines for sealed run`).

**Cause**

An agent sent log lines for a run whose logs were already archived (~30 s after the run finished). Log sealing is active whenever an object store is configured, independent of the `--log-trim-days` setting. The archive is the sealed source of truth, so the lines were discarded — storing them would make the run untrimmable and, after a trim, invisible anyway.

**Fix**

Occasional occurrences are expected noise. Common causes include:

- An agent retrying after a network partition (the run was finalized by the stuck-run reaper meanwhile)
- Teardown/buffer flushes arriving later than the archiver delay

If you see a sustained stream of these warnings for the same run, the agent may be stuck and worth restarting.

## A run's log shows `[N log line(s) dropped: controller unreachable]`

**Symptom**

A run's log (on the `stderr` stream, wherever the agent's log pusher for that
step/run was flushing) contains a synthetic line like:

```
[42 log line(s) dropped: controller unreachable]
```

This is distinct from [`dropping log line for sealed
run`](#controller-logs-dropping-log-line-for-sealed-run) above — that one is
logged by the *controller* and means lines arrived too late (after
archival); this one is written into the *run's own log stream* by the
*agent* and means lines never arrived at all.

**Cause**

The agent buffers log lines locally and ships them to the controller in
batches; if the controller is unreachable for a sustained stretch (network
partition, controller restart/outage), the agent keeps the batches it
couldn't send in a bounded in-memory queue (capped at 1MiB). Once that cap
is exceeded, the **oldest** queued batches are evicted to make room for
newer ones — at least the single most recent batch is always kept, even if
it alone exceeds the cap. Rather than let that gap in the run's log pass
silently, the agent counts every discarded line and, on the next flush that
successfully reaches the controller, emits this one synthetic line
reporting exactly how many lines were lost. The counter then resets — if a
second partition causes more drops later in the same run, a second marker
with the new count appears when connectivity next recovers.

**Fix**

The marker itself needs no action — it is a visibility feature, not an
error to fix. It tells you a real gap exists in that step's log around the
time the marker appears (the step almost certainly still ran; only the log
of it is incomplete):

- If the gap coincides with a known controller restart/outage or network
  maintenance window, this is expected — no data beyond the log lines
  themselves was lost (the step's actual execution, its status reports, and
  its artifacts/outputs are unaffected; only the buffered stdout/stderr
  text for that window is gone).
- If you see this marker frequently with no obvious controller-side cause,
  check connectivity and latency between the affected agent and the
  controller — a marginal or high-latency link between them, not the
  controller's own health, is the more likely culprit.
- There is no way to recover the specific dropped lines after the fact; the
  count in the marker is the only remaining record that they existed.

## Controller `/readyz` returns `503 db unavailable`

**Symptom**

`/healthz` returns `200`, but `/readyz` returns:

```text
db unavailable
```

Run, job, agent, claim, or heartbeat requests may stall or fail while the
container still appears alive.

**Cause**

The process is running, but PostgreSQL is unavailable or the API connection
pool cannot provide a connection before the readiness deadline. Pool
exhaustion can result from sizing all controller replicas above PostgreSQL's
`max_connections`; network and database outages produce the same readiness
signal.

**Diagnosis**

Check PostgreSQL activity by state and wait event:

```sql
SELECT state, wait_event_type, wait_event, count(*)
FROM pg_stat_activity
WHERE datname = current_database()
GROUP BY state, wait_event_type, wait_event
ORDER BY count(*) DESC;
```

Compare the controller settings
`UNIFIED_DB_API_MAX_CONNS`, `UNIFIED_DB_BACKGROUND_MAX_CONNS`,
`UNIFIED_DB_LOCK_MAX_CONNS`, and `UNIFIED_DB_LISTEN_MAX_CONNS` across all
replicas with PostgreSQL `max_connections`. The bundled Compose stack uses
`128/32/16/128` per controller and sets the server limit to `1000`.

**Fix**

Restore PostgreSQL connectivity first. If the server is at its connection
limit, reduce per-replica pool maxima or increase `max_connections` with
memory and replica count included in the capacity calculation documented in
[Operations: PostgreSQL connection budgeting](../operator-manual/operations.md#postgresql-connection-budgeting).
Do not rely on `/healthz` for traffic routing; use `/readyz`.

## Controller fails at startup with `schema drift: ... does not exist`

**Symptom**

After upgrading the controller binary/image against an existing database, the
controller **fails fast at startup** (it never finishes booting) with an
error such as:

```
schema drift: schema_migrations.version=7 claims 007_step_call_link is applied,
but step_reports.child_run_id does not exist; migration files were likely
renumbered after this database was migrated - see docs/troubleshooting/controller-and-database.md
("Schema drift") for recovery
```

**Cause**

After running `golang-migrate`'s `Up()`, the controller calls `verifySchema()`
(`internal/store/postgres.go`, `internal/store/verify.go`), which cross-checks
`schema_migrations.version` against a sentinel object (a table, column, or
index) for every migration it claims is applied. `golang-migrate` only
compares version *numbers* — if migration files were renumbered (e.g. an
old incremental series was squashed/re-sequenced) after a database was already
migrated to the old numbering, `migrate up` treats that database as fully
migrated and silently skips the renumbered files, even though their schema
objects were never created. `verifySchema()` catches this by probing for the
actual objects and fails startup immediately with a "schema drift" error
instead of letting the controller boot with a stale schema and fail later,
per-request, with errors like `column "role" does not exist`.

This is exactly the same class of drift described in
[Schema drift (migration renumbering)](#schema-drift-migration-renumbering)
below — see that section for full diagnosis and recovery steps (apply the
missing migration's `.up.sql` by hand, then restart so `verifySchema()`
re-checks and confirms the fix).

## Dev stack: controller container unhealthy, `vendor/modules.txt` errors

**Symptom**

`docker compose up` starts the controller container but it never becomes
healthy, and its logs show something like:

```
inconsistent vendoring in /app:
	github.com/some/module@v1.2.3: is explicitly required in go.mod, but not marked as explicit in vendor/modules.txt

	go mod vendor
to sync the vendor directory.
```

**Cause**

The dev `docker-compose` stack's `air` hot-reload containers mount the repo
into the container (`/app`), including the git-ignored local `vendor/`
directory. If `go.mod`/`go.sum` changed (e.g. after a `git pull` or branch
switch) but the local `vendor/` wasn't regenerated, the in-container Go build
fails with this inconsistency error and the controller never passes its
health check.

**Fix**

```bash
go mod vendor
docker compose restart controller agent
```

## Local Kubernetes won't start (`kubelet is not healthy`)

**Symptom**

Docker Desktop's Kubernetes (kind mode) never comes up, and its logs show:

```
The kubelet is not healthy after 4m0s
```

with the hint `required cgroups disabled` in the underlying error.

**Cause**

The Kubernetes node runs inside WSL2, and the kubelet requires cgroup v2.
WSL2 defaults to cgroup v1 on some installs/kernels, so the kubelet fails
its startup health check.

**Fix**

Edit (or create) `%UserProfile%\.wslconfig` and add the kernel command line
switch to force cgroup v2 — put it on its own line, one key per line:

```ini
[wsl2]
kernelCommandLine = cgroup_no_v1=all systemd.unified_cgroup_hierarchy=1
```

Then restart WSL2 so the change takes effect:

```bash
wsl --shutdown
```

Restart Docker Desktop and re-enable Kubernetes. Verify cgroup v2 is active
from inside any WSL2 distro:

```bash
test -f /sys/fs/cgroup/cgroup.controllers && echo "cgroup v2 active"
```

## Schema drift (migration renumbering)

**Symptom:** the controller exits at startup with an error like:

```
schema drift: schema_migrations.version=7 claims 007_step_call_link is applied,
but step_reports.child_run_id does not exist; migration files were likely
renumbered after this database was migrated - see docs/troubleshooting/controller-and-database.md
("Schema drift") for recovery
```

**Cause:** migration files were renumbered (typically when parallel branches
merged) after this database had already been migrated. golang-migrate compares
only version numbers, so a database whose recorded version matches an older
numbering silently skips the current file with that number.

**Diagnosis:** compare `SELECT version FROM schema_migrations;` against
`internal/store/migrations/`. The startup error names the first migration
whose objects are missing; later ones may be missing too.

**Recovery:**

1. For each missing migration (start with the one named in the error), apply
   its `.up.sql` statements manually, e.g.:

   ```
   psql "$DSN" -f internal/store/migrations/007_step_call_link.up.sql
   ```

2. Leave `schema_migrations.version` as-is when it already equals the highest
   migration number; only the schema objects were missing.
3. Restart the controller. Startup verification re-runs and confirms the fix.

**If the error says `schema_migrations is dirty` instead:**
Either a previous migration attempt crashed midway, leaving the dirty flag set, or another replica's migration is currently in flight (this can happen transiently during a mixed-version rolling deploy). Restart the controller first; if the error persists across restarts, it is the crashed-migration case, not an in-flight one — inspect which statements of the named version actually applied to the schema, repair them manually to a consistent state, then clear the flag with golang-migrate's `force` command or `UPDATE schema_migrations SET dirty = false` once the schema matches the version number. Then restart the controller.

## AppSource or `git://` template fails with `SSH host key verification failed`

**Symptom:** an AppSource shows `Failed` with a last error, or a run's `git://` template resolution fails, containing:

```
SSH host key verification failed: the server's host key does not match the pinned or previously trusted key
```

**Cause:** the controller verifies SSH host keys. Either the GitCredential's `spec.knownHosts` does not list the key the server presents, or (with no `knownHosts`) the server's key differs from the one the controller trusted on first use (`--git-known-hosts-file`). This is also what a man-in-the-middle looks like, so confirm the new fingerprint with the Git host before accepting it.

**Fix:** if the key legitimately changed, update `spec.knownHosts` on the GitCredential (`ssh-keyscan -t ed25519 <host>`), or remove the stale line for the host from the controller's known_hosts file and let it trust the new key on next contact.

## AppSource fails with `git operation timed out` or `repository exceeds the size limit`

**Symptom:** an AppSource is `Failed` and its `lastError` (or a `git://` template resolution error) contains `git operation timed out after 5m0s` or `repository exceeds the size limit (limit 1073741824 bytes ...)`.

**Cause:** the controller bounds every git operation it runs. A slow or hung remote (network stall, a prompt waiting on a firewall, an unreachable host) hits the timeout and the git process tree is killed so it cannot block other AppSources. A repository larger than the size limit is aborted while it is still downloading.

**Fix:** check connectivity to the repository from the controller host. For a legitimately slow or large repository raise `UNIFIED_GIT_TIMEOUT` (Go duration) or `UNIFIED_GIT_MAX_REPO_BYTES` (`0` disables the size limit), or point the AppSource at a smaller repository or path. See the [configuration reference](../reference/configuration.md#controller-environment-variables).

## Saving a GitCredential or secret fails with `is already used by`

**Symptom:** `unified-cd apply`, the API or a GitOps sync answers HTTP 409 with one of:

```
name "<name>" is already used by a StoredSecret; a GitCredential with jobAccess shares the secrets namespace
name "<name>" is already used by a GitCredential with jobAccess
```

**Cause:** a GitCredential with `jobAccess` is handed to jobs through `.Secrets`, so it shares one namespace with StoredSecrets. The first message appears when you upsert such a credential whose `metadata.name` is already a StoredSecret; the second when you set a secret whose name is already a `jobAccess` GitCredential.

**Fix:** pick a different name. For the first case, name the credential differently from the secret that holds its private key (for example `gh-app-release` for the credential and `gh-app-release-key` for the `secretRef`). If the name is already in use by an older secret, delete that secret first with `unified-cli secret delete <name>` once nothing references it.

## AppSource skips a file or a document of a file

**Symptom:** a resource in the repository is not applied, the AppSource still shows as synced, and the controller log contains one of:

```
appsource reconciler: invalid YAML stream, skipping whole file  appsource=my-src file=jobs/all.yaml document=2 error=...
appsource reconciler: pruning skipped because a file with an invalid YAML stream was skipped; previously managed resources are kept until it parses again  appsource=my-src skippedFiles=1
appsource reconciler: failed to apply resource, skipping  appsource=my-src file=jobs/all.yaml document=3 kind=Job resource=build error=...
appsource reconciler: duplicate resource, keeping first  name=my-src kind=Job resource=build file=jobs/all.yaml document=2
```

**Cause:** a file may contain several `---` separated documents, and each is applied on its own. `document` is the 1-based position in the file, counting empty documents. A document that fails to parse or validate, or that repeats an earlier `{kind, name}`, is skipped alone. A YAML syntax error anywhere in a file skips the whole file (even the documents before the error), so a file is never half-applied. While any file is skipped for a YAML syntax error, the sync prunes nothing (the second log line above): the managed list records only each resource's kind and name, not its file, so every resource that was not re-applied is kept and stays tracked, even with `syncPolicy.prune: true`. Normal pruning resumes on the first sync in which every file parses. A single document that fails to parse or validate (the `failed to apply resource` line) is different: it is not applied, and with `syncPolicy.prune: true` the resource of the same kind and name that was applied before is pruned like one removed from the repository.

**Fix:** correct the document named in the log line (`unified-cli apply -f <file> --dry-run` validates a file locally), then push again.

## AppSource or `git://` template fails with `get git credential` or `no encryption key configured`

**Symptom:** an AppSource shows `Failed`, or a run's `git://` template resolution fails, with a last error containing one of:

```
failed to resolve credential: get git credential for host "<host>": ...
get git credential: ...
GitCredential "<name>" for host "<host>": no encryption key configured
GitCredential "<name>" for host "<host>": get secret "<secretRef>": ...
GitCredential "<name>" for host "<host>": decrypt secret "<secretRef>": ...
```

**Cause:** the controller could not read or decrypt the credential for the host. Earlier releases ignored such an error for `token` and `sshKey` credentials and fetched anonymously, which hid a broken credential until the private repository answered `404` or `authentication failed`. The failure now stops the sync (an AppSource is retried on its next pass; a `git://` template resolution is retried until `UNIFIED_GIT_RESOLVE_DEADLINE`). `no encryption key configured` means a GitCredential exists but the controller has no key manager (no `UNIFIED_CONTROLLER_KEY_FILE` or `UNIFIED_KMS_URI`), so it cannot decrypt `secretRef`.

**Fix:** restore the database or key access that the message names, configure the controller key source, or re-create the StoredSecret named by `secretRef` (`unified-cli secret set <name> ...`). If the repository is public and the credential is not needed, delete the GitCredential.

## AppSource with an `git@host:org/repo` URL now uses its GitCredential

**Symptom:** after an upgrade, an AppSource whose `repoURL` is in scp form (`git@github.com:org/repo.git`) starts authenticating with the `sshKey` GitCredential for that host, or fails with `SSH host key verification failed` or an authentication error where it previously synced anonymously.

**Cause:** the controller used to find a GitCredential only for `scheme://host/...` URLs, so an scp-form `repoURL` ignored the credential for its host. It now extracts the host from `user@host:path` too and uses the matching credential. A `githubApp` credential still needs an `https://` `repoURL` (`GitCredential "<name>" (githubApp) needs an https repoURL`).

**Fix:** if the credential is the right one, no action is needed (pin `spec.knownHosts` to avoid trust on first use). If the AppSource should stay anonymous, set `controllerUse: false` on that credential, or use a host-specific credential for the repositories that need it.

## A GitHub App job token fails with `no repository of the installation matches`

**Symptom:** a run fetching a GitHub App job token fails (HTTP 502 on the agent's secrets fetch) with:

```
github app "<credential>": no repository of the installation matches <pattern>
github app "<credential>": no repository of the installation matches the request
```

**Cause:** only job tokens expand `jobAccess.repositories` patterns, so only they produce this error. A pattern in the credential's `jobAccess.repositories` matches no repository in the App installation's repository list. Typical reasons: the App is installed only on selected repositories, a `owner/prefix*` pattern matches nothing, or the credential points at the wrong installation (`installationId`).

**Fix:** add the repository to the installation (GitHub: the App's installation settings, Repository access), fix the pattern in `jobAccess.repositories`, or correct `githubApp.installationId`. The error never contains a token or the private key.

**Controller fetches (AppSource sync, `uses:`)** name one concrete repository and never expand patterns. When that repository is not in the installation they fail with GitHub's own answer instead, for example:

```
github app "<credential>": look up installation for "<owner>": HTTP 404: Not Found
github app "<credential>": create installation token: HTTP 422: <GitHub's message>
```

The first appears when the installation is looked up (no `installationId`), the second typically when `installationId` is set. The fix is the same: add the repository to the installation, or point the credential at the right installation. A `create installation token: HTTP 404` for a looked-up installation (the App was reinstalled) clears the cached installation, so the next attempt succeeds.

## Saving a GitCredential fails with `mixes "owner/*" with other patterns`

**Symptom:** `unified-cd apply`, the API or a GitOps sync rejects a `githubApp` credential with:

```
spec.jobAccess.repositories ["acme/*" "acme/app"] mixes "owner/*" with other patterns; use "owner/*" alone for every repository of the installation
```

**Cause:** `owner/*` already asks for every repository of the installation, so listing it together with other names is ambiguous and is rejected rather than widened.

**Fix:** keep only `owner/*`, or drop it and list the repositories or `owner/prefix*` patterns you need.

## Saving a GitCredential fails with `is the private key of GitHub App credential`

**Symptom:** `unified-cd apply`, the API or a GitOps sync answers HTTP 409 with one of:

```
secretRef "<secret>" is the private key of GitHub App credential "<credential>"; a token or sshKey GitCredential cannot use it
secretRef "<secret>" is already used by <token|sshKey> GitCredential "<credential>"; a GitHub App private key cannot be shared with a token or sshKey GitCredential
```

or an AppSource sync or `git://` template fetch fails with:

```
GitCredential "<name>" for host "<host>": secretRef "<secret>" is the private key of GitHub App credential "<credential>" and is never used as a token or SSH key
```

**Cause:** a `token` or `sshKey` credential sends its secret to the git host as a password or SSH key, so it may not name the StoredSecret that holds a GitHub App private key: the key never leaves the controller. The first message appears when you save the `token`/`sshKey` credential, the second when you save the `githubApp` credential, and the third when such a pairing already exists in the store (for example from before this check).

**Fix:** give each credential its own StoredSecret: store the PAT or SSH key under a different name (`unified-cli secret set <new-name>`) and point the `token`/`sshKey` credential's `secretRef` at it, or delete the credential that should not use the key.

## Applying a job fails with a metric conflict

**Symptom:** `unified-cd apply`, the API or a GitOps sync rejects a job with HTTP 400 and one of:

```
metric "<name>" conflicts with job "<job>": <type|labels|help|buckets|realtime> differ
metric "<name>" conflicts with job "<job>": family differ (both expose <family>)
metric "<name>" exposes <family>, which collides with a built-in metric
```

Inside one job, the same rules fail with `spec.metrics...: metric "<name>" is defined with a different <type|labels|help|buckets|realtime> than at <path>; the same name must have the same shape within a job` or `metric "<name>" exposes <family>, which collides with metric "<other>"`.

**Cause:** job-defined [custom metrics](../user-guide/writing-jobs/custom-metrics.md) share one namespace on `/metrics`. Two definitions with the same `name` must agree on type, label keys, help, buckets and `realtime`; two different names may not expose the same family (a counter `x` and a gauge `x_total` both produce `unifiedcd_job_x_total`; a histogram `x` also owns `x_bucket`, `x_sum` and `x_count`); and nothing may collide with a built-in `unifiedcd_*` metric.

**Fix:** rename the metric, or make the definitions identical. To change the shape of a metric shared by several jobs, change every job that uses it. The job named in the message is the other owner of the name.

## Custom metric samples are missing (`series_cap`, `conflict`)

**Symptom:** a job's `unifiedcd_job_*` series is missing or stops updating, and `unifiedcd_custom_metric_errors_total{metric="unifiedcd_job_...",reason="..."}` increases.

**Cause and fix by `reason`:**

- `series_cap`: the metric already has `customMetrics.maxSeriesPerMetric` series (default 1000) on that replica, so samples with a new label combination are dropped; existing series keep updating. Remove high-cardinality labels (never label with `.Run.ID`), raise the cap, or wait for old series to expire after `customMetrics.ttl`.
- `conflict`: the definition in use disagrees with the one already exposed, or its family collides with another custom metric. It also appears for up to about 30 seconds on other replicas after a shape change is applied. If it persists, look for two jobs using the name differently.
- `template` or `value`: a `when`, label or value template failed, or the value was not a finite number (negative for a counter). Check the definition against the [template context](../user-guide/writing-jobs/custom-metrics.md#template-context); step-level fields do not exist in `spec.metrics`.
- `db`: the controller could not read or write gauge rows; check the controller log for `metrics: list custom gauges`, `metrics: list custom realtime gauges` and `metrics: apply custom gauge` warnings, and database health.

Steps that were interrupted do not emit step-level metrics; that is not an error.

## CLI header command errors

**Symptom**

`unified-cli` fails before or instead of reaching the controller when `headerCommands` is set in the CLI config file, with one of these (`X` is the header, `y` the command's first word):

- `header X: command "y" failed: exit status N`
- `header X: command "y" timed out after 30s`
- `header X: command "y" produced empty output`
- `header X: command "y" output contains a line break or NUL byte`
- `header X: no server URL configured, refusing to send command-produced headers`
- `headerCommands[N] (Header): prefix must not contain a line break or NUL byte` (config validation)

**Cause**

The command ran lazily on the first request that needed the value and failed. It exits non-zero (for example `gcloud` is not logged in), takes longer than `timeout` (default 30s), prints nothing, or prints more than one line (a progress message on stdout, a trailing line break inside the value). Arguments and output are never part of the error. The last message means no `server` is known (no `--server`, `UNIFIED_SERVER` or config `server`), so the CLI refuses to send a credential to a host it cannot identify; static `headers` still work.

The CLI passes its own stdin to the command. A command that reads stdin (for example `echo $PAT | unified-cli login`, or the git credential helper) can consume the piped input and then fail or return nothing; prefer commands that do not read stdin (`gcloud` does not).

**Fix**

Run the command from the config file by hand and fix its output: stdout must be one non-empty line, with diagnostics on stderr (shown on your terminal). Raise `timeout` if the command is legitimately slow. Set `server`. On Windows write `["powershell", "-NoProfile", "-Command", "..."]` or `["cmd", "/c", "..."]` for a shell command; `["gcloud", ...]` works directly. See [CLI: Header commands](../reference/cli.md#header-commands).

## A 401 from an authenticating proxy looks like a revoked unified-cd token

**Symptom**

A CLI command fails with `server: unauthorized` (or `401`) and you cannot tell whether the proxy in front of the controller (Google IAP, Cloudflare Access) or unified-cd rejected it.

**Cause**

Both answer 401. After a 401 the CLI re-runs the header commands and replays the request once, but only if the cached command value is older than 60 seconds; a fresher value is assumed good and the 401 is returned as it is. So a revoked unified-cd token costs at most one command run per minute, and a freshly minted but wrong proxy credential keeps failing without re-running the command.

**Fix**

Run the `headerCommands` command by hand and check the proxy accepts its output (for example `curl -H "Header: value" <server>/healthz`), and check the proxy's own logs for the rejected credential. If the proxy lets it through, the unified-cd token is the problem: run `unified-cli login` again.

## `unified-cli login --browser` says `this server does not support browser login for the CLI` behind a proxy

**Symptom**

`unified-cli login --browser` fails with `this server does not support browser login for the CLI; upgrade the controller or use the device flow`, although the controller is current.

**Cause**

The CLI first asks the controller's browser-login start endpoint once, and treats a 401 or 404 as an old controller. When the controller sits behind IAP or another authenticating proxy and the proxy rejects the CLI's credential, the proxy's 401 is read the same way, so the message is misleading.

**Fix**

Check the `headerCommands` credential first (run the command by hand; look in the proxy logs). Once the proxy accepts the request, the same command works. See [Controller behind an authenticating proxy](../operator-manual/authenticating-proxy.md).
