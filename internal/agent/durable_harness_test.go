package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
)

// This file is the test harness for durable runs: a fake controller that keeps
// a run's journal and enforces ownership (claim epoch and claiming agent), plus
// a scripted ExecBackend that honours StepExec. A test drives RunClaimDurable
// with runUntil, "kills" the agent at a chosen event, calls takeover and
// resume, and asserts on what the controller and the backend observed.

// durableEvent is one controller-side observation.
type durableEvent struct {
	// Kind is "journal", "step", "log", "outputs", "run-outputs" (a job-output
	// promotion, SetRunOutputs), "finish" (an accepted
	// FinishRun) or "finish-attempt" (every FinishRun request, including ones
	// the controller rejected).
	Kind string
	// Key and EntryKind describe a journal row (Key includes any "#r" suffix).
	Key       string
	EntryKind string
	// Status is the step status for "step" and the run status for "finish".
	Status    string
	StepIndex int
	// Line is the text of a "log" event; StreamKey is the stream key it carried.
	Line      string
	StreamKey string
	// Outputs is the body of an "outputs" event (SetStepOutputs).
	Outputs map[string]string
	Agent   string
}

type durableHarness struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	runID      string
	owner      string
	epoch      int
	agentSeq   int
	entries    []api.JournalEntry
	runStatus  api.RunStatus
	events     []durableEvent
	requests   map[string]int // "METHOD path-pattern" -> count
	logOffsets map[string]int64
	secrets    map[string]string
	// outputsFail is how many SetStepOutputs requests still answer 500.
	outputsFail int
	// onOutputs, when set, is called for every SetStepOutputs request before
	// outputsFail is applied.
	onOutputs func()
	// children are the child-run create requests the controller saw, and
	// childByKey the child each idempotency key created (like the controller,
	// a repeated key returns the existing child).
	children    []api.CreateChildRunRequest
	childByKey  map[string]string
	childStatus api.RunStatus
	// childOutputs is what GET /runs/{child}/outputs returns.
	childOutputs map[string]string
	// approval is the decision GET approvals reports ("" means Pending).
	approval string

	// stopAt, when set for the current run, is called for every event after it
	// was applied; returning true cancels the agent's lifecycle context.
	stopMu sync.Mutex
	stopAt func(durableEvent) bool
	cancel context.CancelFunc
	// dead is set when stopAt kills the agent: every later request of that
	// agent is refused, like the writes of a process that no longer exists.
	dead atomic.Bool
	// stepsSurviveDeath: see the steps handler.
	stepsSurviveDeath atomic.Bool
}

