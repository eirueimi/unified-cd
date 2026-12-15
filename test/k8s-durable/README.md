# Durable runs on kind

`scripts/e2e/durable-runs.sh` proves that a run owned by a Kubernetes agent
survives that agent pod being killed with `kubectl delete pod --grace-period=0
--force`. CI runs it in the `helm` job (step "Durable runs survive agent loss").

## What it does

It applies the jobs in `jobs/`, triggers all nine runs at once and waits until
every one is in its target state at the same time, force-deletes the agent
pod(s) that own them, and then asserts that each run finishes `Succeeded` with
nothing run, logged or reported twice.

| | Job | State when the agent pod is killed |
|---|---|---|
| a | `long-step` | a `seq 1 180` step with `sleep 1`; the job holds `concurrency: {mutex: e2e}` |
| b | `matrix-parallel` | a matrix stage with 3 members running |
| c | `retry-backoff` | in the backoff of `retry: {attempts: 3, backoff: 75s}` |
| d | `post-hook` | inside a 100 s `post:` hook |
| e | `finally` | inside a 100 s `finally:` step |
| f | `call-parent`, `call-child` | a `call:` step waiting on a 75 s child run |
| g | `approval` | waiting for approval (approved through the API after the takeover) |
| h | `pending-pod` | claim pod Pending (`nodeSelector: {ucd-e2e/release: "yes"}`); the script labels the node afterwards |
| i | `secret-output` | an `outputs:` expression reads `{{ .Stdout }}` containing the secret `E2E_SECRET` (the script creates it) |

Assertions: every run Succeeded; every step reported once; (a) stdout is
exactly `1..180`; (b)-(e) each marker line appears exactly once; (c) shows
attempts 1, 2 and 3 once each (the steps API does not expose an attempt count,
so the log is the evidence); (f) the parent has exactly one child run; (g) one
approval, decided once; (h) went back to Queued or was claimed by another
agent with `claimEpoch` at least 3 above its value at the kill (a takeover, a
requeue and a fresh claim, because no step had run), and its step ran once; (i)
the secret value is in neither the log nor the
log archive and the dependent step saw the output; (a) leaves no
`mutex_holders` row for `e2e` and a new run with that mutex starts.

The script sets `UNIFIED_TAKEOVER_TIMEOUT=10m`, `UNIFIED_AGENT_STALE_AFTER=30s`
and `UNIFIED_REAPER_INTERVAL=5s` on the controller (override the last two with
the `AGENT_STALE_AFTER` and `REAPER_INTERVAL` environment variables), starts its
own port-forward on `18081`, and removes the node label on exit.

Why the jobs' sleeps are what they are: with the production defaults (agent
stale after 90 s, sweep every 30 s) a takeover starts about 2 minutes after the
kill. The shortened window (30 s, sweep every 5 s) starts it about 30-45 s after
the kill, so the sleeps are sized to keep each run in its target state while all
nine runs are brought up (tens of seconds) and still unfinished when the takeover
happens: 120 s for the matrix members, 100 s for the `post:` hook and the
`finally:` step, 75 s for the `call:` child, the secret step and the retry
backoff, and a 180-second counter for the long step. If you raise `AGENT_STALE_AFTER`,
raise these too. The window cannot go below 30 s (twice the agent heartbeat
interval); the controller refuses to start with a smaller value.

For (g) the approval is posted only after the killed agent pods are gone and the
run is held by a different agent under a higher `claimEpoch` than at the kill.
If (g) ends before that, the script fails at once with the run's status, owner
and epoch.

Because (g) waits for the takeover, it no longer races the killed agent. The
extra scenario **g-race**, run after the assertions above, covers that race: it
triggers one more `approval` run, force-deletes its owner and approves at once
(within about a second). The killed agent may still see the approval and finish
the run during its last seconds, or (its token revoked with its pod) leave it to
a takeover; either way the run must end `Succeeded` with `built` and
`approved-and-continued` once each and every step Succeeded.

From just before each kill, the script streams each owner pod's log
(`kubectl logs -f`) until the process dies: a force-deleted pod leaves nothing
for `kubectl logs --previous`.

## Running it locally

You need a chart install whose controller and agent are built from the tree
under test, with at least two agent replicas and `agent.config.maxConcurrent=10`
(nine runs plus a child are in flight at once), a kind (or any) cluster with a
single schedulable node, and `bash` 4 or newer (it uses associative arrays; stock macOS bash 3.2 is too old), `curl`, `kubectl` and `node` on `PATH`. Every `kubectl` call is bounded by `--request-timeout=20s`.

```bash
# 1. Build and load the images (see the helm job in .github/workflows/ci.yml for the full list
#    of third-party images the trial install needs), then install:
helm install unified-cd charts/unified-cd -n unified-cd --create-namespace \
  --set controller.image.repository=unified-cd-controller,controller.image.tag=ci \
  --set agent.image.repository=unified-cd-k8s-agent,agent.image.tag=ci \
  --set-string agent.config.sidecarImage=unified-cd-artifact-sidecar:ci \
  --set-string agent.config.shimImage=unified-cd-k8s-agent:ci \
  --set agent.config.maxConcurrent=10 --wait --timeout 10m

# 2. Exchange the one-time initial admin token for an admin PAT and keep it in a file.
kubectl -n unified-cd port-forward svc/unified-cd-controller 18080:80 &
init=$(kubectl -n unified-cd get secret unified-cd-initial-admin-token \
  -o jsonpath='{.data.UNIFIED_INITIAL_ADMIN_TOKEN}' | base64 -d)
(umask 077; curl -fsS -X POST -H 'Content-Type: application/json' \
  -d "{\"initialToken\":\"$init\"}" http://127.0.0.1:18080/api/v1/bootstrap \
  | node -e 'process.stdout.write(JSON.parse(require("fs").readFileSync(0,"utf8")).token)' > /tmp/admin.pat)
kill %1

# 3. Run it (about 7 minutes).
NS=unified-cd UCD_TOKEN_FILE=/tmp/admin.pat scripts/e2e/durable-runs.sh
```

Optional: `JOB_NS` (job namespace, default `ci`), `TIMEOUT_FINISH` (seconds to
wait for the runs to finish, default 900) and `DIAG_DIR` (keeps the killed agent
pods' logs after the script exits; by default they go to a temporary directory
that is removed on exit). CI sets `DIAG_DIR` and prints those logs in its
failure dump.

On failure the script prints `scenario <letter>: <what failed>` for each failed
scenario (for a run that did not succeed, with its step statuses and the first
`unified-cd:` diagnostic lines of its log) and dumps the runs, the pods, the
controller log and the last 300 lines of each killed agent pod's log.
