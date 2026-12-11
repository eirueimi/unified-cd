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
	// Kind is "journal", "step", "log" or "finish".
	Kind string
	// Key and EntryKind describe a journal row (Key includes any "#r" suffix).
	Key       string
	EntryKind string
	// Status is the step status for "step" and the run status for "finish".
	Status    string
	StepIndex int
	// Line is the text of a "log" event.
	Line  string
	Agent string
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

	// stopAt, when set for the current run, is called for every event after it
	// was applied; returning true cancels the agent's lifecycle context.
	stopMu sync.Mutex
	stopAt func(durableEvent) bool
	cancel context.CancelFunc
}

func newDurableHarness(t *testing.T) *durableHarness {
	t.Helper()
	h := &durableHarness{
		t: t, owner: "agent-1", agentSeq: 1, runStatus: api.RunRunning,
		requests: map[string]int{}, logOffsets: map[string]int64{},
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
		resp := api.JournalResponse{ClaimEpoch: h.epoch, Entries: append([]api.JournalEntry(nil), h.entries...), LogOffsets: h.logOffsets}
		h.mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	})
	handle("POST /api/v1/agents/{agent}/steps", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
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
		_ = json.NewEncoder(w).Encode(api.AgentFetchSecretsResponse{Secrets: map[string]string{}})
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/steps/{idx}/logs/bulk", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		idx, _ := strconv.Atoi(r.PathValue("idx"))
		var reqs []api.LogAppendRequest
		_ = json.NewDecoder(r.Body).Decode(&reqs)
		evs := make([]durableEvent, 0, len(reqs))
		for _, l := range reqs {
			evs = append(evs, durableEvent{Kind: "log", StepIndex: idx, Line: l.Line, Agent: r.PathValue("agent")})
		}
		h.fire(evs...)
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/steps/{idx}/outputs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/outputs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handle("POST /api/v1/agents/{agent}/runs/{runId}/finish", func(w http.ResponseWriter, r *http.Request) {
		if !ownerOnly(w, r) {
			return
		}
		var body struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.fire(durableEvent{Kind: "finish", Status: body.Status, Agent: r.PathValue("agent")})
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /api/v1/runs/{runId}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		run := api.Run{ID: r.PathValue("runId"), Status: h.runStatus, ClaimedBy: h.owner, ClaimEpoch: h.epoch}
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
}

// fakeDurableBackend is a scripted ExecBackend that honours StepExec: an
// execution is started at most once per exec key, a step handed AttachOnly is
// not started again, and stdout is written from the accepted offset. Steps run
// without a StepExec are counted by name and matrix key.
type fakeDurableBackend struct {
	probeBackend

	mu        sync.Mutex
	scripts   map[string]durableScript // by step name
	onRun     func(ctx context.Context, step api.ClaimStep)
	starts    map[string]int // by exec key, or "name/matrixKey" without a StepExec
	ran       []string       // "name" or "name/matrixKey", in start order
	deadlines map[string]time.Time
	closed    int
}

func newFakeDurableBackend() *fakeDurableBackend {
	return &fakeDurableBackend{
		scripts: map[string]durableScript{}, starts: map[string]int{}, deadlines: map[string]time.Time{},
	}
}

func (b *fakeDurableBackend) RunDefault(ctx context.Context, step api.ClaimStep, _ string, _ []string, stdout, _ io.Writer) (int, error) {
	label := step.Name
	if step.MatrixKey != "" {
		label += "/" + step.MatrixKey
	}
	startKey := label
	var offset int64
	attach := false
	if se, ok := StepExecFrom(ctx); ok {
		startKey, offset, attach = se.Key, se.Offsets.Stdout, se.AttachOnly
	}
	b.mu.Lock()
	if !attach {
		b.starts[startKey]++
	}
	b.ran = append(b.ran, label)
	if dl, ok := ctx.Deadline(); ok {
		b.deadlines[step.Name] = dl
	}
	script := b.scripts[step.Name]
	onRun := b.onRun
	b.mu.Unlock()

	if onRun != nil {
		onRun(ctx, step)
	}
	if int64(len(script.Stdout)) > offset {
		_, _ = io.WriteString(stdout, script.Stdout[offset:])
	}
	return script.Exit, nil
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

func (b *fakeDurableBackend) startsOf(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.starts[key]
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
