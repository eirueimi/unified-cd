# Migrating: a secret value in a `call:` param, cache key or matrix value is refused

A job that puts a secret value into a `call:` parameter, a `cache:` key, path or `restoreKeys`
entry, or a `matrix:`/`foreach:` value used to run on a host agent and on a non-durable
Kubernetes agent. It now **fails**, on every agent, durable or not. The agent refuses the
value before it is logged, sent to the controller or used, because these values are stored
outside the run in the clear: a call parameter with the child run (its params, display name
and metrics), a cache key in the audit log and in the cache entry's metadata in object storage,
and a matrix value in step names, variants, outputs and metric labels.

## Which jobs break

A job breaks when an expanded value contains the value of one of the run's secrets, taken from
`{{ .Secrets.NAME }}` or from a step output that holds a secret:

```yaml
steps:
  - name: tok
    run: "true"
    outputs:
      t: "{{ .Secrets.deploy-key }}"
  - name: deploy
    call:
      job: deploy
      with:
        key: "{{ .Steps.tok.Outputs.t }}"     # refused
  - name: deps
    cache:
      key: "deps-{{ .Secrets.CACHE_SALT }}"   # refused
      path: node_modules
```

A secret that is short, or whose value also appears in ordinary configuration, can make a
value that merely contains the same characters fail too (for example a secret `42` and the key
`node-v42`, or a hash-derived key such as `go-{{ hashFile "go.sum" }}`). See the troubleshooting
entry for these cases.

## The error

The step (or the matrix expansion, and with it the run) fails and the run's System log shows
one of these lines. The value is never printed.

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
