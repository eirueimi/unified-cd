# Migrating: a secret value in a `call:` param, cache key or matrix value is refused

A job that puts a secret value into a `call:` parameter, a `cache:` key, path or `restoreKeys`
entry, or a `matrix:`/`foreach:` value used to run on every agent. (Only a durable Kubernetes run
already refused a cache or matrix value, at the run journal; a `call:` parameter was never refused.)
It now **fails**, on every agent, durable or not, because these values are stored
outside the run in the clear: a call parameter with the child run (its params, display name
and metrics), a cache key in the audit log and in the cache entry's metadata in object storage,
and a matrix value in step names, variants, outputs and metric labels.

## Which jobs break

Two kinds of job break, and they fail at different times.

**1. `{{ .Secrets.NAME }}` written directly in a cache `key`, `path` or `restoreKeys` entry, or in a
`matrix`/`foreach` source.** This is now rejected when the job is applied (and when a run's spec is
resolved, and at claim time for a job stored before the upgrade). Before, such a secret was not even
fetched for the run (unless a `run:` or `env:` of the job also referenced it), because the controller
collects secret names from `run:` and `env:` only, so the
field rendered with an empty value (a key like `deps-`) and the run succeeded on a wrong key.

```
spec.steps[1] (deps): cache.key must not reference {{ .Secrets.* }}: its expanded value is stored outside the run's secret store (...); use a non-secret value such as a params or vars value
```

The same wording applies to `cache.path`, `cache.restoreKeys[<n>]`, `foreach.in` and `matrix.<dimension>`.
An already-stored job that does this fails its runs at claim time with the same message.

For example, this step is rejected when the job is applied:

```yaml
  - name: deps
    cache:
      key: "deps-{{ .Secrets.CACHE_SALT }}"   # rejected at apply (kind 1)
      path: node_modules
```

**2. A step output that holds a secret, used in a `call:` parameter, a cache field or a matrix source.**
This cannot be seen when the job is applied; the agent refuses the expanded value when the step runs:

```yaml
steps:
  - name: tok
    env:
      KEY: "{{ .Secrets.deploy-key }}"     # env: is what makes the controller fetch the secret
    run: printf '%s' "$KEY"
    outputs:
      t: "{{ .Stdout }}"                   # the output now holds the secret value
  - name: deploy
    call:
      job: deploy
      with:
        key: "{{ .Steps.tok.Outputs.t }}"     # refused
  - name: deps
    cache:
      key: "deps-{{ .Steps.tok.Outputs.t }}"  # refused at run time (kind 2)
      path: node_modules
```

The producer reads the secret in `env:` because the controller fetches only the secrets named in
`run:` and `env:`; a secret named only in `outputs:` is not fetched and the output renders empty.

A secret that is short, or whose value also appears in ordinary configuration, can make a
value that merely contains the same characters fail too (for example a secret `42` and the key
`node-v42`, or a hash-derived key such as `go-{{ hashFile "go.sum" }}`). See the troubleshooting
entry for these cases.

## The error at run time

For kind 2 the step (or the matrix expansion, and with it the run) fails and the run's System log
shows one of these lines. The value is never printed.

```
unified-cd: step "deploy": call param "key" contains a secret value of this run; refusing to use it because it would be stored outside the run's secret store (the value is not shown)
unified-cd: step "deps": cache key contains a secret value of this run; refusing to use it ...
unified-cd: step "deps": cache path contains a secret value of this run; refusing to use it ...
unified-cd: step "deps": cache restoreKeys contains a secret value of this run; refusing to use it ...
unified-cd: matrix expansion for step "build": dimension "env" contains a secret value of this run; refusing to use it ...
```

## How to rewrite the job

- **call parameter:** pass the secret's *name* (a literal, via a job parameter) and let the
  child job read the secret itself with `{{ index .Secrets .Params.token_secret }}`.
- **cache key, path, restoreKeys:** key the cache on something that is not secret, such as a
  lock-file hash, a `vars` value or a `params` value.
- **matrix or foreach:** drive it from non-secret values.
- **a short secret that matches an unrelated value:** do not reference that secret in this job,
  or change the key or value so it does not contain the secret's characters.

Masking is exact-form only: a value derived from a secret (a fragment, the base64 of
`user:password`) is not detected, so it is not refused either. Do not rely on that; see
[Automatic Log Masking](../../user-guide/secrets.md#automatic-log-masking).

See also [the troubleshooting entry](../../troubleshooting/steps-and-execution.md#a-step-is-refused-because-a-value-contains-a-secret-value).
