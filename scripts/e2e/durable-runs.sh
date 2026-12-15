#!/usr/bin/env bash
# Durable runs survive the loss of the Kubernetes agent pod.
#
# Runs nine scenarios (a..i, see test/k8s-durable/README.md) against a chart
# install, force-kills the agent pod(s) that own them (--grace-period=0
# --force) while each is in its target state, and asserts that every run still
# finishes correctly and that nothing was run, logged or released twice. Then
# (g-race) force-kills the owner of an approval-waiting run and approves it at
# once, and asserts the run still ends Succeeded.
#
# Environment:
#   NS              namespace of the chart install (required)
#   UCD_TOKEN_FILE  file holding an admin PAT (required)
#   JOB_NS          namespace the job pods run in (default: ci)
#   AGENT_STALE_AFTER  controller --agent-stale-after for the test (default: 30s;
#                   the controller default is 90s). The jobs' sleeps are sized
#                   for 30s; raise them too if you raise this.
#   REAPER_INTERVAL controller --reaper-interval for the test (default: 5s)
#   TIMEOUT_FINISH  seconds to wait for every run to finish (default: 900)
#   DIAG_DIR        directory that keeps the killed agent pods' logs after the
#                   script exits (default: a temporary directory, removed on
#                   exit; the logs are printed on failure either way)
#
# Needs bash 4+ (associative arrays), curl, kubectl, node. Every network call is time-bounded. Exits
# non-zero after printing "scenario <letter>: <what failed>" for each failure.
set -Eeuo pipefail

NS=${NS:?set NS to the chart install namespace}
UCD_TOKEN_FILE=${UCD_TOKEN_FILE:?set UCD_TOKEN_FILE to a file holding an admin PAT}
JOB_NS=${JOB_NS:-ci}
TIMEOUT_FINISH=${TIMEOUT_FINISH:-900}
AGENT_STALE_AFTER=${AGENT_STALE_AFTER:-30s}
REAPER_INTERVAL=${REAPER_INTERVAL:-5s}
PORT=18081
BASE="http://127.0.0.1:$PORT"
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
JOBS="$ROOT/test/k8s-durable/jobs"
WORK=$(mktemp -d)
DIAG_DIR=${DIAG_DIR:-$WORK/diag}
mkdir -p "$DIAG_DIR"
PF_PID=""
LOG_PIDS=()
NODE_LABELLED=""
FAILED=()

