# Identity provider setup

This page is a per-IdP recipe book for single sign-on and authorization: how to register unified-cd in your identity provider, how to make the IdP put a group or role claim into the ID token, and what to write in the controller's `oidc:` block (`roleMap` / `userMap` / `defaultRole` for the global role, `oidc.permissions` for matrix grants).

It does not repeat the permission catalogue or the resolution rules. For those, see [Authorization](authorization.md) and [Authentication](authentication.md).

> Vendor consoles change often. Menu names below are indicative and vary by product version; the **claim names, scopes and value shapes** are the load-bearing parts. Check the vendor links in each section when a menu does not match.

## How unified-cd reads identity (what every IdP must satisfy)

These points come from the controller implementation and decide what a working IdP setup looks like.

- **One issuer.** unified-cd is a relying party for exactly one `oidc.issuer`. To combine several sources (for example GitHub plus Google), put Dex in front. See [Dex as broker](#dex-as-broker).
- **Two clients.** A **confidential** web client (`clientId` / `clientSecret`) for the browser Authorization Code flow, and a **public** client without a secret (`deviceClientId`) for the CLI device flow (RFC 8628). If `deviceClientId` is unset the CLI falls back to `clientId`, which only works when the IdP lets a confidential client run the device flow without sending the secret (most do not). If the device client has a secret (Google's "TVs and limited-input devices" client does), set `oidc.deviceClientSecret` (`UNIFIED_OIDC_DEVICE_CLIENT_SECRET`): the controller then relays the CLI's device login, token refresh and logout revocation and adds the secret itself, so it never reaches the CLI. See [Authentication: CLI login](authentication.md#cli-login-device-flow).
- **Redirect URI.** Register exactly one URI for the web client: `<base>/api/v1/auth/oidc-callback`, where `<base>` is `oidc.externalUrl` (`UNIFIED_OIDC_EXTERNAL_URL`) if set, otherwise `http://<request host>` (the controller then logs a startup warning; do not rely on this in production). Behind TLS or a reverse proxy, set `externalUrl` to the public `https://` URL so the registered URI matches. The CLI device flow sends no redirect URI of its own.
- **Claims come from the ID token only.** The controller reads the roles claim from the verified ID token. It does not call the `userinfo` endpoint and does not read the access token. A claim that the IdP only exposes through `userinfo` or the access token is invisible to unified-cd.
- **Claim name lookup.** `rolesClaim` is first looked up as an exact top-level key of the ID token, so namespaced URL claims (Auth0) such as `https://example.com/roles` work even though they contain dots. Only when no such key exists is the name read as a `.`-separated path into nested objects: `realm_access.roles` reads the `roles` member of the `realm_access` object (Keycloak's default realm roles). The exact key always wins when both exist. A missing segment, or a leaf that is an object, yields no values. The default is `groups`.
- **Accepted value shapes.** A JSON array of strings, or a single string, which is treated as one value. A comma- or space-separated string is **not** split: `"a b"` is the one value `a b`. Non-string array elements are dropped.
- **Scopes requested.** `openid`, `email`, `profile`, plus the roles claim itself as an extra scope when the claim name contains none of `/`, `:` and `.` (`rolesClaim` unset means `groups`, so an unset claim also requests the scope `groups`; `groups` adds the scope `groups`, `roles` adds the scope `roles`; a namespaced Auth0 claim or a nested path such as `realm_access.roles` adds nothing). The CLI reads the same list from `GET /api/v1/auth/oidc-config` (`scopes`). To change this, set `oidc.scopes` (YAML list, or `UNIFIED_OIDC_SCOPES` comma-separated): when non-empty it is requested exactly, in order, with `openid` prepended if missing and duplicates dropped, and the automatic `rolesClaim` scope is **not** added. Use it when the IdP rejects the extra scope, or when you need a scope the default list lacks. The extra scope is derived from the claim name alone: the controller does not know whether the IdP defines a scope with that name. IdPs that emit the claim without any scope of that name (Entra ID with `roles`, GitLab with `groups_direct`) are expected to reject, or at best ignore, the bare scope, so the Entra ID and GitLab examples below set `scopes` explicitly; keep that line when you copy them. Each entry is one scope; an entry containing whitespace (for example `"openid email profile"`) is a startup error. The CLI device flow uses the same override through `/api/v1/auth/oidc-config`. When the roles claim only appears if its scope is requested (Dex `groups`, Okta `groups`), keep that scope in the list yourself.
- **Identity matching.** `userMap` and `permissions.*.users` match the token's `email` and its `sub`. **Case:** an `email` key (one containing `@`) matches the email case-insensitively **only when the token carries `email_verified` and it is true** (the JSON boolean `true` or the string `"true"`), so `Alice@Example.com` in `userMap` matches a token carrying `alice@example.com` and `email_verified: true`; an exact-case entry wins when both exist. When the token has an `email` but no `email_verified` claim (or a value of another type), the email is still used, but a key must match it exactly, case included: an IdP that never says an address is verified gives no basis for treating `Alice@Example.com` and `alice@example.com` as the same person (a user who can register a case variant of someone else's address could otherwise inherit that person's role). On such an IdP, write the keys in the exact case the IdP sends, or key them by `sub`. The same rule applies to sessions, PATs and `unified-cli authz explain`: the controller stores whether the email was verified at the person's last login (migration 041, `accounts.email_verified`), the flag is written at each login (browser, CLI and bearer id_token), not by the silent session refresh, so a session keeps the value of its person's last login. An account last seen before that migration counts as not verified until the person logs in again, so a case-variant key stops matching their sessions and PATs until then. That is stricter for grants (`permissions.*.users` entries, `userMap` promotions) but would be looser for a `userMap` demotion or `deny` entry, because the person would fall through to `roleMap` or `defaultRole`. To prevent that, a `userMap` key that matches an unverified email only by case is applied as a cap: a `deny` key denies, and any other key gives the lower of its role and the role the person would otherwise get. `permissions.*.users` entries that match only by case grant nothing. During a rolling upgrade, an old replica that handles a login updates the email but not the flag, so a stale `true` can sit next to a new email until the person's next login on an upgraded replica. Case folding is ASCII only (an address containing non-ASCII characters is matched exactly), and the controller logs a warning at startup when two `userMap` or `permissions.*.users` email keys differ only by case. In `userMap`, an email match (exact or case-folded) is tried before a `sub` key, so a case-insensitive email match now wins over an exact `sub` key for the same person; before this check an email miss fell through to the `sub` key. `sub`, group and role values (`roleMap`, `permissions.*.groups`) are always matched exactly. If the token has no `email`, the controller uses `sub` in its place, and that fallback is also matched exactly. `unified-cli authz explain --user <value>` applies the same rule: when `<value>` is the sub or the stored email of a known account it uses that account's stored identity and its verified flag, and otherwise it matches the value exactly (an explanation never folds case for a person the controller has not seen log in). This also applies when the IdP's `sub` is itself the email address: with `email` equal to `sub`, matching stays case-sensitive. **Display name:** the name shown for a user is the `email`, or the `sub` when the token has none; `preferred_username` and `name` are not read, and are never used for matching. Entra ID tokens carry no `email` unless the optional `email` claim is added to the app registration (Token configuration), so without it users appear as their `sub` (an opaque ID). **`email_verified`:** when the token carries `email_verified` and it is `false` (the JSON boolean `false` or the string `"false"`), the email is not used for matching at all: the identity falls back to `sub`, so a `userMap` or `permissions.*.users` entry keyed by that email does not apply (an entry keyed by `sub` still does). A `true` value, an absent claim, or a value of any other type (for example a number) leaves the email usable; only `true` additionally allows the case-insensitive match described above. This applies to browser login, CLI login and OIDC bearer tokens alike. **Upgrading:** sessions and personal access tokens created before this check keep the email they stored at login, and it is not re-evaluated. If you use email-keyed `userMap` or `permissions.*.users` entries with an IdP that sends `email_verified: false`, delete the existing PATs after upgrading (`unified-cli token list`, then `unified-cli token delete`; a caller with `token.manage` sees every user's tokens) so owners create them again from a fresh login. There is no bulk session revocation: a browser session ends when its user logs out, when it has been unused for 24 hours, when the IdP has not vouched for it for 24 hours (it is re-checked about hourly while in use), or at its absolute lifetime (`oidc.sessionMaxLifetime`, 7 days by default), so ask affected users to log out and back in. An IdP that never sends `email_verified` is not protected by this check (its emails are matched exactly, not case-insensitively), so only use such an IdP where users cannot choose an unverified email address of their own.
- **Group changes** reach unified-cd at the next browser login (the ID token is re-issued then) and on silent session refresh, which happens when a request finds the session was last verified at the IdP an hour ago or more. A refreshed ID token without the claim means no groups (the stored groups are cleared), except when it signals a groups overage (the stored groups are kept) or when the refresh returns no verifiable ID token (the stored groups are kept). CLI id_tokens carry the groups from login time until they expire; a CLI that refreshes its token gets the IdP's new id_token, so group changes reach it at the next refresh. The refresh itself does not decide admission, but every request is evaluated against the claims the session (or the CLI's id_token) carries at that moment: a user whose claims no longer map to a role gets `403 forbidden: no role assigned` on the next request.
- **Refresh tokens (CLI).** The CLI refreshes its id_token automatically only when the IdP issued a refresh token at login. IdPs are generally expected to issue one only when asked: the per-IdP sections below add `offline_access` to `oidc.scopes` for Okta, Entra ID, Keycloak, Auth0 and Dex (GitHub, GitLab and Google through Dex), and `access_type=offline` to `oidc.authParams` for Google (see [Unverified IdP behavior](#unverified-idp-behavior)). Without a refresh token `unified-cli login` still succeeds but warns `the identity provider issued no refresh token; you will need to log in again when the token expires`.
- **`authParams`.** `oidc.authParams` (config file only) adds extra query parameters to the authorization request of the web login and of `unified-cli login --browser`. The names `client_id`, `redirect_uri`, `response_type`, `scope`, `state`, `code_challenge`, `code_challenge_method` and `nonce` are reserved; setting one is a startup error.

### Unverified IdP behavior

unified-cd's own behavior on this page (which scopes and query parameters it sends, what it does with the tokens it gets back) follows from the code. What each **identity provider** does with them has **not been tested against a real tenant**; it comes from general knowledge of the vendors' documentation. Steps marked *(unverified)* depend on it:

- Okta, Entra ID, Keycloak, Auth0 and Dex issue a refresh token only when the `offline_access` scope is requested, and the vendor-side switches named in the steps (Okta **Refresh Token** grant type, Keycloak `offline_access` role, Auth0 **Allow Offline Access** on the API) are what is needed to allow it.
- Google returns a refresh token to a web client only with `access_type=offline` (and `prompt=consent` on repeat logins), and issues one for the TV client's device flow.
- Google's TV client accepts only a small scope set, and rejects the extra `groups` scope the default list adds.
- Entra ID resolves unprefixed scope names such as `roles` or `groups` against Microsoft Graph and may reject them; GitLab defines no scope named `groups_direct`.
- Google may omit the `id_token` from a refresh response (the docs below assume it is returned). unified-cd cannot work with only an access token: see [Google Workspace](#google-workspace).
- Google's id_token lifetime is about 1 hour.
- Google, Okta, Entra ID and Dex return a new id_token when a refresh token is used.

Test a login, `login --browser` and a refresh in a non-production tenant first. If a login prints the "issued no refresh token" warning, check these settings first.

## Which topology to choose

| Situation | Recommendation |
|---|---|
| One OIDC-compliant IdP that can emit a flat top-level `groups`/`roles` claim in the ID token (Okta, Keycloak, Auth0, Entra with App Roles) | Direct to the IdP. |
| GitHub | Dex only. GitHub is not an OIDC provider. |
| Google Workspace groups | Dex only (Google emits no groups claim). Google sign-in and `unified-cli login` without groups work directly; see the [Google Workspace](#google-workspace) section. |
| Several sources at once, or you want to normalise group value shapes | Dex. |
| GitLab, when you need ancestor groups or the device flow | Dex (see the GitLab section). |

## Dex as broker

[Dex](https://dexidp.io/) is an OIDC provider that federates other identity sources through connectors and issues its own ID tokens. unified-cd points `oidc.issuer` at Dex; each connector builds the `groups` claim for its source. The repository ships a development Dex setup (`dex-config.sso.yaml`, `docker-compose.sso.yml`); see [Authentication](authentication.md#sso-setup-oidc-dex).

A production Dex needs two static clients (or an equivalent client store):

```yaml
# dex config (excerpt)
issuer: https://dex.example.com
staticClients:
  - id: unified-cd
    name: unified-cd
    secret: <web-client-secret>
    redirectURIs:
      - https://unified-cd.example.com/api/v1/auth/oidc-callback
  - id: unified-cd-cli
    name: unified-cd CLI
    public: true
    redirectURIs:
      - https://dex.example.com/device/callback
```

```yaml
# unified-cd controller config
oidc:
  issuer: https://dex.example.com
  externalUrl: https://unified-cd.example.com
  clientId: unified-cd
  clientSecret: <web-client-secret>
  deviceClientId: unified-cd-cli
  rolesClaim: groups
  scopes: [openid, email, profile, groups, offline_access]
```

Notes:

- Dex only emits `groups` when the client requests the `groups` scope. unified-cd does that automatically while `rolesClaim` is `groups` or unset, but only when `oidc.scopes` is not set.
- Dex issues a refresh token only when the client requests `offline_access` (documented Dex behaviour). The default scope list does not include it, so set `oidc.scopes` as in the example above. `scopes` replaces the default list, so it keeps `groups` too. Without `offline_access` the CLI warns that no refresh token was issued and you must log in again each time the id_token expires, and a web session cannot be refreshed: it ends 24 hours after login (or at `oidc.sessionMaxLifetime` if that is shorter) instead of lasting up to `oidc.sessionMaxLifetime`. Dex's `offline_access` is also what the `oidc.scopes` examples in the GitHub, GitLab and Google-through-Dex sections below use.
- Dex's device-flow callback is `/device/callback` on the Dex host (in the bundled development setup the controller proxies `/dex/*` and `/device/callback`). Keep the public client's `redirectURIs` in line with the Dex version you run.
- Dex reads its configuration at startup; restart it after editing.
- **Do not rename or replace a connector casually.** Dex builds the `sub` it issues from the connector ID and the user's ID at that connector (Dex behaviour, not verified here), so changing a connector's `id` is expected to change every user's `sub`. unified-cd matches accounts by `sub` (and binds each to its issuer), so each person would sign in as a new account and their existing PATs would stay with the old one; email-keyed `userMap` entries keep working, `sub`-keyed ones do not. See [Switching identity providers](authentication.md#switching-identity-providers).
- Group value shape depends on the connector. The sections below give the shape per connector.

---

## Microsoft Entra ID

**Value shapes.** The `groups` claim carries group **object IDs (GUIDs)** by default. App Roles arrive in the `roles` claim as the role's **value** string (for example `team-a`).

**Recommended: App Roles** (small, stable, readable, and immune to the groups overage described below).

IdP side (menu names vary by version):

1. In the Entra admin center, **App registrations > New registration**. Platform **Web**. Redirect URI: `https://unified-cd.example.com/api/v1/auth/oidc-callback`. Create a client secret under **Certificates & secrets**.
2. Under **App roles**, create roles for users and groups (for example values `admin`, `team-a`, `team-b`).
3. In **Enterprise applications > (your app) > Users and groups**, assign users or groups to those roles. Assigned app roles appear in the ID token's `roles` claim.
4. For the CLI, use the **same** registration: under **Authentication**, turn **Allow public client flows** on (Entra's device code flow needs a public client). Leave `deviceClientId` unset, or set it to the same application ID: the CLI then falls back to `clientId`, and the CLI runs the device flow as a public client, sending no client secret (the CLI sends none itself; whether Entra accepts that for your registration depends on **Allow public client flows**, which is unverified here). According to Microsoft's documentation (not verified here), this setting enables public-client grants for the application ID, which includes the resource-owner password credentials (ROPC) grant: a client that knows a user's username and password can ask Entra for tokens for this registration without the client secret, and ROPC cannot satisfy MFA. To restrict it, use Conditional Access (for example require MFA for the application, or block legacy authentication flows and the device code flow except from managed devices or trusted locations) as described in Microsoft's Conditional Access documentation, and check what your tenant policies already cover. Entra returns no `verification_uri_complete`, so `unified-cli login` prints the plain verification URL (for example `https://microsoft.com/devicelogin`) and the user code; open the page and type the code there.
5. *(Unverified)* For CLI token refresh, add `offline_access` to `oidc.scopes` (the example below does). Entra is expected to issue no refresh token without it, in which case the CLI asks for a new login when the id_token expires.

One registration for both flows is recommended because a person then has one `sub` and one set of app roles whichever way they sign in. Entra's `sub` is documented by Microsoft as pairwise, unique per user **and per application**, so a **second registration** for the CLI (still possible, for example if you do not want a public-client flow on the web app) has these consequences:

- Browser tokens and CLI tokens carry different `sub` values for the same person. unified-cd matches accounts by `sub` within one issuer ([Switching identity providers](authentication.md#switching-identity-providers)), so the person gets two human accounts with separate PATs, and a `userMap` or `permissions.*.users` entry keyed by `sub` matches only one of them. Entries keyed by email are unaffected.
- The `roles` claim lists the app roles of the application the token was issued for, so the app roles must be **defined and assigned on the second registration too**, or CLI tokens carry no `roles` claim and the user is refused or falls back to `defaultRole`. (Microsoft's per-application role behaviour is stated here from its documentation and was not verified against a tenant.)

Set `deviceClientId` to the second registration's application ID in that case; the controller accepts ID tokens issued to either client.

unified-cd config:

```yaml
oidc:
  issuer: https://login.microsoftonline.com/<tenant-id>/v2.0
  externalUrl: https://unified-cd.example.com
  clientId: <application-id>
  clientSecret: <client-secret>
  # deviceClientId: <application-id>   # optional: the CLI falls back to clientId; set it only for a second registration
  rolesClaim: roles
  # Without this line unified-cd would request a scope named "roles" (see "Scope name" below).
  scopes: [openid, email, profile, offline_access]
  roleMap:
    admin: admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          team-a: developer
      team-b:
        groups:
          team-b: developer
```

**Alternative: groups claim.** Under **Token configuration > Add groups claim** choose the group types. For tenants with many groups prefer **Groups assigned to the application**. Values are GUIDs, so:

```yaml
oidc:
  rolesClaim: groups
  permissions:
    folders:
      team-a:
        groups:
          "11111111-2222-3333-4444-555555555555": developer   # object ID of the team-a group
```

Gotchas:

- **Groups overage.** A JWT carries at most 200 groups. Beyond that Entra drops the `groups` claim and puts a link in `_claim_names` / `_claim_sources` instead. unified-cd does not follow that link (there is no Microsoft Graph call), so the user appears to have no groups. unified-cd detects the overage (the token has no `rolesClaim` values and carries `_claim_names` with a key named like `rolesClaim`, default `groups`, or, only when `rolesClaim` is `groups`, `hasgroups: true`), lets the login continue with no group values, and logs this warning with the attributes `sub` and `rolesClaim` (never the email or the token):

    ```
    oidc: the identity provider reported a groups overage; group-based roles and permissions are not applied for this login (see identity-providers.md "Entra ID")
    ```

    The warning is logged once per evaluation of a token: at login, at each silent session refresh, and, for CLI bearer id_tokens (which are evaluated on every API request), at most once per user every 10 minutes. The user is then admitted or denied by `userMap`, `permissions.*.users` and `defaultRole` alone. The fix is on the Entra side: use App Roles, or limit the `groups` claim to **Groups assigned to the application** in the app registration's token configuration so that the token stays under the limit (see [Entra optional claims](https://learn.microsoft.com/en-us/entra/identity-platform/optional-claims)).
- **GUIDs vs names.** Without extra configuration the claim contains GUIDs, not names. Comment your config with the group names. Entra can emit on-premises `sAMAccountName` values for synced groups through the `groups` optional claim, and cloud group display names with the `cloud_displayname` option together with "groups assigned to the application". Prefer GUIDs or App Roles unless you need names.
- **Multi-tenant authorities are not supported.** `oidc.issuer` must be the tenant-specific issuer (`https://login.microsoftonline.com/<tenant-id>/v2.0`). The `common` and `organizations` authorities do not work: their discovery document names a templated issuer (`https://login.microsoftonline.com/{tenantid}/v2.0`) that does not match the configured URL, so the controller's provider discovery fails and web login returns an error; Microsoft documents that tokens carry the signing-in user's own tenant as `iss`, which a single configured issuer cannot match. Use the tenant ID (GUID) of the tenant whose users should sign in. (The discovery content is stated from Microsoft's documentation; the issuer check is the controller's, via its OIDC library.)
- **Scope name.** By default unified-cd adds `rolesClaim` as a scope (`roles` or `groups`) because it is a bare word, so a config that sets `rolesClaim: roles` and no `scopes` requests a scope named `roles`. Entra does not define scopes with those names, and Microsoft documents that the v2.0 endpoint treats unprefixed scope names as Microsoft Graph permissions, so it may reject the request (whether it ignores or rejects them was not verified here). App Roles and the `groups` claim are emitted from the app registration, not from a scope, so the example above sets `scopes: [openid, email, profile, offline_access]` under `oidc`. That stops the extra scope from being requested, for the web login and for the CLI (which reads the same list from the controller), and asks for a refresh token for the CLI (drop `offline_access` if you do not want CLI refresh). If you would rather not connect Entra directly, put Dex in front with the generic `oidc` connector (`insecureEnableGroups: true`, and map the Entra claim to Dex groups; the claim-mapping option names depend on the Dex version) and set `rolesClaim: groups` in unified-cd. Test in a non-production tenant first.
- Users without an assignment get no `roles` claim; `defaultRole: deny` then refuses them unless a `permissions` entry matches.

## Okta

**Value shape.** Group **names** (for example `team-a`), as filtered by the claim you configure.

IdP side:

1. **Applications > Create App Integration > OIDC - OpenID Connect > Web Application.** Sign-in redirect URI: `https://unified-cd.example.com/api/v1/auth/oidc-callback`. Assign the app to the users or groups that may sign in.
2. Add the groups claim to the ID token:
    - **Org authorization server** (issuer `https://<org>.okta.com`): on the app's **Sign On** tab, edit **OpenID Connect ID Token**, keep the claim name `groups` and set a filter (for example matches regex `team-.*`). The `groups` scope must be requested; unified-cd does so by default when `rolesClaim` is `groups` or unset and `oidc.scopes` is not set.
    - **Custom authorization server** (for example issuer `https://<org>.okta.com/oauth2/default`): **Security > API > (server) > Claims > Add Claim**, name `groups`, include in **ID Token** (always), value type **Groups**, filter by regex. A custom server also needs a scope named `groups` (**Scopes** tab) because unified-cd requests it by default (unless `oidc.scopes` replaces the list, in which case keep `groups` in that list).
3. For the CLI: create a second app integration of type **Native** (public, no secret) and enable the **Device Authorization** grant type. Its client ID is `deviceClientId`. Add the same groups claim for that app (or server-wide on the custom server).
4. *(Unverified)* For CLI token refresh, enable the **Refresh Token** grant type on the apps and add `offline_access` to `oidc.scopes`; Okta is expected to issue a refresh token only for that scope. `scopes` replaces the default list, so keep `openid`, `email`, `profile` and `groups` in it: `scopes: [openid, email, profile, groups, offline_access]`.

unified-cd config:

```yaml
oidc:
  issuer: https://example.okta.com/oauth2/default
  externalUrl: https://unified-cd.example.com
  clientId: <web-client-id>
  clientSecret: <client-secret>
  deviceClientId: <native-client-id>
  rolesClaim: groups
  roleMap:
    platform-admins: admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          team-a: developer
      team-a/prod:
        groups:
          team-a-sre: [job.read, run.approve]
```

Gotchas:

- The groups claim **filter** decides which groups appear. A group missing from the filter silently matches nothing.
- Groups must be in the ID token itself. Okta documents that some flows return a thin ID token without groups (you would then need `userinfo`, which unified-cd does not read); the authorization code flow returns the full token. Verify with a test login by decoding the ID token.
- Vendor reference: [Customize tokens with a groups claim](https://developer.okta.com/docs/guides/customize-tokens-groups-claim/main/).

## Keycloak

**Value shapes.** Depends on the mapper. A **Group Membership** mapper emits group paths with **Full group path** on (`/team-a`, `/org/team-a`) or just names with it off (`team-a`). Realm roles are nested by default (`realm_access.roles`), which `rolesClaim` reads directly.

IdP side:

1. In your realm, **Clients > Create client**, client type OpenID Connect. Turn **Client authentication** on (confidential). Valid redirect URI: `https://unified-cd.example.com/api/v1/auth/oidc-callback`. Copy the secret from **Credentials**.
2. Create the group claim: on the client (or in a shared client scope), **Mappers > Add mapper > By configuration > Group Membership**. Token claim name `groups`, **Add to ID token** on. Decide **Full group path** now: it changes the values you write in the controller config.
3. To use realm roles instead of groups, set `rolesClaim: realm_access.roles` (a dotted name adds no automatic scope; add one through `oidc.scopes` if your realm needs it): `rolesClaim` follows the `.`-separated path into the nested claim. unified-cd reads the ID token only, so check with a decoded ID token that `realm_access.roles` is present there (the realm roles mapper must have **Add to ID token** on). A flat mapper is now optional: add a **User Realm Role** mapper (multivalued) with token claim name `roles` and **Add to ID token** on, and set `rolesClaim: roles`, if you prefer a top-level claim.
4. CLI: create a second client with **Client authentication off** (public) and the **OAuth 2.0 Device Authorization Grant** enabled, and add the same mapper to it. Its ID is `deviceClientId`.
5. *(Unverified)* For CLI token refresh, add `offline_access` to `oidc.scopes` (Keycloak is expected to issue an offline refresh token only for that scope, and the user needs the `offline_access` realm role; check that it is assigned). Keep the scopes you already rely on in the list, for example `scopes: [openid, email, profile, groups, offline_access]`.

unified-cd config (Full group path **on**):

```yaml
oidc:
  issuer: https://keycloak.example.com/realms/engineering
  externalUrl: https://unified-cd.example.com
  clientId: unified-cd
  clientSecret: <client-secret>
  deviceClientId: unified-cd-cli
  rolesClaim: groups
  roleMap:
    /platform: admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          /teams/team-a: developer
      team-b:
        groups:
          /teams/team-b: developer
```

Gotchas:

- `/team-a` and `team-a` are different values. Changing the mapper's **Full group path** switch changes every group key; re-check with a decoded token.
- Keycloak lists the member's own group path (for example `/teams/team-a`); do not assume parent groups are included.
- unified-cd requests a scope named `groups` when `rolesClaim` is `groups` or unset. The mapper does not depend on it, but verify that your Keycloak version does not reject a scope it does not know; if it does, set `oidc.scopes` (for example `[openid, email, profile]`) to drop it.
- Use the realm's issuer URL exactly as shown by its discovery document.
- **Editable email.** unified-cd trusts the token's `email_verified` and matches `userMap` / `permissions.*.users` entries by email. A realm that lets users edit their own email with **Verify email** off may not reset `email_verified` when the address changes (general Keycloak behaviour, not verified here), so a user could take over an address that your config grants a role to. On such a realm key those entries by `sub` (the user's ID in Keycloak) instead of email, or turn on **Verify email** and, where your Keycloak version offers it, stop users from editing their email. The same applies to any IdP where users can change their email without re-verification.

## Google Workspace

**There is no groups claim in Google ID tokens.** Direct sign-in gives you `email`, `email_verified`, `sub` and (for Workspace accounts) `hd`. Two options:

- **Direct, per user.** Use `userMap` and `permissions.*.users` keyed by email.
- **Groups through Dex.** Dex's `google` connector can fetch Workspace groups with a service account that has domain-wide delegation and an admin email to impersonate.

IdP side (direct):

1. In Google Cloud Console, **APIs & Services > Credentials > Create OAuth client ID**, type **Web application**. Authorized redirect URI: `https://unified-cd.example.com/api/v1/auth/oidc-callback`.
2. Restrict sign-in to your organisation by setting the OAuth consent screen user type to **Internal**, or by granting roles only to listed users. `authParams: {hd: example.com}` is only a hint (Google documents it as a hint for the account chooser; not verified here); unified-cd never reads `hd` and does not enforce it, so by itself it does not stop other Google accounts. With any `defaultRole` other than `deny` or empty (both mean no global role), **every Google account that can sign in is admitted** with that role. For direct Google sign-in keep `defaultRole: deny` and grant access through `userMap` / `permissions.*.users`, as in the config below.
3. CLI device flow: create a second OAuth client of type **TVs and limited-input devices**. Google requires its client secret at the token endpoint, so set it as `oidc.deviceClientSecret` on the controller. The controller then relays the CLI's device login, refresh and logout and adds the secret itself; the CLI never sees it. *(Unverified)* Google is expected to allow only a small scope set for this client type, so keep `oidc.scopes` to `openid`, `email`, `profile` (see the config below); the default list adds a `groups` scope, which Google may reject.
4. Refresh tokens *(unverified)*: Google is expected to issue a refresh token to a web client only when the authorization request carries `access_type=offline` (and `prompt=consent` on repeat logins). Set `oidc.authParams` as shown below; unified-cd adds it to the web login and to `unified-cli login --browser`. The TV client is expected to issue refresh tokens for the device flow without it.
5. Refresh without an `id_token` *(unverified)*: unified-cd authenticates with the id_token only, never with the access token. This page assumes Google returns a new id_token when a refresh token is used. If Google's refresh response carries none, the CLI cannot renew its login: it prints `token refresh failed: invalid_grant; run "unified-cli login" again` (through the controller's relay, which is the path a TV client with `deviceClientSecret` takes; the relay answers `invalid_grant` with the description `identity provider returned no id_token on refresh`) or `token refresh failed: identity provider returned no id_token; run "unified-cli login" again` (direct refresh, only when no `deviceClientSecret` is set), the command then runs with the old token and usually ends in `server: unauthorized`, and the user has to run `unified-cli login` again each time the id_token expires (about an hour, not verified). Web sessions behave differently: a refresh that returns no verifiable id_token keeps the stored groups and does not end the session.

Direct config (grants by user email only):

```yaml
oidc:
  issuer: https://accounts.google.com
  externalUrl: https://unified-cd.example.com
  clientId: <client-id>.apps.googleusercontent.com
  clientSecret: <client-secret>
  deviceClientId: <tv-client-id>.apps.googleusercontent.com   # "TVs and limited-input devices" client
  deviceClientSecret: <tv-client-secret>                      # kept on the controller; or UNIFIED_OIDC_DEVICE_CLIENT_SECRET
  scopes: [openid, email, profile]
  authParams:
    access_type: offline    # without this Google issues no refresh token to the web client
    prompt: consent         # expected to be needed to get a refresh token again on a repeat login (unverified)
  defaultRole: deny
  userMap:
    alice@example.com: admin
  permissions:
    folders:
      team-a:
        users:
          bob@example.com: developer
          carol@example.com: [job.read, run.trigger]
```

> **Unverified assumptions.** The Google behaviors in this section are listed under [Unverified IdP behavior](#unverified-idp-behavior) and have not been tested against a real Google tenant. Test `unified-cli login`, `--browser` and a refresh in a non-production project first.

Via Dex (groups):

```yaml
# dex connector
connectors:
  - type: google
    id: google
    name: Google
    config:
      clientID: <client-id>.apps.googleusercontent.com
      clientSecret: <client-secret>
      redirectURI: https://dex.example.com/callback
      serviceAccountFilePath: /etc/dex/google-sa.json   # domain-wide delegation
      adminEmail: admin@example.com                     # an admin to impersonate
      groups:
        - team-a@example.com
        - team-b@example.com
```

```yaml
# unified-cd (issuer is Dex; see "Dex as broker")
oidc:
  rolesClaim: groups
  scopes: [openid, email, profile, groups, offline_access]
  permissions:
    folders:
      team-a:
        groups:
          team-a@example.com: developer
```

Gotchas: the Dex Google connector's option names (`serviceAccountFilePath`, `adminEmail`, `groups`, `domainToAdminEmail`) differ between Dex releases; check the [Dex Google connector docs](https://dexidp.io/docs/connectors/google/) for your version. Group values are the groups' email addresses.

## GitHub (through Dex)

GitHub is an OAuth provider, not an OIDC provider (no ID token), so it can only be used through the Dex `github` connector. Team membership becomes the `groups` claim.

IdP side:

1. In GitHub, create an **OAuth App** (organisation settings > Developer settings > OAuth Apps). Authorization callback URL: `https://dex.example.com/callback` (Dex's callback, not unified-cd's).
2. Grant the app access to your organisation (org owners may need to approve it, or it cannot read private team membership).
3. Configure the Dex connector, then the Dex clients as in [Dex as broker](#dex-as-broker).

```yaml
# dex connector
connectors:
  - type: github
    id: github
    name: GitHub
    config:
      clientID: <github-oauth-client-id>
      clientSecret: <github-oauth-client-secret>
      redirectURI: https://dex.example.com/callback
      orgs:
        - name: my-org
      teamNameField: slug
```

```yaml
# unified-cd
oidc:
  issuer: https://dex.example.com
  externalUrl: https://unified-cd.example.com
  clientId: unified-cd
  clientSecret: <web-client-secret>
  deviceClientId: unified-cd-cli
  rolesClaim: groups
  scopes: [openid, email, profile, groups, offline_access]
  roleMap:
    "my-org:platform": admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          "my-org:team-a": developer
      team-a/prod:
        groups:
          "my-org:team-a-sre": [job.read, run.approve]
```

Gotchas:

- Values are `org:team-slug`. Quote them in YAML because of the colon.
- Without `teamNameField: slug` Dex emits the team's display name, which can contain spaces and capitals and changes when someone renames the team.
- Only organisations listed under `orgs` are consulted; users outside them are refused by Dex.
- Do not assume membership of a child team implies its parent team.

## GitLab

**Value shape.** Group paths: `group` or `group/subgroup`.

GitLab (gitlab.com and self-managed) is an OIDC provider. According to [GitLab's documentation](https://docs.gitlab.com/integration/openid_connect_provider/) the `groups_direct` claim (paths of groups the user is a **direct** member of) is in the ID token, while `groups` (including ancestor groups) is only in `userinfo`. unified-cd reads the ID token only, so direct use means `rolesClaim: groups_direct`.

IdP side (direct):

1. GitLab **Applications** (user, group or instance level). Confidential application, redirect URI `https://unified-cd.example.com/api/v1/auth/oidc-callback`, scopes `openid`, `email`, `profile`. Copy the application ID and secret.

Direct config:

```yaml
oidc:
  issuer: https://gitlab.example.com
  externalUrl: https://unified-cd.example.com
  clientId: <application-id>
  clientSecret: <secret>
  rolesClaim: groups_direct
  # Without this line unified-cd would request a scope named "groups_direct" (see "Scope" below).
  scopes: [openid, email, profile]
  roleMap:
    platform: admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          mycompany/team-a: developer
```

Gotchas:

- **Direct members only.** A user in `mycompany/team-a/sub` is not reported as a member of `mycompany/team-a` through `groups_direct`. Grant the exact groups users belong to, or use Dex.
- **Scope.** By default unified-cd adds `rolesClaim` (`groups_direct`) as a scope, which GitLab's documented OIDC scopes do not include, so a config without `scopes` requests it. The example above therefore sets `scopes: [openid, email, profile]` under `oidc`: according to GitLab's documentation `groups_direct` is in the ID token with the `openid` scope, so no extra scope is needed (not verified here against every GitLab version).
- **Device flow (verify).** Device-flow support for GitLab OIDC applications depends on the GitLab version and was not verified here. If it is a problem, use the Dex `gitlab` connector instead.
- **Via Dex:** the `gitlab` connector emits the user's group paths as `groups`; set `rolesClaim: groups` and `scopes: [openid, email, profile, groups, offline_access]` in unified-cd (Dex issues refresh tokens only for `offline_access`; see [Dex as broker](#dex-as-broker)).

```yaml
# dex connector
connectors:
  - type: gitlab
    id: gitlab
    name: GitLab
    config:
      baseURL: https://gitlab.example.com
      clientID: <application-id>
      clientSecret: <secret>
      redirectURI: https://dex.example.com/callback
      groups:
        - mycompany          # optional: restrict to these groups
```

## Auth0

**Value shape.** Whatever your Action writes; role names are the usual choice. Auth0 does not put roles in the ID token by itself, so a Post-Login Action adds them under a **namespaced claim** (a URL-style name that you own).

IdP side:

1. **Applications > Create Application > Regular Web Application.** Allowed Callback URL: `https://unified-cd.example.com/api/v1/auth/oidc-callback`.
2. Create roles (**User Management > Roles**) and assign them to users.
3. **Actions > Library > Build Custom**, trigger Login / Post Login, add the roles to the ID token, then attach the action to the Login flow:

    ```js
    exports.onExecutePostLogin = async (event, api) => {
      const ns = "https://unified-cd.example.com/";
      api.idToken.setCustomClaim(ns + "roles", event.authorization?.roles ?? []);
    };
    ```

4. CLI: create a **Native** application (public) and enable the **Device Code** grant type in its advanced settings. Its client ID is `deviceClientId`. The same Action applies tenant-wide.
5. *(Unverified)* For CLI token refresh, add `offline_access` to `oidc.scopes` (the example below does). Auth0 documents that a refresh token is issued only when `offline_access` is requested and **Allow Offline Access** is enabled on the API (the audience) the login is for, and that the application must have the **Refresh Token** grant type enabled. Without a refresh token the CLI warns `the identity provider issued no refresh token` and asks for a new login when the id_token expires, and a web session cannot be refreshed (see [Dex as broker](#dex-as-broker) for the effect on sessions). How Auth0 behaves when no API audience is configured was not verified here.

unified-cd config:

```yaml
oidc:
  issuer: https://example.us.auth0.com/     # keep the trailing slash
  externalUrl: https://unified-cd.example.com
  clientId: <web-client-id>
  clientSecret: <client-secret>
  deviceClientId: <native-client-id>
  rolesClaim: "https://unified-cd.example.com/roles"
  # A namespaced claim adds no scope of its own; this list replaces the default, so it repeats the defaults and adds offline_access.
  scopes: [openid, email, profile, offline_access]
  roleMap:
    admin: admin
  defaultRole: deny
  permissions:
    folders:
      team-a:
        groups:
          team-a-developers: developer
```

Gotchas:

- The issuer must match the `iss` claim character for character, including the trailing `/`.
- A claim name containing `/` or `:` is not added as a scope, so no extra scope is requested; `oidc.scopes` is needed only to add `offline_access`.
- Auth0 requires custom ID-token claims to be namespaced; that is why the claim is a URL.

---

## Checklist

1. **Decode a real ID token** (from a test login) and confirm the claim is present at the top level, is an array of strings, and has the exact value shape you wrote in the config.
2. **Start the controller.** A bad `oidc.permissions` block stops startup; the error strings (unknown permission, global-only permission on a folder, bad folder key, no issuer) are listed in [Authorization: Startup validation](authorization.md#startup-validation). Also read the startup warnings in [Operations](operations.md#authorization-startup-warnings).
3. **Explain before you trust.** For a sample user:

    ```bash
    unified-cli authz explain --user dev@example.com --group my-org:team-a --job team-a/build
    ```

    See [Inspecting the policy](authorization.md#inspecting-the-policy-authz-show-and-authz-explain). It describes an identity, not a token.
4. **Log in again.** Sessions store the groups captured at login; users must sign in again (browser and `unified-cli login`) after an IdP-side claim change.
5. **Give automation a service account** when you introduce folders: a PAT is bounded by its account's folder grants, so CI uses a [service account](authorization.md#service-accounts) with only the folders it needs. See [PAT accounts and ceilings](authentication.md#pat-accounts-and-ceilings).
6. **Confirm denial works.** A user that matches nothing should get `403 forbidden: no role assigned` (browser) or `403 forbidden: no role` (bearer token). If everyone is denied, the claim is usually missing from the ID token or its values do not match your keys.

Troubleshooting entries for the login and token errors are in [Authentication](authentication.md#troubleshooting).