func newDurableHarness(t *testing.T) *durableHarness {
	t.Helper()
	h := &durableHarness{
		t: t, owner: "agent-1", agentSeq: 1, runStatus: api.RunRunning,
		requests: map[string]int{}, logOffsets: map[string]int64{},
		childByKey: map[string]string{}, childStatus: api.RunSucceeded,
	}
	shortenPollIntervals(t)

	mux := http.NewServeMux()
	handle := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			h.requests[pattern]++
			h.mu.Unlock()
			fn(w, r)
		})
	}
	// ownerOnly rejects requests from an agent that is not the current owner,
	// like the controller's ownership guard after a takeover.
	ownerOnly := func(w http.ResponseWriter, r *http.Request) bool {
		// An agent the harness killed (stopAt) writes nothing more, whichever
		// goroutine of it is still in flight.
		if h.dead.Load() {
			http.Error(w, "agent is dead", http.StatusForbidden)
			return false
		}
		h.mu.Lock()
		owner := h.owner
		h.mu.Unlock()
		if r.PathValue("agent") != owner {
			http.Error(w, "not the claiming agent", http.StatusForbidden)
			return false
		}
		return true
	}

	handle("POST /api/v1/agents/{agent}/runs/{runId}/journal", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		var req api.JournalAppendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		if req.ClaimEpoch != h.epoch {
			h.mu.Unlock()
			http.Error(w, "wrong claim epoch", http.StatusConflict)
			return
		}
		var evs []durableEvent
		for _, e := range req.Entries {
			want := int64(0)
			if n := len(h.entries); n > 0 {
				want = h.entries[n-1].Seq + 1
			}
			if e.Seq != want {
				h.mu.Unlock()
				http.Error(w, fmt.Sprintf("seq %d, want %d", e.Seq, want), http.StatusUnprocessableEntity)
				return
			}
			h.entries = append(h.entries, e)
			evs = append(evs, durableEvent{Kind: "journal", Key: e.Key, EntryKind: e.Kind, Agent: r.PathValue("agent")})
		}
		h.mu.Unlock()
		h.fire(evs...)
		_, _ = io.WriteString(w, `{}`)
	})
	handle("GET /api/v1/agents/{agent}/runs/{runId}/journal", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		h.mu.Lock()
		offs := make(map[string]int64, len(h.logOffsets))
		for k, v := range h.logOffsets {
			offs[k] = v
		}
		resp := api.JournalResponse{ClaimEpoch: h.epoch, Entries: append([]api.JournalEntry(nil), h.entries...), LogOffsets: offs}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	})
	handle("POST /api/v1/agents/{agent}/steps", func(w http.ResponseWriter, r *http.Request) {
		// stepsSurviveDeath lets a killed agent's step reports through while it
		// is still the owner (before takeover), so a test can see a report that
		// a stopping agent wrongly sends; by default a dead agent writes nothing.
		if h.stepsSurviveDeath.Load() {
			if r.PathValue("agent") != func() string { h.mu.Lock(); defer h.mu.Unlock(); return h.owner }() {
				http.Error(w, "not the claiming agent", http.StatusForbidden)
				return
			}
		} else if !ownerOnly(w, r) {
			return
		}
		var req api.StepReportRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.fire(durableEvent{Kind: "step", Status: req.Status, StepIndex: req.StepIndex, Key: req.StepName, Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/logs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/secrets/fetch", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		sec := map[string]string{}
		for k, v := range h.secrets {
			sec[k] = v
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(api.AgentFetchSecretsResponse{Secrets: sec})
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/steps/{idx}/logs/bulk", func(w http.ResponseWriter, r *http.Request) {
		// A dead agent's log flush is swallowed (accepted, not stored, offsets
		// unchanged) instead of refused: the pusher would otherwise retry for
		// seconds, and the successor resumes from the stored offsets anyway.
		if h.dead.Load() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !ownerOnly(w, r) {
			return
		}
		idx, _ := strconv.Atoi(r.PathValue("idx"))
		var reqs []api.LogAppendRequest
		_ = json.NewDecoder(r.Body).Decode(&reqs)
		// Like the controller: a keyed line whose EndOffset is already covered is
		// a resend and is dropped.
		h.mu.Lock()
		evs := make([]durableEvent, 0, len(reqs))
		for _, l := range reqs {
			if l.StreamKey != "" {
				if l.EndOffset <= h.logOffsets[l.StreamKey] {
					continue
				}
				h.logOffsets[l.StreamKey] = l.EndOffset
			}
			evs = append(evs, durableEvent{Kind: "log", StepIndex: idx, Line: l.Line, StreamKey: l.StreamKey, Agent: r.PathValue("agent")})
		}
		h.mu.Unlock()
		h.fire(evs...)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/steps/{idx}/outputs", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		h.mu.Lock()
		hook := h.onOutputs
		h.mu.Unlock()
		if hook != nil {
			hook()
		}
		h.mu.Lock()
		fail := h.outputsFail > 0
		if fail {
			h.outputsFail--
		}
		h.mu.Unlock()
		if fail {
			http.Error(w, "injected outputs failure", http.StatusInternalServerError)
			return
		}
		idx, _ := strconv.Atoi(r.PathValue("idx"))
		var req api.SetOutputsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.fire(durableEvent{Kind: "outputs", StepIndex: idx, Outputs: req.Outputs, Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/outputs", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		var req api.SetOutputsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.fire(durableEvent{Kind: "run-outputs", Outputs: req.Outputs, Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/finish", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Every request is recorded, accepted or not: a lost agent that wrongly
		// calls FinishRun is rejected with 403 and would otherwise go unseen.
		h.fire(durableEvent{Kind: "finish-attempt", Status: body.Status, Agent: r.PathValue("agent")})
		if !ownerOnly(w, r) {
			return
		}
		h.fire(durableEvent{Kind: "finish", Status: body.Status, Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/children", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		var req api.CreateChildRunRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		h.children = append(h.children, req)
		id, ok := h.childByKey[req.IdempotencyKey]
		if !ok || req.IdempotencyKey == "" {
			id = "child-" + strconv.Itoa(len(h.childByKey)+1)
			h.childByKey[req.IdempotencyKey] = id
		}
		h.mu.Unlock()
		h.fire(durableEvent{Kind: "child", Key: req.IdempotencyKey, Agent: r.PathValue("agent")})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(api.Run{ID: id, JobName: req.JobName, Status: api.RunPending})
	})
	handle("GET /api/v1/runs/{runId}/outputs", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		outs := map[string]string{}
		for k, v := range h.childOutputs {
			outs[k] = v
		}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(api.RunOutputs{RunID: r.PathValue("runId"), Outputs: outs})
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/approvals", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		h.fire(durableEvent{Kind: "approval-create", Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /api/v1/agents/{agent}/runs/{runId}/approvals/{idx}", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		h.mu.Lock()
		status := h.approval
		h.mu.Unlock()
		if status == "" {
			status = "Pending"
		}
		_ = json.NewEncoder(w).Encode(api.RunApproval{RunID: r.PathValue("runId"), Status: status})
		h.fire(durableEvent{Kind: "approval-poll", Agent: r.PathValue("agent")})
	})
	handle("GET /api/v1/runs/{runId}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		run := api.Run{ID: r.PathValue("runId"), Status: h.runStatus, ClaimedBy: h.owner, ClaimEpoch: h.epoch}
		for _, id := range h.childByKey {
			if id == run.ID {
				run = api.Run{ID: id, Status: h.childStatus}
			}
		}
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(run)
	})

	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

// fire records events and applies the active stopAt hook after each one.
func (h *durableHarness) fire(evs ...durableEvent) {
	for _, ev := range evs {
		h.mu.Lock()
		h.events = append(h.events, ev)
		h.mu.Unlock()
		h.stopMu.Lock()
		stop, cancel := h.stopAt, h.cancel
		h.stopMu.Unlock()
		if stop != nil && cancel != nil && stop(ev) {
			h.dead.Store(true)
			cancel()
		}
	}
}

func (h *durableHarness) client() *Client { return NewClient(h.srv.URL, "tok") }

// begin registers the claim: the controller writes seq 0, the claim row.
func (h *durableHarness) begin(c api.ClaimResponse) api.ClaimResponse {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runID = c.RunID
	c.Durable = true
	c.ClaimEpoch = h.epoch
	payload, _ := json.Marshal(c)
	h.entries = []api.JournalEntry{{Seq: 0, Key: claimKey, Kind: "claim", Payload: payload}}
	return c
}

// takeover hands the run to a new agent under a bumped claim epoch.
func (h *durableHarness) takeover() (agentID string, epoch int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agentSeq++
	h.owner = "agent-" + strconv.Itoa(h.agentSeq)
	h.epoch++
	return h.owner, h.epoch
}

// cancelAgent ends the running agent's lifecycle (it keeps ownership), like a
// drain or shutdown.
func (h *durableHarness) cancelAgent() {
	h.stopMu.Lock()
	cancel := h.cancel
	h.stopMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *durableHarness) currentOwner() (string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.owner, h.epoch
}

// runUntil runs the claim under the current owner with a journal built from the
// entries recorded so far, and cancels the agent's lifecycle context at the
// first event stopAt accepts (nil: run to the end). It returns once
// RunClaimDurable returned.
func (h *durableHarness) runUntil(c api.ClaimResponse, b ExecBackend, stopAt func(durableEvent) bool) {
	h.t.Helper()
	agentID, epoch := h.currentOwner()
	lifecycle, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.stopMu.Lock()
	h.stopAt, h.cancel = stopAt, cancel
	h.stopMu.Unlock()
	h.dead.Store(false)
	defer func() {
		h.stopMu.Lock()
		h.stopAt, h.cancel = nil, nil
		h.stopMu.Unlock()
	}()

	h.mu.Lock()
	entries := append([]api.JournalEntry(nil), h.entries...)
	offsets := map[string]int64{}
	for k, v := range h.logOffsets {
		offsets[k] = v
	}
	h.mu.Unlock()

	j := NewJournal(NewClientJournalTransport(h.client(), agentID), c.RunID, epoch, entries, offsets, lifecycle)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunClaimDurable(context.Background(), h.client(), agentID, c, b, j)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		h.t.Fatal("RunClaimDurable did not return")
	}
}

// resume runs the claim again under the current owner (call takeover first).
func (h *durableHarness) resume(c api.ClaimResponse, b ExecBackend) {
	h.t.Helper()
	h.runUntil(c, b, nil)
}

func (h *durableHarness) journalEntries() []api.JournalEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]api.JournalEntry(nil), h.entries...)
}

// entry returns the payload of the journal row with key.
func (h *durableHarness) entry(key string) (json.RawMessage, bool) {
	for _, e := range h.journalEntries() {
		if e.Key == key {
			return e.Payload, true
		}
	}
	return nil, false
}

func (h *durableHarness) eventsOf(kind string) []durableEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []durableEvent
	for _, e := range h.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// stepStatuses returns the accepted status reports for one step index, in order.
func (h *durableHarness) stepStatuses(stepIndex int) []string {
	var out []string
	for _, e := range h.eventsOf("step") {
		if e.StepIndex == stepIndex {
			out = append(out, e.Status)
		}
	}
	return out
}

// finishStatuses returns the accepted FinishRun statuses.
func (h *durableHarness) finishStatuses() []string {
	var out []string
	for _, e := range h.eventsOf("finish") {
		out = append(out, e.Status)
	}
	return out
}

// finishAttempts returns the status of every FinishRun request the controller
// saw, including ones it rejected as coming from a non-owner.
func (h *durableHarness) finishAttempts() []string {
	var out []string
	for _, e := range h.eventsOf("finish-attempt") {
		out = append(out, e.Agent+":"+e.Status)
	}
	return out
}

// stepOutputs returns the accepted SetStepOutputs bodies for one step index.
func (h *durableHarness) stepOutputs(stepIndex int) []map[string]string {
	var out []map[string]string
	for _, e := range h.eventsOf("outputs") {
		if e.StepIndex == stepIndex {
			out = append(out, e.Outputs)
		}
	}
	return out
}

// logLines returns the accepted log lines of one step index, in storage order.
func (h *durableHarness) logLines(stepIndex int) []durableEvent {
	var out []durableEvent
	for _, e := range h.eventsOf("log") {
		if e.StepIndex == stepIndex {
			out = append(out, e)
		}
	}
	return out
}

// systemLines returns the run's own log lines (step index -1).
func (h *durableHarness) systemLines() []string {
	var out []string
	for _, e := range h.eventsOf("log") {
		if e.StepIndex == -1 {
			out = append(out, e.Line)
		}
	}
	return out
}

// childRequests returns the child-run create requests seen, in order.
func (h *durableHarness) childRequests() []api.CreateChildRunRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]api.CreateChildRunRequest(nil), h.children...)
}