cleanup() {
  [ -n "$PF_PID" ] && kill "$PF_PID" 2>/dev/null || true
  # ${a[@]+...}: an empty array is "unbound" under set -u before bash 4.4.
  for p in ${LOG_PIDS[@]+"${LOG_PIDS[@]}"}; do kill "$p" 2>/dev/null || true; done
  if [ -n "$NODE_LABELLED" ]; then
    kc label node "$NODE_LABELLED" ucd-e2e/release- --overwrite >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

# kc: every kubectl call is bounded (the long-running port-forward and the
# rollout/wait calls carry their own limits).
kc() { kubectl --request-timeout=20s "$@"; }

[ -s "$UCD_TOKEN_FILE" ] || { echo "token file $UCD_TOKEN_FILE is empty or missing"; exit 2; }
TOKEN=$(cat "$UCD_TOKEN_FILE")

# ---- helpers -----------------------------------------------------------------

# js EXPR: evaluate EXPR with `d` bound to the JSON document on stdin; strings
# print bare, everything else as JSON.
# Empty or invalid input, or an expression that throws, prints one line to
# stderr and fails (no stack trace); the ERR trap then names the scenario.
js() {
  node -e 'let s="";process.stdin.on("data",c=>s+=c).on("end",()=>{try{const d=s.trim()===""?null:JSON.parse(s);const r=eval(process.argv[1]);console.log(r===undefined?"":typeof r==="string"?r:JSON.stringify(r))}catch(e){console.error("js: "+e.message+" (input: "+s.slice(0,80).replace(/\n/g," ")+")");process.exit(3)}})' "$1"
}

start_pf() {
  kubectl -n "$NS" port-forward svc/unified-cd-controller "$PORT:80" >>"$WORK/pf.log" 2>&1 &
  PF_PID=$!
  sleep 2
}

# api METHOD PATH [curl args...]: authenticated, time-bounded; restarts a dead
# port-forward first.
api() {
  local m=$1 p=$2
  shift 2
  if [ -z "$PF_PID" ] || ! kill -0 "$PF_PID" 2>/dev/null; then start_pf; fi
  # A GET is retried (the port-forward can drop a connection); a POST is not,
  # since a lost response must not trigger a run twice.
  local tries=1 i
  [ "$m" = GET ] && tries=3
  for i in $(seq 1 "$tries"); do
    curl -fsS --connect-timeout 3 --max-time 15 -X "$m" -H "Authorization: Bearer $TOKEN" "$@" "$BASE$p" && return 0
    [ "$i" -lt "$tries" ] && sleep 2
  done
  return 1
}

# apic: api that returns empty output instead of failing, for polling.
apic() { api "$@" 2>/dev/null || true; }

# CUR names the scenario (or phase) being worked on, for the ERR trap below.
CUR=setup

# Any command that fails outside a condition (a transient API failure in an
# assignment, say) prints the scenario letter and the state instead of
# exiting silently.
on_err() { # on_err LINE COMMAND
  trap - ERR
  fail "$CUR" "command failed at line $1: $2"
  dump_state
  exit 1
}
trap 'on_err "$LINENO" "$BASH_COMMAND"' ERR

fail() { # fail LETTER MESSAGE
  echo "scenario $1: $2"
  FAILED+=("$1")
}

die() { # die LETTER MESSAGE: a failure after which nothing else can be judged
  fail "$1" "$2"
  dump_state
  exit 1
}

dump_state() {
  set +e
  echo "== runs"
  for l in a b c d e f g h i g-race; do
    id=$(run_of "$l")
    [ -n "$id" ] || continue
    echo "-- $l $id: $(apic GET "/api/v1/runs/$id" | js '`${d.status} claimedBy=${d.claimedBy} epoch=${d.claimEpoch} takeoverAfter=${d.takeoverAfter}`' 2>/dev/null)"
    apic GET "/api/v1/runs/$id/steps" | js 'd.map(x=>`   ${x.index} ${x.name} ${x.variant||""} ${x.status}`).join("\n")' || true
  done
  kc -n "$NS" get pods -o wide || true
  kc -n "$JOB_NS" get pods -o wide || true
  kc -n "$NS" logs deployment/unified-cd-controller --tail=80 || true
  # The killed agent pods cannot be asked for their logs any more (a
  # force-deleted pod has no --previous): print what was streamed from them.
  for f in "$DIAG_DIR"/agent-*.log; do
    [ -f "$f" ] || continue
    echo "== killed agent pod log $(basename "$f") (last 300 lines; full file in DIAG_DIR)"
    tail -n 300 "$f"
  done
}

declare -A RUN
run_of() { echo "${RUN[$1]:-}"; }
job_of() { # scenario letter -> job name
  case $1 in
    a) echo e2e-long-step ;; b) echo e2e-matrix-parallel ;; c) echo e2e-retry-backoff ;;
    d) echo e2e-post-hook ;; e) echo e2e-finally ;; f) echo e2e-call-parent ;;
    g) echo e2e-approval ;; h) echo e2e-pending-pod ;; i) echo e2e-secret-output ;;
  esac
}
LETTERS="a b c d e f g h i"

# logs RUN OUT: every log line of RUN as "stepIndex<TAB>stream<TAB>line".
logs() {
  local id=$1 out=$2 after=0 page n
  : >"$out"
  while :; do
    page=$(apic GET "/api/v1/runs/$id/logs?after=$after")
    [ -n "$page" ] || break
    n=$(printf '%s' "$page" | js 'd.length')
    [ "$n" -gt 0 ] || break
    printf '%s' "$page" | js 'd.map(l=>`${l.stepIndex}\t${l.stream}\t${l.line}`).join("\n")' >>"$out"
    echo >>"$out"
    after=$(printf '%s' "$page" | js 'd[d.length-1].seq')
    [ "$n" -ge 1000 ] || break
  done
  sed -i '/^$/d' "$out"
}

