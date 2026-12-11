# Contributing to unified-cd

Thanks for your interest in contributing. Bug reports, feature requests, and pull
requests are all welcome.

## License

unified-cd is licensed under the [Apache License, Version 2.0](https://github.com/eirueimi/unified-cd/blob/main/LICENSE). By
submitting a contribution, you agree that it is provided under the same license
(Apache-2.0 §5, "inbound = outbound").

Third-party notices for release artifacts live in `THIRD_PARTY_LICENSES`, which is
generated. After changing `go.mod`/`go.sum` or a `package-lock.json` in `web/` or
`editors/vscode/`, run `make third-party-licenses` and commit the result; CI fails
when it is stale.

## Developer Certificate of Origin (DCO)

To keep the provenance of every contribution clear, this project uses the
[Developer Certificate of Origin](https://developercertificate.org/). It is a
lightweight, sign-off-based alternative to a CLA: you are not assigning
copyright, only certifying that you have the right to submit the code under the
project's license.

Every commit must carry a `Signed-off-by` line that matches the commit author,
which certifies the text below:

```
Developer Certificate of Origin
Version 1.1

By making a contribution to this project, I certify that:

(a) The contribution was created in whole or in part by me and I have the right
    to submit it under the open source license indicated in the file; or
(b) The contribution is based upon previous work that, to the best of my
    knowledge, is covered under an appropriate open source license and I have
    the right under that license to submit that work with modifications; or
(c) The contribution was provided directly to me by some other person who
    certified (a), (b) or (c) and I have not modified it.
(d) I understand and agree that this project and the contribution are public and
    that a record of the contribution (including all personal information I
    submit with it, including my sign-off) is maintained indefinitely and may be
    redistributed consistent with this project or the open source license(s)
    involved.
```

Add the sign-off automatically by committing with `-s`:

```bash
git commit -s -m "your message"
```

which appends, using your `git config user.name` / `user.email`:

```
Signed-off-by: Your Name <you@example.com>
```

If you forget it on the last commit, `git commit --amend -s --no-edit` fixes it;
for older commits use an interactive rebase.

## Development

See the "Development" section in the [README](https://github.com/eirueimi/unified-cd/blob/main/README.md) for build and test
commands (`make build`, `make test`, `make dev-go`, `make dev-ui`, …). Please run
the tests before opening a pull request.

### Local git hooks (secret and PII guard)

Run `make hooks` once per clone. It installs `pre-commit` and `commit-msg` hooks
into the shared git hooks directory (all worktrees; `core.hooksPath` is not used,
so Git LFS hooks keep working; `make hooks HOOKS_ARGS=--force` replaces a different
existing hook). They block personal webmail in the commit author/committer
identity or message (trailers included) and home-directory paths or webmail on
added staged lines, naming `file:line` with the value masked. The patterns and
placeholder allowlist are in `scripts/pii-patterns.txt`, shared with the CI test
`TestNoPIIInTrackedFiles`. Use a noreply address
(`<id>+<name>@users.noreply.github.com`) as your git email; `git commit --no-verify`
bypasses the hooks.

`pre-commit` also runs [gitleaks](https://github.com/gitleaks/gitleaks) on the
staged changes (`gitleaks git --pre-commit --staged --redact`) and blocks the
commit on a finding; matches are redacted in the output. It is skipped with a
one-line hint if `gitleaks` is not on your `PATH`, so install it once:

```bash
winget install gitleaks.gitleaks   # Windows
brew install gitleaks              # macOS
# Linux: download the release tarball from https://github.com/gitleaks/gitleaks/releases
# (or use your distribution's package, if it has one)
```

CI runs the same scan over the full history and the tree (the `secret-scan` job),
so a bypassed or missing hook is still caught on the pull request. Rules and
allowlists are in `.gitleaks.toml`, which extends the gitleaks defaults. If a
finding is a placeholder (`$TOKEN`, `<token>`) or a test fixture, prefer changing
the text to a placeholder or building the value at runtime in the test; if that is
not possible, add the narrowest entry that fits (one rule, one path or one
placeholder pattern) with a comment saying why. A real credential must be
rotated, never allowlisted; removing it in a later commit does not remove it
from history. `git commit --no-verify` bypasses the local hook only.

### Changing GitHub Actions workflows

Every action the workflows use is pinned to a commit in
`.github/workflows/actions.lock`, and the runner refuses an action that is not in
it. After adding a workflow, or adding or changing a `uses:` line, regenerate the
lockfile with the [`gh actions-lock`](https://github.com/github/gh-actions-lock)
extension and commit it together with the workflow change:

```sh
gh extension install github/gh-actions-lock   # once
gh actions-lock                               # pin new workflows and actions
gh actions-lock --relock                      # move existing pins to the current commit of their ref
```

The `actions-lock` workflow runs `gh actions-lock --verify` on pull requests that
touch `.github/workflows/`. When a Dependabot pull request bumps an action and
this check fails, run `gh actions-lock` on its branch and push the result.

### Dependency vulnerabilities

Two automations watch for vulnerable dependencies. Both stop at a pull request or an issue; a person reviews and merges the fix.

- **Dependabot security updates** (`.github/dependabot.yml`) open a pull request when a Go module, an npm package in `web/` or `editors/vscode/`, or a GitHub Action has a published advisory with a fixed version. Updates of one ecosystem are grouped into one pull request, labelled `dependencies` and `security`. Routine version updates are turned off (`open-pull-requests-limit: 0`). Security updates must be enabled in the repository settings ("Code security": Dependabot alerts and Dependabot security updates).
- **govulncheck** (`.github/workflows/vulncheck.yml`) scans the shipped binaries (`./cmd/...`) on every change to `go.mod` or `go.sum`, and daily. It reports only vulnerabilities the code can reach, and it covers the Go standard library, which Dependabot does not. A scheduled (or manually dispatched) run that finds a reachable standard library vulnerability whose fix is a patch release in the current Go minor line (for example 1.26.11 to 1.26.12) opens a pull request on the branch `govulncheck/go<version>`. It raises the `go` directive in `go.mod`, the `golang:` base images in `docker/*.Dockerfile` and the version in `README.md`, after `go build ./...` passes with the new toolchain, and is labelled `dependencies` and `security`. Pull requests created with `GITHUB_TOKEN` do not start `pull_request` workflows, so the workflow starts `ci.yml` on the branch with `workflow_dispatch`; its checks appear on the head commit of the pull request. Anything the pull request cannot fix (a module outside the standard library, a vulnerability with no fix, or a fix only in a newer Go minor line) opens one issue labelled `govulncheck`, or comments on the open one; there, raise the Go version by hand in the same three places. The repository setting "Allow GitHub Actions to create and approve pull requests" must be on.

Not covered: the base images of `docker/*.Dockerfile` (Dependabot has no security updates for container images) and test-only helpers, such as the Docker client used by the store tests.

### Integration tests

`go test ./...` (and `make test`) runs the unit tests. Several groups of tests need a
real runtime and sit behind build tags, so they are skipped unless asked for:

| Tag | What it needs | Run |
|---|---|---|
| `integration` | a container runtime (docker, podman or nerdctl) | `go test -tags integration ./internal/agent/ -run 'SecCtx\|ClaimPod\|ProbeSecurityContext' -count=1 -v` |
| `k8s` | a Kubernetes cluster (kind) and a shim image | see the `k8s` job in `.github/workflows/ci.yml` |
| `garage` | a running Garage (S3-compatible) server | start Garage with the `docker run` in the `garage` job of `.github/workflows/ci.yml`, then `UNIFIED_TEST_S3_ENDPOINT=localhost:3900 UNIFIED_TEST_S3_BUCKET=ucd-test UNIFIED_TEST_S3_KEY=garageadmin UNIFIED_TEST_S3_SECRET=garageadmin12345 go test -tags garage ./internal/objectstore/ -count=1 -v` |
| `gcs` | a GCS bucket and HMAC credentials | `UNIFIED_TEST_GCS_BUCKET=... UNIFIED_TEST_GCS_KEY=... UNIFIED_TEST_GCS_SECRET=... go test -tags gcs ./internal/objectstore/ -run GCS -v` (skips without credentials; not run in CI) |

Environment variables for the `integration` tests:

- `UCD_TEST_CONTAINER_RUNTIME` selects the runtime: `docker`, `podman` or
  `nerdctl`. Unset, the first one installed is used. CI sets it per matrix leg
  (`host-runtime-integration`: rootful docker, rootless podman, rootless docker),
  because a machine with both docker and podman would otherwise always test docker.
- `UCD_TEST_WSBASE` is a directory the runtime can bind-mount with real Linux
  semantics (setgid inheritance, `chown`). The securityContext tests need it on
  Windows and macOS, where the default (a temp directory on the host disk) goes
  through a file-sharing mount that drops both; there the startup probe fails and
  the tests skip with a message saying so. Under Docker Desktop, use a path inside
  the VM that is not `noexec` (not `/tmp`), for example by running the test binary
  in a container that mounts the Docker socket and a VM directory at the same
  path.
- `UCD_REQUIRE_RUNTIME=1` (implied by `CI`) turns "no runtime / no shim / no
  cluster" from a skip into a failure, because `go test` reports a skip as ok.
  The CI jobs also run `.github/scripts/check-test-json.sh` over `go test -json`,
  which fails on any skipped test of the required set (other than the documented
  host-only cases) and on a wrong number of passed parity subtests.
- `UCD_TEST_EXPECT_ROOTLESS=1` (set by the rootless CI legs) asserts the startup
  probe saw a rootless runtime.

The securityContext parity golden is `paritycases.SecurityContextCases()`. The
same cases run against a real container runtime
(`internal/agent/secctx_parity_integration_test.go`) and a real kubelet
(`internal/k8sagent/secctx_parity_k8s_test.go`, tag `k8s`), and must produce the
same output. A difference between the two is a design question, not a test to
adjust.

Two things the golden does not compare:

- The two volume-drift cases (`secctx-volume-regroup-always`,
  `secctx-volume-onrootmismatch-skips`) are host-only. They need a root-owned
  leftover in a volume that outlives a run, and the kubelet applies `fsGroup` when
  it sets a volume up, before any container can write; kind's `local-path` PVCs
  are never regrouped at all (design 6.5). On Kubernetes they skip, and CI
  allows exactly those two skips.
- The Kubernetes side emulates the `unified-artifact` sidecar with a plain
  container that has only the pod's `securityContext`. That relies on the real
  sidecar never carrying a container-level `securityContext`, which
  `TestBuildPod_ArtifactSidecarHasNoContainerSecurityContext`
  (`internal/k8sagent/podbuilder_test.go`) pins. Without that test, artifact
  case `secctx-artifact-container-level` could not fail on the Kubernetes side.

