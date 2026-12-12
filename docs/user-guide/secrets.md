# Secrets Management Guide

This document covers how to create, use, and manage secrets in unified-cd.

## Overview

Secrets are a key-value store saved in the controller's PostgreSQL database **encrypted with AES-256-GCM**.

- Reference them in job `env:` or `run:` fields using the `{{ secrets.NAME }}` syntax.
- Values are sent to the agent in plaintext at runtime, but **log output is automatically masked**.
- There is no API endpoint to retrieve values — only names and metadata are returned.

---

## Upgrades that delete every secret

> **⚠ Upgrading a controller across database migration `016` deletes every
> secret you have stored.** Plan for it before you start the upgrade, not after.

`016_drop_secret_scope.up.sql:13` runs `DELETE FROM public.secrets;` — no
`WHERE` clause, no prompt, no confirmation. It is unconditional. The migration
removes the `scope`/`scope_ref` columns, and those columns are part of the
AES-GCM **additional authenticated data** that every secret's ciphertext is
sealed under (see [Encryption structure](#encryption-structure)). Changing the
binding makes every existing ciphertext unauthenticatable, so the rows are
deleted rather than left behind as undecryptable garbage.

The neighbouring migration `015_secrets_v2.up.sql:13` does the same thing to
`public.sessions` — every user is logged out and must re-authenticate. That one
is only an inconvenience. The secrets deletion is not.

**A database backup does not recover the values.** Restoring a pre-upgrade dump
restores the rows, but the new controller cannot decrypt them — the binding they
were sealed under no longer exists in the schema. unified-cd has never had a way
to hand a stored value back to you (that is the point of the
[security model](#security-model)), so the only recovery is to re-run
`unified-cli secret set` for every secret, taking each value from wherever you
originally obtained it.

**Before upgrading across `015`/`016`:**

1. Run `unified-cli secret list` and keep the output — after the migration, the
   names are gone too, so this is your only record of what needs restoring.
2. Confirm you can still obtain the plaintext of each one from its original
   source (your password manager, the issuing provider, the cloud console).
3. After the controller comes up on the new version, re-`secret set` each one
   and re-run any job that consumes them.

Migration `016`'s own comments (`016_drop_secret_scope.up.sql:7-11`) justify the
deletion on the grounds that there are "no production secrets to preserve."
That described the project at the time the migration was written. It says
nothing about your installation, and it is not a safe assumption if you have
been running unified-cd for real work.

See also [Operations Guide: Upgrades](../operator-manual/operations.md#upgrades) for which released
versions actually cross this migration.

---

## Prerequisites

### Setting `UNIFIED_CONTROLLER_KEY_FILE` (required)

This is the master encryption key for secrets. The controller refuses to start unless it is
given a key: a file (`UNIFIED_CONTROLLER_KEY_FILE`), an external KMS (`UNIFIED_KMS_URI` — see
[Using Vault or OpenBao (Transit)](#using-vault-or-openbao-transit) below), or an explicit
throwaway key for local development (`UNIFIED_DEV_MODE=1`, unreadable after a restart).

```bash
# Generate once and store
unified-cli keygen --out /etc/unified-cd/kek
```

Point the controller at the file:

```bash
UNIFIED_CONTROLLER_KEY_FILE=/etc/unified-cd/kek
```

In HA setups, every replica must be given the same key file (or the same `UNIFIED_KMS_URI`) —
see [HA Guide](../operator-manual/high-availability.md).

---

## Creating and Managing Secrets (CLI)

### Create / Update

Three ways to supply the value. The operation is **idempotent** (overwrites if the name already exists).

```bash
# 1) Value as a direct argument
unified-cli secret set DATABASE_URL "postgres://user:pass@host/db"

# 2) From a file (good for SSH keys, certificates, or values with newlines)
unified-cli secret set DEPLOY_KEY -f ~/.ssh/id_rsa

# 3) From stdin (avoids leaving the value in shell history)
echo -n "mysecretpassword" | unified-cli secret set DB_PASSWORD
# Or interactively
read -s SECRET && echo -n "$SECRET" | unified-cli secret set DB_PASSWORD
```

> **Naming rules**
>
> Secret names must contain only alphanumerics, underscores, and hyphens and must start with a
> letter or `_` (regex `^[A-Za-z_][A-Za-z0-9_-]*$`). This is enforced at creation — an invalid
> name is rejected with HTTP 400 — so a stored name is always resolvable from a template.
> Both `{{ secrets.NAME }}` and `{{ .Secrets.NAME }}` work with hyphenated names —
> the template engine automatically rewrites hyphenated references to an index lookup
> internally, since Go template dot-notation cannot address a map key containing a hyphen
> directly.
>
> ✓ Valid: `DATABASE_URL`, `deploy_key`, `API_KEY_PROD`, `slack-webhook-url`, `gitlab-token`

### List

Values are never shown — only names and creation dates.

```bash
unified-cli secret list
# => DATABASE_URL   (2026-06-01)
#    DEPLOY_KEY     (2026-06-01)
#    API_KEY_PROD   (2026-06-10)
```

### Delete

```bash
unified-cli secret delete DATABASE_URL
# => secret "DATABASE_URL" deleted
```

### REST API

You can also operate directly via the API instead of the CLI.

```bash
# Create / update
curl -X POST http://localhost:8080/api/v1/secrets/ \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"DATABASE_URL","value":"postgres://..."}'

# List
curl -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/api/v1/secrets/

# Delete
curl -X DELETE -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/api/v1/secrets/DATABASE_URL
```

---

## Referencing Secrets in Job YAML

### Basic syntax

Use a direct static reference inside `env:` values or `run:` strings:

```gotemplate
{{ secrets.DATABASE_URL }}
{{ .Secrets.DATABASE_URL }}
{{ index .Secrets "slack-webhook-url" }}
```

`secrets.NAME` is normalized internally. The canonical literal `index` form is
useful when the name contains a hyphen.

A JobTemplate may select the name from a literal parameter with this exact
pre-resolution form:

```gotemplate
{{ index .Secrets .Params.token_secret }}
```

Before the run starts, the controller validates the parameter as a secret name
and rewrites the expression to a literal such as
`{{ index .Secrets "gitlab-token" }}`. An empty optional parameter adds no
secret dependency.

The `.Secrets` map cannot be aliased, parenthesized, passed through a function
or pipeline, used as a control-action value, or passed to a named template.
Computed names from `.Steps`, `.Matrix`, or `.Foreach` are also rejected with
`dynamic secret name must be resolved from a parameter before execution`.
This fail-closed rule ensures that the controller can prove the complete secret
set before an agent claims the run.

```yaml
apiVersion: unified-cd/v1
kind: Job
metadata:
  name: deploy
spec:
  steps:
    - name: deploy
      env:
        DATABASE_URL: "{{ secrets.DATABASE_URL }}"
        API_KEY: "{{ secrets.API_KEY_PROD }}"
      run: |
        ./deploy.sh
```

### GitHub App credential names in `.Secrets`

The name of a `githubApp` [GitCredential](resources/git-credential.md#github-app-credentials) that has `jobAccess` can be used wherever a secret name is accepted:

```gotemplate
{{ .Secrets.gh-app-release }}
{{ index .Secrets "gh-app-release" }}
{{ index .Secrets .Params.token_secret }}
```

The static-reference rules above apply unchanged (the name is extracted and validated before the run starts, and the agent can only request names the run's own spec declares). Instead of a stored value, the agent receives a short-lived GitHub installation token that the controller issues when the agent fetches the run's secrets:

- The token is the credential's cached job token, shared between runs. A run gets a token with 50 to 60 minutes of its one-hour lifetime left, so a run that keeps using it longer fails. It is masked in logs like any secret and is never recorded in the audit log.
- The controller first checks that the run's job is covered by `jobAccess.folders`; otherwise the fetch fails with `403` `gitcredential "<name>": job "<job>" is not covered by jobAccess.folders`.
- The App's private key (the credential's `secretRef`, an ordinary StoredSecret) is never delivered: requesting it fails with `403` `secret "<name>" is the private key of GitHub App credential "<credential>" and is never delivered to jobs`, and the attempt is audited (reason `private_key`). A `token` or `sshKey` GitCredential cannot name that secret either (see [GitHub App credentials](resources/git-credential.md#github-app-credentials)).
- Credential names and secret names share **one namespace**. A GitCredential with `jobAccess` must have a name matching `^[A-Za-z_][A-Za-z0-9_-]*$`, and neither side can take the other's name. `unified-cli secret set` on a name already used by such a credential fails with HTTP 409 `name "<name>" is already used by a GitCredential with jobAccess`, and applying a credential whose name is a StoredSecret fails with HTTP 409 `name "<name>" is already used by a StoredSecret; a GitCredential with jobAccess shares the secrets namespace`. If both ever exist (only through a race), the credential wins.

`unified-cli secret list` shows stored secrets only, not credential names.

### Using env: (recommended)

Passing secrets as environment variables is the safest approach. Putting secrets in
command arguments can expose them in process listings.
The host agent does not put resolved `env:` values on the `docker`/`podman` command line
(it passes only the variable names and supplies the values through the CLI process
environment), so they are not visible in the host's process list. With the Apple `container`
runtime the values are written to an owner-only (0600) temporary `--env-file` that is removed
as soon as the command finishes. A value that contains a newline (a PEM key, a kubeconfig)
cannot be stored in that line-based file, so it is passed as `-e NAME` and supplied through the
`container` process environment instead; this needs an Apple `container` release that resolves a
bare `-e NAME` from its environment (on an older release the variable is empty or unset inside the container). Such a value under a name the CLI itself reads (`PATH`,
`HOME`, `CONTAINER_*`, ...) cannot be passed safely and fails the step with
`env "NAME" collides with a container CLI variable and its value contains a newline, which cannot be passed safely`.

```yaml
steps:
  - name: docker-login
    env:
      REGISTRY_USER: "{{ secrets.REGISTRY_USER }}"
      REGISTRY_PASS: "{{ secrets.REGISTRY_PASS }}"
    run: |
      echo "$REGISTRY_PASS" | docker login registry.example.com \
        -u "$REGISTRY_USER" --password-stdin
```

### Using run: directly

You can also expand secrets directly in the `run:` string (use with care).

```yaml
steps:
  - name: configure
    run: |
      git config --global url."https://{{ secrets.GIT_TOKEN }}@github.com/".insteadOf "https://github.com/"
```

### How it works

Before dispatching a job to an agent, the controller normalizes supported
shorthand, resolves exact `index .Secrets .Params.NAME` expressions, parses the
templates in all `env:` and `run:` strings, and validates their syntax trees.
It collects names only from validated direct static references and canonical
literal indexes. Non-secret fields such as `.Params.secrets.API_TOKEN` do not
declare a secret dependency.

You do not need a separate declaration: a supported static reference is the
declaration.

Only `env:` and `run:` text declares a dependency. `{{ .Secrets.NAME }}` written
anywhere else (a step's `outputs:`, a `uses.with` value, a cache key or a matrix
source) does not cause the secret to be fetched, so it renders as an empty string
unless an `env:` or `run:` of the same job also references that secret. This is a
known limitation. A cache key or matrix source that does it is rejected when the job
is applied; elsewhere, reference the secret in `env:` and pass the value on from the
step (for example through its stdout).

This "only what's needed" set is not just computed for the claim response — it is
**enforced** on the agent's secrets-fetch call. The controller recomputes the same set
from the run's stored spec using the same parser and AST validation, then rejects
any requested secret name outside it with
`403 secret not needed by this run`, before attempting to decrypt anything (the message
is deliberately generic — it doesn't confirm or deny whether the requested secret exists,
so the endpoint can't be used to enumerate the store). An agent holding a valid
credential for a run cannot use it to read secrets that run's own spec doesn't
reference — see [Troubleshooting](#troubleshooting).

```
Supported static reference in env/run
        │
        ▼
Resolve .Params name + normalize shorthand
        │
        ▼
Parse and validate AST + collect literal names
        │
        ▼
SecretsNeeded: ["X"] in claim response
        │
        ▼
Agent requests X; controller revalidates the stored spec
        │
        ▼
Decrypt X → template expansion + log masking → step execution
```

---

## Automatic Log Masking

If a secret value appears in log output, the agent automatically replaces it with `***`.
All three of the following forms are masked:

| Form | Example |
|------|---------|
| Plaintext | `mysecretpassword` → `***` |
| Base64 encoded | `bXlzZWNyZXRwYXNzd29yZA==` → `***` |
| URL encoded | `mysecret%40password` → `***` |

> Masking is best-effort. Encoding forms not covered (e.g. `echo $SECRET | base32`) may not be masked.
> Do not write commands that intentionally print secret values.

**Limitation: only the exact value is matched.** The masker, and the checks that refuse a secret in a
`call:` parameter, a `cache:` key or path or a `matrix`/`foreach` value, and drop a secret from a step
output (with a warning), match the value
itself and the forms in the table above (for a multi-line value, also each line of at least four bytes).
They do not recognise a *derived* form: a fragment (`{{ .Secrets.creds | cut ":" 2 }}`), the base64 of
`user:password` (as in basic auth or a Docker `auth` field, which does not contain the base64 of either
part), base64url or hex, or a token minted from a secret. Such a value is neither masked in logs nor
refused. Treat anything computed from a secret as a secret yourself, and do not print it.

**A secret cannot be used as a cache key, a `call:` parameter or a matrix value.** `{{ .Secrets.NAME }}` in a
cache `key`, `path` or `restoreKeys` entry or in a `matrix`/`foreach` source is rejected when the job is
applied. If an expanded value of one of these fields (or of a `call:` parameter) contains a secret value of
the run that arrived through a step output, the step fails and says which field; see
[the troubleshooting entry](../troubleshooting/steps-and-execution.md#a-step-is-refused-because-a-value-contains-a-secret-value).

---

## Security Model

### Encryption structure

Each secret is protected by **two layers of encryption**:

```
Plaintext
  │ encrypted with AES-256-GCM
  ▼
Ciphertext (stored in DB)
  │
  ├─ DEK (Data Encryption Key): randomly generated, encrypted with AES-GCM
  │   └─ encryption key = the KEK (Key Encryption Key) from UNIFIED_CONTROLLER_KEY_FILE / UNIFIED_KMS_URI
  └─ Ciphertext (body encrypted with the DEK)
```

- As long as the KEK is not leaked, a DB leak does not expose plaintext. The KEK itself is never
  stored in the database.
- Each secret has its own DEK, so compromise of one DEK has limited blast radius.

### Access control

| Actor | Access |
|-------|--------|
| Admin (PAT / OIDC) | Create, delete ✓ (**cannot retrieve values**) |
| Developer or Admin | List names ✓ (values never shown) |
| Agent (agent token) | Fetch only the secrets the run's own spec declares ✓ (enforced server-side — a request for any other name is rejected with `403`, whether or not the agent owns the run) |
| External API / browser | Retrieve values ✗ (no endpoint exists) |

Secret **values cannot be retrieved via the API** by design. If you lose a value, re-register it.

---

## Using Vault or OpenBao (Transit)

The controller wraps each data-encryption key with Transit, so the key-encryption
key never leaves the KMS.

> The commands below use the `vault` CLI. OpenBao's CLI is `bao`, with
> identical subcommands — swap only the binary name (e.g. `bao secrets enable
> transit`).

Enable the engine and create the key:

```sh
vault secrets enable transit
vault write -f transit/keys/unified-cd-kek
```

The controller needs three capabilities, plus two optional ones:

```hcl
# Required, not optional, despite only being used at startup: it is what
# lets the controller tell "your key does not exist" from "your policy is
# wrong" before the first secret write, instead of at it. A read can never
# create anything, so granting it does not weaken least-privilege the way
# `create` would. See "Why the key needs its own `read` capability" below.
path "transit/keys/unified-cd-kek" {
  capabilities = ["read"]
}

path "transit/encrypt/unified-cd-kek" {
  capabilities = ["update"]
}

path "transit/decrypt/unified-cd-kek" {
  capabilities = ["update"]
}

# Needed to keep a token alive by renewal rather than only by re-login (see
# "Tokens need renewing, not rotating" below) — keymanager.go calls this via
# RenewSelfWithContext for every auth method, not just token auth. Vault's
# built-in `default` policy already grants this, so it only needs to be
# listed explicitly for a token minted with `-no-default-policy`, which is
# exactly what granting a token *only* the capabilities in this block (as the
# Kubernetes section below recommends) amounts to.
path "auth/token/renew-self" {
  capabilities = ["update"]
}

# Optional (token auth only): lets the renewal loop learn the token's real
# TTL and renewability instead of the zero values a bare token carries. See
# "Tokens need renewing, not rotating" below for what is lost without it.
path "auth/token/lookup-self" {
  capabilities = ["read"]
}
```

### Why the key needs its own `read` capability

At startup the controller checks that `unified-cd-kek` actually exists by
reading `transit/keys/unified-cd-kek` before it ever calls `encrypt`. This
matters because encrypt alone cannot tell "the key is missing" from "the
policy is too narrow": Vault ACL-checks an encrypt against a key that does
not exist as a `create` operation (the existence check runs before Transit's
own "key not found" response), so a token holding only `update` — the
capability above — is denied with `403` before Transit ever gets a chance to
say the key is missing. Without the `read` check, a typo'd key name and an
under-scoped policy are indistinguishable at startup, and if the token also
happened to hold `create` (broader than this policy grants), that first
encrypt would silently create the mistyped key instead of failing — the
exact misconfiguration this startup check exists to catch. A read has no
such side effect: it cannot create anything, whether or not the key exists.

If the `read` grant above is missing, the controller fails to start with an
error naming `transit/keys/unified-cd-kek` and telling you to grant `read`
on it — it will not fall back to the ambiguous encrypt-only check, because
that would silently reintroduce the exact failure mode above.

Then configure the controller:

```sh
UNIFIED_KMS_URI=hashivault://unified-cd-kek
UNIFIED_VAULT_ADDR=https://vault.example.com:8200
UNIFIED_VAULT_TOKEN_FILE=/run/secrets/vault-token
```

### Tokens need renewing, not rotating

A **periodic** token's TTL resets to its configured period on every renewal, so
the controller keeps it alive indefinitely on its own and it never needs to be
replaced. A token that is not periodic dies at its max TTL (32 days by default)
however often it is renewed, and must genuinely be replaced — put it in a file
(`UNIFIED_VAULT_TOKEN_FILE`) and the controller picks up the replacement on its
next login without a restart, because the file is read fresh every time.

This is also why `read` on `auth/token/lookup-self` is worth granting even
though it is optional: without it the controller cannot see the token's actual
TTL or whether Vault considers it renewable, so it logs a warning at startup
and falls back to re-authenticating on its normal cadence instead of renewing
proactively. The controller still works — it just leans on re-login instead of
renewal, and an operator loses early visibility into an unexpectedly short-lived
token.

### Kubernetes

On Kubernetes, use the Kubernetes auth method instead: the pod's ServiceAccount
token is already projected by the kubelet, so there is no credential to
distribute or rotate. The Kubernetes login response carries the token's TTL
directly, so this path does not need — and does not perform — the
`auth/token/lookup-self` call that token auth optionally makes; grant only the
three Transit capabilities above.

```sh
UNIFIED_VAULT_AUTH=kubernetes
UNIFIED_VAULT_AUTH_PARAM=role=unified-cd
```

See also [High Availability Guide: Vault / OpenBao](../operator-manual/high-availability.md#vault-openbao-when-unified_kms_uri-is-used)
for what changes when Vault runs in HA.

---

## Troubleshooting

| Symptom | Cause and fix |
|---------|---------------|
| Controller exits at startup naming `unified-cli keygen --out` | No key source is configured. Set `UNIFIED_CONTROLLER_KEY_FILE` (or `UNIFIED_KMS_URI`, or `UNIFIED_DEV_MODE=1` for local development) and restart. |
| `{{ secrets.NAME }}` appears unexpanded, or the run fails with a "secret not found" / decrypt error | The secret name doesn't match a registered secret (or the name casing doesn't match), or contains a character other than alphanumerics/underscores/hyphens. An unregistered or unresolvable secret now fails the run rather than expanding to an empty value. Check the exact name with `unified-cli secret list`. |
| `dynamic secret name must be resolved from a parameter before execution` | The job uses `.Secrets` outside a supported direct static reference, or computes a name at runtime. Use `secrets.NAME`, `.Secrets.NAME`, `index .Secrets "literal-name"`, or pass a literal name through the exact pre-resolution form `index .Secrets .Params.NAME`. Do not alias or transform `.Secrets`. |
| `decrypt` errors in HA setup | Replicas were given different key files, or different `UNIFIED_KMS_URI` values. Give every replica the identical key file (or the same KMS URI). |
| `secret set` from CI returns `unauthorized` | The token in use does not have admin privileges (agent tokens cannot manage secrets). |
| `secret not needed by this run` (403, from an agent's secrets-fetch call) | The agent requested a name that the stored run spec does not reference through a supported direct static form. Add `secrets.NAME`, `.Secrets.NAME`, or a canonical literal index to the job's `env:`/`run:`; a lookalike non-secret field such as `.Params.secrets.NAME` does not authorize it. See [How it works](#how-it-works). This is enforced even for an agent that legitimately owns the run; it is not an ownership error. |
| `gitcredential "<name>": job "<job>" is not covered by jobAccess.folders` (403) | The job asked for a GitHub App credential whose `jobAccess.folders` does not cover it. See [GitHub App credential names in `.Secrets`](#github-app-credential-names-in-secrets) and [Troubleshooting: steps and execution](../troubleshooting/steps-and-execution.md#run-fails-fetching-a-github-app-token-is-not-covered-by-jobaccessfolders). |
| `secret "<name>" is the private key of GitHub App credential "<credential>" and is never delivered to jobs` (403) | A job asked for the App's private key. Reference the credential name instead. |
| `name "<name>" is already used by a StoredSecret; a GitCredential with jobAccess shares the secrets namespace` or `name "<name>" is already used by a GitCredential with jobAccess` (409) | A secret and a GitCredential with `jobAccess` cannot share a name. Rename one of them. See [Troubleshooting: controller and database](../troubleshooting/controller-and-database.md#saving-a-gitcredential-or-secret-fails-with-is-already-used-by). |