run_status() { apic GET "/api/v1/runs/$1" | js 'd.status' 2>/dev/null || true; }
log_has() { # log_has RUN PATTERN: the run's log contains a line matching the ERE
  local f="$WORK/poll-$1.log"
  logs "$1" "$f"
  grep -Eq "$2" "$f"
}

# ---- setup -------------------------------------------------------------------

# A short agent-liveness window and sweep interval make the takeover start
# about 30-45 s after the kill instead of about 2 minutes, which is what lets
# the jobs' sleeps be short. Production defaults are 90s and 30s.
echo "== controller: UNIFIED_TAKEOVER_TIMEOUT=10m UNIFIED_AGENT_STALE_AFTER=$AGENT_STALE_AFTER UNIFIED_REAPER_INTERVAL=$REAPER_INTERVAL"
kc -n "$NS" set env deployment/unified-cd-controller UNIFIED_TAKEOVER_TIMEOUT=10m \
  UNIFIED_AGENT_STALE_AFTER="$AGENT_STALE_AFTER" UNIFIED_REAPER_INTERVAL="$REAPER_INTERVAL" >/dev/null
kubectl -n "$NS" rollout status deployment/unified-cd-controller --timeout=5m
kubectl -n "$NS" wait --for=condition=Available deployment/unified-cd-controller --timeout=5m
start_pf

for i in $(seq 1 30); do api GET /api/v1/agents -o "$WORK/agents.json" 2>/dev/null && break; sleep 2; done
echo "== both agent replicas registered and alive"
for i in $(seq 1 60); do
  n=$(apic GET /api/v1/agents | js 'd.filter(a=>(a.labels||[]).includes("kind:kubernetes")).length') || n=0
  [ "${n:-0}" -ge 2 ] && break
  sleep 3
done
[ "${n:-0}" -ge 2 ] || die setup "fewer than 2 kind:kubernetes agents are registered"

SECRET_VALUE="e2e-secret-$(date +%s)-$RANDOM$RANDOM"
echo "== secret E2E_SECRET"
api POST /api/v1/secrets -H 'Content-Type: application/json' \
  -d "{\"name\":\"E2E_SECRET\",\"value\":\"$SECRET_VALUE\"}" -o /dev/null || die setup "creating secret E2E_SECRET failed"