// decideApproval sets the decision GET approvals reports.
func (h *durableHarness) decideApproval(status string) {
	h.mu.Lock()
	h.approval = status
	h.mu.Unlock()
}

// journalRequests counts requests that reached a journal endpoint.
func (h *durableHarness) journalRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for p, c := range h.requests {
		if strings.HasSuffix(p, "/journal") {
			n += c
		}
	}
	return n
}

// onJournalKey is a stopAt predicate matching one journal key.
func onJournalKey(key string) func(durableEvent) bool {
	return func(e durableEvent) bool { return e.Kind == "journal" && e.Key == key }
}

// ---------------------------------------------------------------------------
// Backend
// ---------------------------------------------------------------------------

// durableScript scripts one step of a fakeDurableBackend.
type durableScript struct {
	Exit   int
	Stdout string
	// Lines, when positive, makes the step print lines "l001\n", "l002\n", ...
	// (5 bytes each) one write at a time instead of Stdout.
	Lines int
	// HangAfter, when positive, blocks the step after it printed that many lines
	// until its context ends (the agent "dies" while the step is mid-stream).
	HangAfter int
	// ErrAfter, when set, makes the step return it as an exec error once all
	// output is written.
	ErrAfter error
}

// durableExecs models the executions that live in the pod and so survive an
// agent: shared by every fakeDurableBackend of one test.
type durableExecs struct {
	mu      sync.Mutex
	starts  map[string]int // real starts: first non-attach call per exec key, or every call of a "name/matrixKey" label
	resumes map[string]int // non-attach calls for an exec key that was already started
	attachs map[string]int // AttachOnly calls
	calls   []execCall     // every call that carried a StepExec, in order, with the raw (nonce-carrying) key

	// Sidecar effects, shared like the pod state.
	cacheRestores []string // keys CacheRestore was called with
	cacheSaves    []string // keys CacheSave was called with
	uploads       int      // UploadArtifact calls (including cut-off ones)
	uploadsDone   int      // UploadArtifact calls that returned nil
}