echo "== jobs"
for f in "$JOBS"/*.yaml; do
  body=$(node -e 'process.stdout.write(JSON.stringify({yaml: require("fs").readFileSync(process.argv[1],"utf8")}))' "$f")
  api POST /api/v1/jobs -H 'Content-Type: application/json' -d "$body" -o /dev/null || die setup "applying $f failed"
done

# ---- 1. trigger every scenario concurrently and wait for the target states ----

# The node label that releases the Pending pod of (h) must be absent now.
NODE=$(kc get nodes -o jsonpath='{.items[0].metadata.name}')
kc label node "$NODE" ucd-e2e/release- >/dev/null 2>&1 || true

echo "== trigger"
for l in $LETTERS; do
  CUR=$l
  RUN[$l]=$(api POST /api/v1/runs -H 'Content-Type: application/json' -d "{\"jobName\":\"$(job_of "$l")\"}" | js 'd.id') \
    || die "$l" "triggering $(job_of "$l") failed"
  [ -n "${RUN[$l]}" ] || die "$l" "no run id for $(job_of "$l")"
  echo "   $l ${RUN[$l]}"
done

# in_state LETTER: true while the scenario's run is in its target state.
in_state() {
  local l=$1 id=${RUN[$1]} f="$WORK/state-$1.log"
  [ "$(run_status "$id")" = Running ] || return 1
  case $l in
    a) logs "$id" "$f"; [ "$(grep -c "^0.stdout." "$f")" -ge 5 ] ;;
    b) [ "$(apic GET "/api/v1/runs/$id/steps" | js 'd.filter(s=>s.index===0&&s.matrix&&s.status==="Running").length')" -ge 3 ] ;;
    c) logs "$id" "$f"; grep -q 'retry 2/3' "$f" && ! grep -q 'attempt 2' "$f" ;;
    d) logs "$id" "$f"; grep -q 'post-start' "$f" && ! grep -q 'post-done' "$f" ;;
    e) logs "$id" "$f"; grep -q 'fin-start' "$f" && ! grep -q 'fin-done' "$f" ;;
    f) local child
       child=$(apic GET "/api/v1/runs/$id/steps" | js '(d.find(s=>s.name==="c")||{}).childRunId||""')
       [ -n "$child" ] && [ "$(run_status "$child")" = Running ] ;;
    g) [ "$(apic GET "/api/v1/runs/$id/approvals" | js 'd.filter(a=>a.status==="Pending").length')" = 1 ] ;;
    h) [ -n "$(apic GET "/api/v1/runs/$id" | js 'd.claimedBy||""')" ] \
       && [ "$(kc -n "$JOB_NS" get pods -l "unified-cd/runId=$id" -o jsonpath='{.items[0].status.phase}' 2>/dev/null)" = Pending ] ;;
    i) logs "$id" "$f"; grep -q 'val-' "$f" ;;
  esac
}

CUR=wait
echo "== wait until every run is in its target state at the same time"
ready=""
deadline=$((SECONDS + 300))
while [ $SECONDS -lt $deadline ]; do
  missing=""
  for l in $LETTERS; do in_state "$l" || missing="$missing $l"; done
  [ -z "$missing" ] && { ready=1; break; }
  echo "   not yet in target state:$missing"
  sleep 3
done
[ -n "$ready" ] || die "${missing# }" "did not reach its target state within 5 minutes (all together)"

# ---- 2. kill the agent pod(s) that own the runs ------------------------------

declare -A OWNER_BEFORE EPOCH_BEFORE
OWNERS=""
CUR=kill
for l in $LETTERS; do
  CUR=$l
  OWNER_BEFORE[$l]=$(api GET "/api/v1/runs/${RUN[$l]}" | js 'd.claimedBy||""')
  EPOCH_BEFORE[$l]=$(api GET "/api/v1/runs/${RUN[$l]}" | js 'd.claimEpoch||0')
  OWNERS="$OWNERS ${OWNER_BEFORE[$l]}"
done
# Agent IDs are not pod names; the agent registers its hostname (= pod name).
AGENT_PODS=""
for id in $(printf '%s\n' $OWNERS | sort -u); do
  pod=$(api GET /api/v1/agents | ID="$id" js '(d.find(a=>a.id===process.env.ID)||{}).hostname||""')
  [ -n "$pod" ] || die setup "no agent record for owner $id"
  AGENT_PODS="$AGENT_PODS $pod"
done
echo "== owners of the runs:$AGENT_PODS"
for l in $LETTERS; do echo "   $l owner=${OWNER_BEFORE[$l]}"; done

# (h) Queued is a short-lived state: sample it from before the kill.
H_QUEUED_SEEN=""
HOLD_FILE="$WORK/h-queued"
(
  while :; do
    [ "$(curl -fsS --connect-timeout 3 --max-time 5 -H "Authorization: Bearer $TOKEN" "$BASE/api/v1/runs/${RUN[h]}" 2>/dev/null | js 'd.status')" = Queued ] && echo seen >"$HOLD_FILE"
    sleep 1
  done
) &
SAMPLER_PID=$!
trap 'kill $SAMPLER_PID 2>/dev/null || true; cleanup' EXIT

# Stream each owner's log from now until its process dies, so a failure can be
# traced to what the killed agent did in its last seconds (a force-deleted pod
# leaves nothing for `kubectl logs --previous`).
for pod in $AGENT_PODS; do
  kubectl -n "$NS" logs -f "$pod" --timestamps >"$DIAG_DIR/agent-$pod.log" 2>&1 &
  LOG_PIDS+=("$!")
done
sleep 1

KILLED_AT=$(date +%s)
for pod in $AGENT_PODS; do
  echo "== force-deleting pod $pod"
  kc -n "$NS" delete pod "$pod" --grace-period=0 --force --wait=false
done

# ---- 3. release the node label; approve (g) after the takeover ---------------

# The old owner must be gone and a different agent must hold (g) under a newer
# claim epoch before the approval is posted: the scenario is "approve on the
# agent that took over". (claimEpoch >= 1 alone is already true for the first
# claim, which would post the approval while the killed agent may still run.)
echo "== wait for the killed agent pods to be gone"
for pod in $AGENT_PODS; do
  kubectl -n "$NS" wait --for=delete "pod/$pod" --timeout=120s >/dev/null 2>&1 \
    || die g "agent pod $pod still exists 2 minutes after the force delete"
done
echo "== wait for the takeover of (g), then approve it"
taken=""
for i in $(seq 1 200); do
  r=$(apic GET "/api/v1/runs/${RUN[g]}")
  if [ -n "$r" ] && [ "$(printf '%s' "$r" | BEFORE_EPOCH="${EPOCH_BEFORE[g]}" BEFORE_OWNER="${OWNER_BEFORE[g]}" \
      js '(d.claimEpoch||0)>Number(process.env.BEFORE_EPOCH) && !!d.claimedBy && d.claimedBy!==process.env.BEFORE_OWNER')" = true ]; then
    taken=1; break
  fi
  # A run that ended before the approval was posted cannot be taken over.
  case "$(printf '%s' "$r" | js 'd.status' 2>/dev/null)" in
    Succeeded|Failed|Cancelled) die g "run ended as '$(printf '%s' "$r" | js 'd.status')' before it was taken over (claimedBy=$(printf '%s' "$r" | js 'd.claimedBy||""') epoch=$(printf '%s' "$r" | js 'd.claimEpoch||0'))" ;;
  esac
  sleep 3
done
[ -n "$taken" ] || die g "run was not taken over within 10 minutes of the kill"
echo "   (g) taken over by $(printf '%s' "$r" | js 'd.claimedBy') epoch $(printf '%s' "$r" | js 'd.claimEpoch')"
G_STEP=$(api GET "/api/v1/runs/${RUN[g]}/approvals" | js 'd.find(a=>a.status==="Pending").stepIndex')
[ -n "$G_STEP" ] || die g "approval is no longer pending after takeover"

echo "== label node $NODE ucd-e2e/release=yes"
kc label node "$NODE" ucd-e2e/release=yes --overwrite >/dev/null
NODE_LABELLED=$NODE

api POST "/api/v1/runs/${RUN[g]}/approvals/$G_STEP" -H 'Content-Type: application/json' \
  -d '{"decision":"approve","comment":"e2e"}' -o /dev/null || die g "approving step $G_STEP failed"

# ---- 4. wait for every run, then assert --------------------------------------

echo "== wait for every run to finish (timeout ${TIMEOUT_FINISH}s)"
deadline=$((SECONDS + TIMEOUT_FINISH))
while [ $SECONDS -lt $deadline ]; do
  pending=""
  for l in $LETTERS; do
    case "$(run_status "${RUN[$l]}")" in Succeeded|Failed|Cancelled) ;; *) pending="$pending $l" ;; esac
  done
  [ -z "$pending" ] && break
  echo "   still running:$pending"
  sleep 10
done
kill "$SAMPLER_PID" 2>/dev/null || true
[ -f "$HOLD_FILE" ] && H_QUEUED_SEEN=1

CUR=final
for l in $LETTERS; do
  CUR=$l
  id=${RUN[$l]}
  # Logs and steps first, so the per-scenario counts below stay valid (and
  # say what happened) when the run did not succeed.
  steps="$WORK/steps-$l.json"
  api GET "/api/v1/runs/$id/steps" >"$steps"
  logs "$id" "$WORK/final-$l.log"
  st=$(run_status "$id")
  if [ "$st" != Succeeded ]; then
    fail "$l" "run $id ended as '$st', expected Succeeded; steps: $(js 'd.filter(s=>s.kind!=="sidecar").map(s=>s.name+"="+s.status).join(",")' <"$steps")"
    grep -E 'unified-cd: |failed to execute' "$WORK/final-$l.log" | head -5 | sed "s/^/   $l log: /" || true
    continue
  fi

  # Every step exactly once: no (index, variant) pair is reported twice, and no
  # step is left unfinished.
  dup=$(js 'const k={};const dup=[];d.filter(s=>s.kind!=="sidecar").forEach(s=>{const key=s.index+"/"+(s.variant||"");if(k[key])dup.push(key);k[key]=1});dup.join(",")' <"$steps")
  [ -z "$dup" ] || fail "$l" "steps reported more than once: $dup"
  bad=$(js 'd.filter(s=>s.kind!=="sidecar"&&s.status!=="Succeeded").map(s=>s.name+"="+s.status).join(",")' <"$steps")
  [ -z "$bad" ] || fail "$l" "steps not Succeeded: $bad"

  # The run was taken over (or, for h, requeued and claimed again). The claim
  # epoch only grows: a claim, a takeover and a requeue each add one.
  epoch=$(api GET "/api/v1/runs/$id" | js 'd.claimEpoch||0')
  owner=$(api GET "/api/v1/runs/$id" | js 'd.claimedBy||""')
  before=${EPOCH_BEFORE[$l]}
  case $l in
    # h: taken over, requeued (no step had run), then claimed again: at least
    # three steps past the epoch at the kill. A plain takeover adds only one.
    h) [ "$epoch" -ge $((before + 3)) ] || fail h "claimEpoch went from $before to $epoch: expected a takeover, a requeue and a fresh claim (+3) because no step had run" ;;
    *) [ "$epoch" -gt "$before" ] || fail "$l" "claimEpoch stayed at $epoch: the run was never taken over" ;;
  esac
  echo "   $l: claimEpoch=$before->$epoch owner=$owner (before the kill: ${OWNER_BEFORE[$l]})"
done

count() { # count LETTER REGEX: lines of the final log matching REGEX
  grep -Ec "$2" "$WORK/final-$1.log" || true
}

# (a) the long step's stdout is exactly 1..180.
CUR=a
seq 1 180 >"$WORK/want-a"
awk -F'\t' '$1 == 0 && $2 == "stdout" { print $3 }' "$WORK/final-a.log" >"$WORK/got-a"
if ! diff -q "$WORK/want-a" "$WORK/got-a" >/dev/null; then
  fail a "long step stdout is not exactly 1..180 ($(wc -l <"$WORK/got-a") lines); first difference: $(diff "$WORK/want-a" "$WORK/got-a" | head -3 | tr '\n' ' ')"
fi

# (b) each member started and ended once.
CUR=b
for n in 1 2 3; do
  [ "$(count b "(^|	)start $n\$")" = 1 ] || fail b "member $n: 'start $n' appears $(count b "(^|	)start $n\$") times"
  [ "$(count b "(^|	)end $n\$")" = 1 ] || fail b "member $n: 'end $n' appears $(count b "(^|	)end $n\$") times"
done

# (c) succeeded on attempt 3, each attempt ran once, two backoffs.
CUR=c
[ "$(count c '	attempt [0-9]+$')" = 3 ] || fail c "expected exactly 3 attempt lines, got $(count c '	attempt [0-9]+$')"
for n in 1 2 3; do
  [ "$(count c "	attempt $n\$")" = 1 ] || fail c "'attempt $n' appears $(count c "	attempt $n\$") times"
done
[ "$(count c 'retry [0-9]/3 after')" = 2 ] || fail c "expected 2 retry separators, got $(count c 'retry [0-9]/3 after')"

# (d) the hook ran once, to the end.
CUR=d
[ "$(count d '	post-start$')" = 1 ] || fail d "'post-start' appears $(count d '	post-start$') times"
[ "$(count d '	post-done$')" = 1 ] || fail d "'post-done' appears $(count d '	post-done$') times"

# (e) the finally step ran once, to the end.
CUR=e
[ "$(count e '	fin-start$')" = 1 ] || fail e "'fin-start' appears $(count e '	fin-start$') times"
[ "$(count e '	fin-done$')" = 1 ] || fail e "'fin-done' appears $(count e '	fin-done$') times"

# (f) exactly one child run, once finished, and the parent continued.
CUR=f
children=0
for cid in $(api GET "/api/v1/runs?jobName=e2e-call-child" | js 'd.map(r=>r.id).join(" ")'); do
  [ "$(api GET "/api/v1/runs/$cid" | js '(d.calledBy||d.parent||{}).parentRunId||""')" = "${RUN[f]}" ] && children=$((children + 1))
done
total_children=$(api GET "/api/v1/runs?jobName=e2e-call-child" | js 'd.length')
[ "$children" = 1 ] || fail f "expected exactly one child run of the parent, found $children (of $total_children runs of the child job)"
[ "$(count f '	after-call$')" = 1 ] || fail f "'after-call' appears $(count f '	after-call$') times"
[ "$(count f '	child-done$')" -le 1 ] || fail f "child log not once"

# (g) the approval was decided once and the run continued.
CUR=g
[ "$(count g '	approved-and-continued$')" = 1 ] || fail g "'approved-and-continued' appears $(count g '	approved-and-continued$') times"
[ "$(count g '	built$')" = 1 ] || fail g "'built' appears $(count g '	built$') times"
decided=$(api GET "/api/v1/runs/${RUN[g]}/approvals" | js 'd.filter(a=>a.status==="Approved").length')
[ "$decided" = 1 ] || fail g "expected one Approved approval, found $decided"

# (h) requeued: the run went Queued again (or was re-claimed by another agent), and ran its step once.
CUR=h
h_owner=$(api GET "/api/v1/runs/${RUN[h]}" | js 'd.claimedBy||""')
if [ -z "$H_QUEUED_SEEN" ] && [ "$h_owner" = "${OWNER_BEFORE[h]}" ]; then
  fail h "never went back to Queued and was not re-claimed by another agent"
fi
echo "   h: Queued observed=${H_QUEUED_SEEN:-no} owner before=${OWNER_BEFORE[h]} after=$h_owner"
[ "$(count h '	scheduled-after-release$')" = 1 ] || fail h "'scheduled-after-release' appears $(count h '	scheduled-after-release$') times"

# (i) the secret never appears in the log and the dependent step saw the output.
CUR=i
if grep -qF "$SECRET_VALUE" "$WORK/final-i.log"; then fail i "the secret value appears in the run log"; fi
if apic GET "/api/v1/runs/${RUN[i]}/logs/archive" | grep -qF "$SECRET_VALUE"; then fail i "the secret value appears in the log archive"; fi
outlen=$(grep -oE 'outlen=[0-9]+' "$WORK/final-i.log" | head -1 | cut -d= -f2)
[ -n "$outlen" ] && [ "$outlen" -gt 0 ] || fail i "the dependent step did not report a non-empty output (outlen='${outlen:-}')"
echo "   i: outlen=${outlen:-none} (raw 'val-'+secret would be $(( ${#SECRET_VALUE} + 4 )))"
[ "$(count i '	outlen=')" = 1 ] || fail i "'outlen=' appears $(count i '	outlen=') times"

# (a) the mutex was released: no holder is left for e2e, and a new run of a job with
# the same mutex starts at once.
holders=$(timeout 30 kubectl -n "$NS" exec deploy/postgres -- psql -U unified -d unified -Atc "select count(*) from mutex_holders where mutex_name='e2e'" 2>/dev/null || echo "?")
[ "$holders" = 0 ] || fail a "mutex 'e2e' still has $holders holder row(s) after the run finished"
api POST /api/v1/runs -H 'Content-Type: application/json' -d '{"jobName":"e2e-long-step"}' -o "$WORK/probe.json" \
  && PROBE=$(js 'd.id' <"$WORK/probe.json") || PROBE=""
if [ -n "$PROBE" ]; then
  acquired=""
  for i in $(seq 1 30); do
    [ "$(run_status "$PROBE")" = Running ] && { acquired=1; break; }
    sleep 2
  done
  [ -n "$acquired" ] || fail a "a new run with mutex 'e2e' did not start: the mutex was not released"
  api POST "/api/v1/runs/$PROBE/cancel" -o /dev/null || true
fi

# ---- 5. (g-race) approve within a second of killing the owner ---------------
#
# Scenario (g) above approves only after the takeover. This one approves right
# after the force delete, while the killed agent may still be draining: it may
# see the approval and finish the run itself, or (its token revoked with its
# pod) leave the run to a takeover. Either way the run must end Succeeded, with
# each step once; it must never be failed by the dying agent.
CUR=g-race
echo "== (g-race) approve within a second of force-deleting the owner"
kubectl -n "$NS" rollout status deployment/unified-cd-k8s-agent --timeout=5m >/dev/null \
  || die g-race "the agent Deployment did not become ready again"
for i in $(seq 1 60); do
  n=$(apic GET /api/v1/agents | js 'd.filter(a=>(a.labels||[]).includes("kind:kubernetes")).length') || n=0
  [ "${n:-0}" -ge 2 ] && break
  sleep 3
done
RUN[g-race]=$(api POST /api/v1/runs -H 'Content-Type: application/json' -d '{"jobName":"e2e-approval"}' | js 'd.id') \
  || die g-race "triggering e2e-approval failed"
GR=${RUN[g-race]}
echo "   g-race $GR"
pending=""
for i in $(seq 1 100); do
  [ "$(apic GET "/api/v1/runs/$GR/approvals" | js 'd.filter(a=>a.status==="Pending").length')" = 1 ] && { pending=1; break; }
  sleep 3
done
[ -n "$pending" ] || die g-race "the approval never became pending"
GR_OWNER=$(api GET "/api/v1/runs/$GR" | js 'd.claimedBy||""')
GR_POD=$(api GET /api/v1/agents | ID="$GR_OWNER" js '(d.find(a=>a.id===process.env.ID)||{}).hostname||""')
[ -n "$GR_POD" ] || die g-race "no agent record for owner $GR_OWNER"
GR_STEP=$(api GET "/api/v1/runs/$GR/approvals" | js 'd.find(a=>a.status==="Pending").stepIndex')
kubectl -n "$NS" logs -f "$GR_POD" --timestamps >"$DIAG_DIR/agent-$GR_POD.log" 2>&1 &
LOG_PIDS+=("$!")
sleep 1
echo "   force-deleting $GR_POD and approving at once"
kc -n "$NS" delete pod "$GR_POD" --grace-period=0 --force --wait=false >/dev/null 2>&1
api POST "/api/v1/runs/$GR/approvals/$GR_STEP" -H 'Content-Type: application/json' \
  -d '{"decision":"approve","comment":"e2e-race"}' -o /dev/null || die g-race "approving step $GR_STEP failed"
deadline=$((SECONDS + 600))
st=""
while [ $SECONDS -lt $deadline ]; do
  st=$(run_status "$GR")
  case "$st" in Succeeded|Failed|Cancelled) break ;; esac
  sleep 5
done
api GET "/api/v1/runs/$GR/steps" >"$WORK/steps-g-race.json"
logs "$GR" "$WORK/final-g-race.log"
r=$(api GET "/api/v1/runs/$GR")
echo "   g-race: $st claimEpoch=$(printf '%s' "$r" | js 'd.claimEpoch||0') owner=$(printf '%s' "$r" | js 'd.claimedBy||""') (killed: $GR_OWNER)"
if [ "$st" != Succeeded ]; then
  fail g-race "run $GR ended as '$st', expected Succeeded; steps: $(js 'd.filter(s=>s.kind!=="sidecar").map(s=>s.name+"="+s.status).join(",")' <"$WORK/steps-g-race.json")"
  grep -E 'unified-cd: |failed to execute' "$WORK/final-g-race.log" | head -5 | sed "s/^/   g-race log: /" || true
else
  [ "$(count g-race '	built$')" = 1 ] || fail g-race "'built' appears $(count g-race '	built$') times"
  [ "$(count g-race '	approved-and-continued$')" = 1 ] || fail g-race "'approved-and-continued' appears $(count g-race '	approved-and-continued$') times"
  bad=$(js 'd.filter(s=>s.kind!=="sidecar"&&s.status!=="Succeeded").map(s=>s.name+"="+s.status).join(",")' <"$WORK/steps-g-race.json")
  [ -z "$bad" ] || fail g-race "steps not Succeeded: $bad"
fi

if [ "${#FAILED[@]}" -gt 0 ]; then
  echo "FAILED scenarios: $(printf '%s\n' "${FAILED[@]}" | sort -u | tr '\n' ' ')"
  dump_state
  exit 1
fi
echo "all scenarios passed (killed at $KILLED_AT)"