// execCall is one backend call that carried a StepExec.
type execCall struct {
	Key            string
	Resume, Attach bool
}

// sameExec reports whether exec key k belongs to base (an ExecKey): k is base
// itself (an intent from before nonces) or base followed by "-<nonce>".
func sameExec(k, base string) bool { return k == base || strings.HasPrefix(k, base+"-") }

// sumExec adds up the ledger counts of every key belonging to base.
func sumExec(m map[string]int, base string) int {
	n := 0
	for k, v := range m {
		if sameExec(k, base) {
			n += v
		}
	}
	return n
}

// callsOf returns the recorded calls whose exec key belongs to base (an ExecKey).
func (e *durableExecs) callsOf(base string) []execCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []execCall
	for _, c := range e.calls {
		if sameExec(c.Key, base) {
			out = append(out, c)
		}
	}
	return out
}

// fakeDurableBackend is a scripted ExecBackend that honours StepExec: an
// execution is started at most once per exec key (across backends sharing the
// same pod state), a step handed AttachOnly is not started again and prints
// its whole output, and stdout is written from the accepted offset. Steps run
// without a StepExec are counted by name and matrix key. Without shipTo the
// step log writers discard; with it they are LogPushers that track offsets.
type fakeDurableBackend struct {
	probeBackend

	execs *durableExecs

	mu        sync.Mutex
	scripts   map[string]durableScript // by step name
	onRun     func(ctx context.Context, step api.ClaimStep)
	// onHook, when set, runs at the start of every post: hook.
	onHook func(ctx context.Context, script string)
	ran       []string // "name" or "name/matrixKey", in start order
	runText   map[string]string
	runEnv    map[string][]string // env of the last start of each step, by step name
	deadlines map[string]time.Time
	hookRan   []string // post: hook scripts, in start order
	closed    int
	// attachErr is returned by an AttachOnly call (for example ErrStepDirMissing).
	attachErr error
	// onUpload, when set, replaces UploadArtifact's body (it may block until
	// ctx ends to model a cut-off upload).
	onUpload func(ctx context.Context) error

	shipClient  *Client
	shipAgent   string
	shipRunID   string
	shipEnabled bool
}

func newFakeDurableBackend() *fakeDurableBackend {
	return &fakeDurableBackend{
		execs:   &durableExecs{starts: map[string]int{}, resumes: map[string]int{}, attachs: map[string]int{}},
		scripts: map[string]durableScript{}, runText: map[string]string{}, runEnv: map[string][]string{},
		deadlines: map[string]time.Time{},
	}
}

// nextAgent returns a backend for the agent that takes over: same pod state,
// fresh per-agent bookkeeping, same scripts unless the test changes them.
func (b *fakeDurableBackend) nextAgent() *fakeDurableBackend {
	n := newFakeDurableBackend()
	n.execs = b.execs
	b.mu.Lock()
	for k, v := range b.scripts {
		n.scripts[k] = v
	}
	b.mu.Unlock()
	return n
}

// shipLogsTo makes the step log writers ship to the harness's controller as the
// current owner (call after takeover for the new agent's backend).
func (b *fakeDurableBackend) shipLogsTo(h *durableHarness) *fakeDurableBackend {
	owner, _ := h.currentOwner()
	b.shipClient, b.shipAgent, b.shipEnabled = h.client(), owner, true
	h.mu.Lock()
	b.shipRunID = h.runID
	h.mu.Unlock()
	return b
}

func (b *fakeDurableBackend) StepLogWriters(ctx context.Context, stepIndex int) (io.Writer, io.Writer, func(context.Context)) {
	if !b.shipEnabled {
		return io.Discard, io.Discard, func(context.Context) {}
	}
	out := NewLogPusher(b.shipClient, b.shipAgent, b.shipRunID, stepIndex, "stdout")
	errp := NewLogPusher(b.shipClient, b.shipAgent, b.shipRunID, stepIndex, "stderr")
	out.flushBytes, errp.flushBytes = 1, 1
	if se, ok := StepExecFrom(ctx); ok {
		out.TrackOffsets(se.StreamKey("stdout"), se.Offsets.Stdout)
		errp.TrackOffsets(se.StreamKey("stderr"), se.Offsets.Stderr)
	}
	return out, errp, func(c context.Context) { out.Flush(c); errp.Flush(c) }
}

func (b *fakeDurableBackend) RunDefault(ctx context.Context, step api.ClaimStep, script string, env []string, stdout, _ io.Writer) (int, error) {
	label := step.Name
	if step.MatrixKey != "" {
		label += "/" + step.MatrixKey
	}
	startKey := label
	var offset int64
	attach := false
	if se, ok := StepExecFrom(ctx); ok {
		startKey, offset, attach = se.Key, se.Offsets.Stdout, se.AttachOnly
		b.execs.mu.Lock()
		b.execs.calls = append(b.execs.calls, execCall{Key: se.Key, Resume: se.Resume, Attach: se.AttachOnly})
		b.execs.mu.Unlock()
	}
	if attach {
		offset = 0 // an attach reads the whole output file
	}
	b.mu.Lock()
	b.ran = append(b.ran, label)
	b.runText[step.Name] = script
	b.runEnv[step.Name] = append([]string(nil), env...)
	if dl, ok := ctx.Deadline(); ok {
		b.deadlines[step.Name] = dl
	}
	sc := b.scripts[step.Name]
	onRun := b.onRun
	attachErr := b.attachErr
	b.mu.Unlock()
	if attach && attachErr != nil {
		return 0, attachErr
	}
	b.execs.mu.Lock()
	if attach && isExecKey(startKey) && b.execs.starts[startKey] == 0 {
		// Attaching to a directory that was never created.
		b.execs.mu.Unlock()
		return 0, ErrStepDirMissing
	}
	switch {
	case attach:
		b.execs.attachs[startKey]++
	case b.execs.starts[startKey] == 0 || !isExecKey(startKey):
		b.execs.starts[startKey]++
	default:
		b.execs.resumes[startKey]++
	}
	b.execs.mu.Unlock()

	if onRun != nil {
		onRun(ctx, step)
	}
	if attach && ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if sc.Lines > 0 {
		for i := 1; i <= sc.Lines; i++ {
			if int64(i*5) <= offset {
				continue
			}
			if ctx.Err() != nil {
				return -1, ctx.Err()
			}
			_, _ = io.WriteString(stdout, fmt.Sprintf("l%03d\n", i))
			if sc.HangAfter > 0 && i == sc.HangAfter && !attach {
				<-ctx.Done()
				return -1, ctx.Err()
			}
		}
	} else if int64(len(sc.Stdout)) > offset {
		_, _ = io.WriteString(stdout, sc.Stdout[offset:])
	}
	if sc.ErrAfter != nil {
		return -1, sc.ErrAfter
	}
	return sc.Exit, nil
}

// RunPostHook honours StepExec like RunDefault: a hook is started at most once
// per exec key (a second non-attach call is a resume), and its output
// "hook:<script>" is written from the accepted stdout offset.
func (b *fakeDurableBackend) RunPostHook(ctx context.Context, _ ScopeHandle, _, script string, _ []string, _ []string, stdout, _ io.Writer) error {
	startKey := "hook/" + script
	var offset int64
	attach := false
	if se, ok := StepExecFrom(ctx); ok {
		startKey, offset, attach = se.Key, se.Offsets.Stdout, se.AttachOnly
		b.execs.mu.Lock()
		b.execs.calls = append(b.execs.calls, execCall{Key: se.Key, Resume: se.Resume, Attach: se.AttachOnly})
		b.execs.mu.Unlock()
	}
	if attach {
		offset = 0
	}
	b.mu.Lock()
	b.hookRan = append(b.hookRan, script)
	onHook := b.onHook
	b.mu.Unlock()
	b.execs.mu.Lock()
	switch {
	case attach:
		b.execs.attachs[startKey]++
	case b.execs.starts[startKey] == 0 || !isExecKey(startKey):
		b.execs.starts[startKey]++
	default:
		b.execs.resumes[startKey]++
	}
	b.execs.mu.Unlock()
	if onHook != nil {
		onHook(ctx, script)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if text := "hook:" + script + "\n"; int64(len(text)) > offset {
		_, _ = io.WriteString(stdout, text[offset:])
	}
	return nil
}

// hookScripts returns the post: hook scripts this agent started, in order.
func (b *fakeDurableBackend) hookScripts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.hookRan...)
}

// envOf is the env the step was last started with.
func (b *fakeDurableBackend) envOf(step string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.runEnv[step]...)
}

// isExecKey reports whether a start key is a real exec key (32 hex characters)
// rather than a "name/matrixKey" label.
func isExecKey(k string) bool {
	if len(k) == 65 && k[32] == '-' {
		k = k[:32] + k[33:]
	}
	if len(k) != 32 && len(k) != 64 {
		return false
	}
	for _, r := range k {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func (b *fakeDurableBackend) CacheRestore(_ context.Context, _ ScopeHandle, key string, _ []string, _ string) (bool, error) {
	b.execs.mu.Lock()
	b.execs.cacheRestores = append(b.execs.cacheRestores, key)
	b.execs.mu.Unlock()
	return true, nil
}

func (b *fakeDurableBackend) CacheSave(_ context.Context, _ ScopeHandle, key, _ string, _ int) error {
	b.execs.mu.Lock()
	b.execs.cacheSaves = append(b.execs.cacheSaves, key)
	b.execs.mu.Unlock()
	return nil
}

func (b *fakeDurableBackend) UploadArtifact(ctx context.Context, _ ScopeHandle, _, _, _ string) error {
	b.execs.mu.Lock()
	b.execs.uploads++
	b.execs.mu.Unlock()
	b.mu.Lock()
	hook := b.onUpload
	b.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	b.execs.mu.Lock()
	b.execs.uploadsDone++
	b.execs.mu.Unlock()
	return nil
}

// cacheRestoreKeys, cacheSaveKeys and uploadCounts describe the sidecar
// effects across every agent sharing the pod state.
func (b *fakeDurableBackend) cacheRestoreKeys() []string {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return append([]string(nil), b.execs.cacheRestores...)
}

func (b *fakeDurableBackend) cacheSaveKeys() []string {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return append([]string(nil), b.execs.cacheSaves...)
}

func (b *fakeDurableBackend) uploadCounts() (calls, done int) {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return b.execs.uploads, b.execs.uploadsDone
}

func (b *fakeDurableBackend) CloseScopes(context.Context) {
	b.mu.Lock()
	b.closed++
	b.mu.Unlock()
}

func (b *fakeDurableBackend) ranSteps() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.ran...)
}

// startsOf is how many times the execution (or name label) was really started
// across every agent sharing the pod state.
func (b *fakeDurableBackend) startsOf(key string) int {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return sumExec(b.execs.starts, key)
}

// resumesOf is how many times a non-attach call found the execution already
// started (a resumed attempt; the real backend would attach to it).
func (b *fakeDurableBackend) resumesOf(key string) int {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return sumExec(b.execs.resumes, key)
}

// attachesOf is how many AttachOnly calls the execution received.
func (b *fakeDurableBackend) attachesOf(key string) int {
	b.execs.mu.Lock()
	defer b.execs.mu.Unlock()
	return sumExec(b.execs.attachs, key)
}

// scriptOf is the script text the step was last run with.
func (b *fakeDurableBackend) scriptOf(step string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runText[step]
}

func (b *fakeDurableBackend) deadlineOf(step string) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.deadlines[step]
	return d, ok
}

func (b *fakeDurableBackend) closeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}
