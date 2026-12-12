package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setFakeClock replaces the orchestrator's clock for one test.
func setFakeClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	cur := at
	prev := now
	now = func() time.Time { return cur }
	t.Cleanup(func() { now = prev })
	return &cur
}

func simpleDurableClaim(runID string, steps ...api.ClaimStep) api.ClaimResponse {
	c := api.ClaimResponse{RunID: runID, JobName: "durable-job"}
	for i := range steps {
		s := steps[i]
		s.Index = i
		s.StageIndex = i
		c.Stages = append(c.Stages, api.ClaimStage{Step: &s})
	}
	return c
}

// A host agent (nil journal) must not touch any journal endpoint or record
// anything: the claim row is the only journal row the controller has.
func TestDurable_NilJournalMakesNoJournalCalls(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-nil",
		api.ClaimStep{Name: "a", Run: "echo a"},
		api.ClaimStep{Name: "gated", If: "false", Run: "echo b"},
		api.ClaimStep{Name: "m", Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Literal: []string{"x", "y"}}},
		}}, Run: "echo m"},
	))
	c.TimeoutMinutes = 5
	b := newFakeDurableBackend()

	RunClaimDurable(context.Background(), h.client(), "agent-1", c, b, nil)

	assert.Equal(t, 0, h.journalRequests(), "a nil journal must not reach any journal endpoint")
	assert.Len(t, h.journalEntries(), 1, "only the controller's claim row exists")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
	assert.ElementsMatch(t, []string{"a", "m/x", "m/y"}, b.ranSteps())
	assert.Equal(t, []string{"Skipped"}, h.stepStatuses(1))
	dl, ok := b.deadlineOf("a")
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(5*time.Minute), dl, time.Minute, "the job timeout still applies")
}

func TestDurable_RunStartRecordedWithoutTimeoutHasNullDeadline(t *testing.T) {
	h := newDurableHarness(t)
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 123456789, time.UTC)
	setFakeClock(t, t0)
	c := h.begin(simpleDurableClaim("run-nodl", api.ClaimStep{Name: "a", Run: "echo a"}))

	h.runUntil(c, newFakeDurableBackend(), nil)

	raw, ok := h.entry("run/start")
	require.True(t, ok)
	assert.JSONEq(t, `{"startedAt":"2026-12-11T10:00:00.123456789Z","jobDeadline":null}`, string(raw))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

func TestDurable_RunStartReplayedKeepsJobDeadline(t *testing.T) {
	h := newDurableHarness(t)
	t0 := time.Now().UTC().Add(-5 * time.Second)
	clock := setFakeClock(t, t0)
	c := h.begin(simpleDurableClaim("run-dl", api.ClaimStep{Name: "a", Run: "echo a"}))
	c.TimeoutMinutes = 1

	// The first agent records run/start and dies before running anything.
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("run/start"))
	require.Empty(t, first.ranSteps())
	raw, ok := h.entry("run/start")
	require.True(t, ok)
	var rec struct {
		StartedAt   time.Time  `json:"startedAt"`
		JobDeadline *time.Time `json:"jobDeadline"`
	}
	require.NoError(t, json.Unmarshal(raw, &rec))
	require.NotNil(t, rec.JobDeadline)
	assert.True(t, rec.StartedAt.Equal(t0))
	assert.True(t, rec.JobDeadline.Equal(t0.Add(time.Minute)))

	// 30 seconds later another agent resumes: the deadline is the recorded one,
	// not 30 seconds further out.
	*clock = t0.Add(30 * time.Second)
	h.takeover()
	second := newFakeDurableBackend()
	h.resume(c, second)

	dl, ok := second.deadlineOf("a")
	require.True(t, ok, "the step must run under the job deadline")
	assert.True(t, dl.Equal(t0.Add(time.Minute)), "deadline %v, want %v", dl, t0.Add(time.Minute))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

func TestDurable_MatrixReplayUsesRecordedVariants(t *testing.T) {
	stages := []api.ClaimStage{{Step: &api.ClaimStep{
		Index: 0, StageIndex: 0, Name: "deploy",
		Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Expr: "{{ .Steps.gen.Outputs.list }}"}},
		}},
	}}}
	dataWith := func(list string) func() dsl.TemplateData {
		return func() dsl.TemplateData {
			return dsl.TemplateData{Steps: map[string]dsl.StepData{
				"gen": {Outputs: map[string]any{"list": list}},
			}}
		}
	}
	collect := func(j *Journal, getData func() dsl.TemplateData) []string {
		t.Helper()
		var keys []string
		err := runPipelineJ(context.Background(), j, PhaseMain, stages, getData, 0, nil, Sequential,
			func(_ context.Context, s api.ClaimStep) error {
				keys = append(keys, s.MatrixKey+"="+s.MatrixValues["env"])
				assert.Nil(t, s.Matrix)
				return nil
			})
		require.NoError(t, err)
		return keys
	}

	ft := &fakeJournalTransport{}
	j1, _ := newTestJournal(t, ft, nil)
	assert.Equal(t, []string{"a=a", "b=b", "c=c"}, collect(j1, dataWith("a b c")))

	es := ft.snapshot()
	require.Len(t, es, 1)
	assert.Equal(t, "main/s0/matrix", es[0].Key)
	assert.JSONEq(t, `[{"key":"a","values":{"env":"a"}},{"key":"b","values":{"env":"b"}},{"key":"c","values":{"env":"c"}}]`, string(es[0].Payload))

	// The replaying agent sees different data: the recorded variants win and
	// nothing new is appended.
	ft2 := &fakeJournalTransport{}
	j2, _ := newTestJournal(t, ft2, es)
	assert.Equal(t, []string{"a=a", "b=b", "c=c"}, collect(j2, dataWith("x y")))
	assert.Empty(t, ft2.snapshot())
}

func TestDurable_MatrixExpansionErrorIsNotRecorded(t *testing.T) {
	stages := []api.ClaimStage{{Step: &api.ClaimStep{
		Index: 0, Name: "deploy",
		Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Expr: "$missing"}},
		}},
	}}}
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	err := runPipelineJ(context.Background(), j, PhaseMain, stages,
		func() dsl.TemplateData { return dsl.TemplateData{} }, 0, nil, Sequential,
		func(context.Context, api.ClaimStep) error { return nil })
	require.Error(t, err)
	assert.Empty(t, ft.snapshot())
}

func TestDurable_IfNotReevaluatedOnReplay(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-if",
		api.ClaimStep{Name: "gated", If: `vars.EVN == "prod"`, Run: "echo gated"},
		api.ClaimStep{Name: "after", Run: "echo after"},
	))
	c.Vars = map[string]string{"ENV": "prod"}

	// The first agent evaluates the condition (an undefined vars key: a skip
	// plus a diagnostic line), records the outcome and dies.
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/if#r"))
	require.Empty(t, first.ranSteps())
	require.Len(t, h.systemLines(), 1, "the diagnostic is sent once by the first agent")

	h.takeover()
	second := newFakeDurableBackend()
	h.resume(c, second)

	lines := h.systemLines()
	require.Len(t, lines, 1, "the replaying agent must not re-send the diagnostic: %v", lines)
	assert.Contains(t, lines[0], "EVN")
	assert.Equal(t, []string{"Skipped"}, h.stepStatuses(0), "the Skipped report is sent once across both agents")
	assert.Equal(t, []string{"after"}, second.ranSteps(), "the replayed skip still gates the step")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())

	raw, ok := h.entry("main/s0/if#r")
	require.True(t, ok)
	var res struct {
		Value struct {
			Run      bool     `json:"run"`
			Err      string   `json:"err"`
			Warnings []string `json:"warnings"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(raw, &res))
	assert.False(t, res.Value.Run)
	assert.Empty(t, res.Value.Err)
	require.Len(t, res.Value.Warnings, 1)
}

func TestDurable_IfEvalErrorReplayedFailsStepWithoutResending(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-iferr",
		api.ClaimStep{Name: "broken", If: `this is not cel (`, Run: "echo no"},
		api.ClaimStep{Name: "after", Run: "echo after"},
	))

	h.runUntil(c, newFakeDurableBackend(), onJournalKey("main/s0/if#r"))
	h.takeover()
	second := newFakeDurableBackend()
	h.resume(c, second)

	assert.Equal(t, []string{"Failed"}, h.stepStatuses(0), "the Failed report is sent once")
	assert.Len(t, h.systemLines(), 1)
	assert.Empty(t, second.ranSteps(), "a failed gate fails the run on replay too: later steps auto-skip")
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
}

func TestDurable_LostStopsWithoutFinishOrTeardown(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-lost",
		api.ClaimStep{Name: "long", Run: "sleep"},
		api.ClaimStep{Name: "never", Run: "echo never"},
	))
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{Name: "cleanup", Index: 2, StageIndex: 2, Run: "echo cleanup"}}}

	b := newFakeDurableBackend()
	b.onRun = func(ctx context.Context, step api.ClaimStep) {
		if step.Name != "long" {
			return
		}
		// Another agent takes the run over while this one is running a step;
		// the poller notices and stops this agent.
		h.takeover()
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
		}
	}

	h.runUntil(c, b, nil)

	assert.Empty(t, h.finishStatuses(), "a lost agent must not finish the run")
	assert.Empty(t, h.finishAttempts(), "a lost agent must not even try to finish the run (a rejected attempt is still a bug)")
	assert.Equal(t, 0, b.closeCount(), "a lost agent must not tear down the claim pod or scopes")
	ran := b.ranSteps()
	assert.Equal(t, []string{"long"}, ran, "no later step and no finally: step may start: %v", ran)
	for _, l := range h.systemLines() {
		assert.False(t, strings.Contains(l, "cleanup"), "no cleanup phase output: %s", l)
	}
}

// ---------------------------------------------------------------------------
// Step attempts, retry, timeouts and outputs (Task 9)
// ---------------------------------------------------------------------------

// recordSleeps replaces retrySleep for one test: it records every requested
// wait and returns at once.
func recordSleeps(t *testing.T) func() []time.Duration {
	t.Helper()
	var mu sync.Mutex
	var got []time.Duration
	prev := retrySleep
	retrySleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		got = append(got, d)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { retrySleep = prev })
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
}

func TestDurable_FinishedStepNotRerun(t *testing.T) {
	claim := func() api.ClaimResponse {
		return simpleDurableClaim("run-fin",
			api.ClaimStep{Name: "one", Run: "echo one"},
			api.ClaimStep{Name: "two", Run: "echo two"})
	}
	reportsOf := func(h *durableHarness) [][]string {
		return [][]string{h.stepStatuses(0), h.stepStatuses(1), h.finishStatuses()}
	}

	ref := newDurableHarness(t)
	rc := ref.begin(claim())
	ref.runUntil(rc, newFakeDurableBackend(), nil)

	h := newDurableHarness(t)
	c := h.begin(claim())
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/a1#r"))
	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	execKey := ExecKey("run-fin", "main/s0/a1")
	assert.Equal(t, 1, second.startsOf(execKey), "the finished step is started exactly once")
	assert.Equal(t, 0, second.resumesOf(execKey), "the finished step must not be called again")
	assert.Equal(t, 0, second.attachesOf(execKey))
	assert.Equal(t, []string{"two"}, second.ranSteps(), "the replaying agent runs only the unfinished step")
	assert.Equal(t, reportsOf(ref), reportsOf(h), "reports must equal a run without loss")
}

func TestDurable_ResumeMidStepNoLossNoDup(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-mid",
		api.ClaimStep{Name: "one", Run: "echo one"},
		api.ClaimStep{Name: "two", Run: "stream"}))

	first := newFakeDurableBackend().shipLogsTo(h)
	first.scripts["two"] = durableScript{Lines: 100, HangAfter: 50}
	// The controller accepts up to line 30, then the agent dies mid-stream.
	h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "log" && e.StepIndex == 1 && e.Line == "l030" })
	require.NotEmpty(t, h.logLines(1))

	h.takeover()
	second := first.nextAgent().shipLogsTo(h)
	second.scripts["two"] = durableScript{Lines: 100, ErrAfter: errors.New("exec stream broke")}
	h.resume(c, second)

	execKey := ExecKey("run-mid", "main/s1/a1")
	assert.Equal(t, 1, second.startsOf(execKey), "step two must be started once across both agents")
	assert.Equal(t, 1, second.resumesOf(execKey), "the second agent resumes the open attempt exactly once")
	assert.Equal(t, 0, second.attachesOf(execKey))

	var stored, diag []string
	for _, e := range h.logLines(1) {
		if e.StreamKey != "" {
			stored = append(stored, e.Line)
			continue
		}
		diag = append(diag, e.Line)
	}
	var want []string
	for i := 1; i <= 100; i++ {
		want = append(want, fmt.Sprintf("l%03d", i))
	}
	assert.Equal(t, want, stored, "stored stdout lines must be exactly 1..100 in order")
	require.Len(t, diag, 1, "the exec-error diagnostic is one untracked line: %v", diag)
	assert.Contains(t, diag[0], "failed to execute")
}

func TestDurable_RetryBackoffResumesAtRecordedWake(t *testing.T) {
	sleeps := recordSleeps(t)
	h := newDurableHarness(t)
	t0 := time.Now().UTC()
	clock := setFakeClock(t, t0)
	c := h.begin(simpleDurableClaim("run-backoff",
		api.ClaimStep{Name: "flaky", Run: "false", Retry: &dsl.RetrySpec{Attempts: 2, Backoff: "10s"}}))

	first := newFakeDurableBackend().shipLogsTo(h)
	first.scripts["flaky"] = durableScript{Exit: 1}
	h.runUntil(c, first, onJournalKey("main/s0/a1/backoff"))
	assert.Empty(t, sleeps(), "the dying agent must not sleep")

	*clock = t0.Add(4 * time.Second)
	h.takeover()
	second := first.nextAgent().shipLogsTo(h)
	h.resume(c, second)

	assert.Equal(t, []time.Duration{6 * time.Second}, sleeps(), "only the remainder of the recorded backoff is waited")
	a1, a2 := ExecKey("run-backoff", "main/s0/a1"), ExecKey("run-backoff", "main/s0/a2")
	assert.Equal(t, 1, second.startsOf(a1))
	assert.Equal(t, 0, second.resumesOf(a1), "the finished first attempt is not called again")
	assert.Equal(t, 1, second.startsOf(a2), "attempt numbering continues at 2")
	assert.Equal(t, 0, second.resumesOf(a2))
	seps := 0
	for _, e := range h.logLines(0) {
		if strings.Contains(e.Line, "retry 2/2") {
			seps++
		}
	}
	assert.Equal(t, 1, seps, "the retry separator is written once")
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
}

func TestDurable_StepTimeoutUsesRecordedDeadline(t *testing.T) {
	h := newDurableHarness(t)
	t0 := time.Now().UTC().Add(-5 * time.Second)
	clock := setFakeClock(t, t0)
	c := h.begin(simpleDurableClaim("run-sto", api.ClaimStep{Name: "a", Run: "echo a", TimeoutMinutes: 1}))

	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/start"))
	require.Empty(t, first.ranSteps())
	raw, ok := h.entry("main/s0/start")
	require.True(t, ok)
	var rec struct {
		StartedAt time.Time  `json:"startedAt"`
		Deadline  *time.Time `json:"deadline"`
	}
	require.NoError(t, json.Unmarshal(raw, &rec))
	assert.True(t, rec.StartedAt.Equal(t0))
	require.NotNil(t, rec.Deadline)
	assert.True(t, rec.Deadline.Equal(t0.Add(time.Minute)))

	*clock = t0.Add(30 * time.Second)
	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	dl, ok := second.deadlineOf("a")
	require.True(t, ok)
	assert.True(t, dl.Equal(t0.Add(time.Minute)), "deadline %v, want the recorded %v", dl, t0.Add(time.Minute))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// Review Focus 2: an agent that stops leaves the attempt open for its successor.
func TestDurable_DrainCancelLeavesAttemptOpen(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-drain",
		api.ClaimStep{Name: "long", Run: "sleep"},
		api.ClaimStep{Name: "never", Run: "echo never"}))
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{Name: "cleanup", Index: 2, StageIndex: 2, Run: "echo cleanup"}}}

	b := newFakeDurableBackend().shipLogsTo(h)
	b.onRun = func(ctx context.Context, step api.ClaimStep) {
		if step.Name == "long" {
			<-ctx.Done()
		}
	}
	// The agent's lifecycle ends right after the attempt's intent row.
	h.runUntil(c, b, onJournalKey("main/s0/a1"))

	_, haveIntent := h.entry("main/s0/a1")
	_, haveResult := h.entry("main/s0/a1#r")
	assert.True(t, haveIntent, "the attempt intent is journaled")
	assert.False(t, haveResult, "no result row: the next agent resumes the attempt")
	assert.Equal(t, []string{"Running"}, h.stepStatuses(0), "no Failed or Cancelled report from a stopping agent")
	assert.Empty(t, h.finishAttempts(), "a stopping agent must not finish the run")
	assert.Equal(t, 0, b.closeCount())
	assert.Equal(t, []string{"long"}, b.ranSteps())
	for _, l := range h.logLines(0) {
		assert.NotContains(t, l.Line, "failed to execute", "no failure diagnostic from a stopping agent")
	}
}

func TestDurable_SecretOutputReevaluatedFromStdout(t *testing.T) {
	const secret = "s3cr3t-value-xyz"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-secout",
		api.ClaimStep{Name: "pre", Run: "echo pre"},
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}},
		api.ClaimStep{Name: "use", Run: "use {{ .Steps.x.Outputs.k }}"}))
	c.SecretsNeeded = []string{"TOKEN"}

	first := newFakeDurableBackend()
	first.scripts["x"] = durableScript{Stdout: secret}
	h.runUntil(c, first, onJournalKey("main/s1/outputs#r"))
	assert.Empty(t, h.stepOutputs(1), "a secret-bearing output is never sent")
	raw, ok := h.entry("main/s1/outputs#r")
	require.True(t, ok)
	assert.JSONEq(t, `{"value":{"sent":[]},"error":""}`, string(raw))

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	assert.Contains(t, second.scriptOf("use"), secret, "the output is re-evaluated from stdout for later steps")
	assert.Empty(t, h.stepOutputs(1), "and still never sent")
	k := ExecKey("run-secout", "main/s1/a1")
	assert.Equal(t, 1, second.startsOf(k), "the attach does not start the step again")
	assert.Equal(t, 0, second.resumesOf(k))
	assert.Equal(t, 1, second.attachesOf(k), "stdout is re-read by exactly one attach")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

func TestDurable_OutputFileGoneFailsExplicitly(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-gone",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}},
		api.ClaimStep{Name: "after", Run: "echo after"}))

	first := newFakeDurableBackend()
	first.scripts["x"] = durableScript{Stdout: "hello"}
	h.runUntil(c, first, onJournalKey("main/s0/a1#r"))

	h.takeover()
	second := first.nextAgent()
	second.attachErr = ErrStepDirMissing
	h.resume(c, second)

	st := h.stepStatuses(0)
	require.NotEmpty(t, st)
	assert.Equal(t, "Failed", st[len(st)-1])
	found := false
	for _, l := range h.systemLines() {
		if strings.Contains(l, "outputs cannot be re-evaluated") {
			found = true
		}
	}
	assert.True(t, found, "the run log must say why: %v", h.systemLines())
	assert.Empty(t, second.ranSteps()[1:], "later steps are skipped after the failure")
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
}

// A stopping agent whose attach is interrupted must leave the step alone: no
// "cannot be re-evaluated" line, no Failed report, no finish.
func TestDurable_StoppedDuringOutputAttachLeavesStepOpen(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-attachstop",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}}))

	first := newFakeDurableBackend()
	first.scripts["x"] = durableScript{Stdout: "hello"}
	h.runUntil(c, first, onJournalKey("main/s0/a1#r"))

	h.takeover()
	second := first.nextAgent()
	second.onRun = func(ctx context.Context, _ api.ClaimStep) {
		if se, ok := StepExecFrom(ctx); ok && se.AttachOnly {
			h.cancelAgent() // the agent stops while it re-reads stdout
			<-ctx.Done()
		}
	}
	h.resume(c, second)

	assert.Equal(t, []string{"Running"}, h.stepStatuses(0), "no Failed report from a stopping agent")
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "re-evaluated")
	}
	_, haveReport := h.entry("main/s0/report#r")
	assert.False(t, haveReport)
	assert.Empty(t, h.finishAttempts())
}

// A failed SetStepOutputs must not be recorded as sent: the agent retries, and
// when it stops first the row stays open so the successor sends the outputs.
func TestDurable_FailedOutputSendIsRetriedAndNotRecordedAsSent(t *testing.T) {
	prevInit := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = prevInit })

	h := newDurableHarness(t)
	h.outputsFail = 2
	c := h.begin(simpleDurableClaim("run-outretry",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "v"}}))
	b := newFakeDurableBackend()
	h.runUntil(c, b, nil)

	assert.Equal(t, []map[string]string{{"k": "v"}}, h.stepOutputs(0), "outputs reach the controller after the retries")
	raw, ok := h.entry("main/s0/outputs#r")
	require.True(t, ok)
	assert.JSONEq(t, `{"value":{"sent":["k"]},"error":""}`, string(raw))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

func TestDurable_OutputSendInterruptedByStopStaysOpenAndIsResent(t *testing.T) {
	prevInit := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = prevInit })

	h := newDurableHarness(t)
	h.outputsFail = 1000
	c := h.begin(simpleDurableClaim("run-outstop",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "v"}}))
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/outputs"))
	_, closed := h.entry("main/s0/outputs#r")
	assert.False(t, closed, "a failed send leaves the outputs row open")
	assert.Empty(t, h.stepOutputs(0))

	h.mu.Lock()
	h.outputsFail = 0
	h.mu.Unlock()
	h.takeover()
	h.resume(c, first.nextAgent())

	assert.Equal(t, []map[string]string{{"k": "v"}}, h.stepOutputs(0), "the successor resends the outputs")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// A call: step whose agent died after the child was created but before the
// result row: the successor creates again with the same idempotency key and
// gets the same child, so the step has exactly one child and one output set.
func TestDurable_CallStepCreatesOneChild(t *testing.T) {
	h := newDurableHarness(t)
	h.childOutputs = map[string]string{"artifact": "a-1"}
	c := h.begin(simpleDurableClaim("run-call",
		api.ClaimStep{Name: "call-child", Call: &api.ClaimCallStep{Job: "child-job"}}))

	first := newFakeDurableBackend()
	h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "child" })
	require.Len(t, h.childRequests(), 1)
	_, haveRes := h.entry("main/s0/call#r")
	require.False(t, haveRes, "the agent died before the call result row")

	h.takeover()
	h.resume(c, first.nextAgent())

	reqs := h.childRequests()
	require.Len(t, reqs, 2, "the successor creates again")
	assert.Equal(t, "main/s0/call", reqs[0].IdempotencyKey)
	assert.Equal(t, reqs[0].IdempotencyKey, reqs[1].IdempotencyKey)
	assert.Len(t, h.childByKey, 1, "one key creates one child")

	var rec struct {
		ChildRunID string `json:"childRunId"`
		Status     string `json:"status"`
	}
	raw, ok := h.entry("main/s0/call#r")
	require.True(t, ok)
	var rr struct {
		Value json.RawMessage `json:"value"`
	}
	require.NoError(t, json.Unmarshal(raw, &rr))
	require.NoError(t, json.Unmarshal(rr.Value, &rec))
	assert.Equal(t, "child-1", rec.ChildRunID)
	assert.Equal(t, "Succeeded", rec.Status)

	assert.Equal(t, []map[string]string{{"artifact": "a-1"}}, h.stepOutputs(0), "the child's output is sent once")
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Succeeded"))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// countOf counts the occurrences of v in s.
func countOf(s []string, v string) int {
	n := 0
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

// The approval deadline is recorded once: the successor keeps waiting against
// the recorded deadline and the controller's decision ends the wait.
func TestDurable_ApprovalWaitResumesWithRecordedDeadline(t *testing.T) {
	clock := setFakeClock(t, time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC))
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-appr",
		api.ClaimStep{Name: "gate", Approval: &api.ClaimApproval{Message: "ship?", TimeoutMinutes: 60}}))
	ApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { ApprovalPollInterval = 3 * time.Second })

	first := newFakeDurableBackend()
	h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "approval-poll" })
	before, ok := h.entry("main/s0/approval")
	require.True(t, ok, "the approval intent is journaled")
	var in struct {
		Deadline time.Time `json:"deadline"`
	}
	require.NoError(t, json.Unmarshal(before, &in))
	var ir struct {
		Intent json.RawMessage `json:"intent"`
	}
	require.NoError(t, json.Unmarshal(before, &ir))
	require.NoError(t, json.Unmarshal(ir.Intent, &in))
	assert.True(t, in.Deadline.Equal(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)), "deadline = start + timeout, got %v", in.Deadline)
	assert.Empty(t, h.finishStatuses(), "the agent stopped while waiting")

	h.takeover()
	*clock = clock.Add(30 * time.Minute) // later, but before the recorded deadline
	h.decideApproval("Approved")
	h.resume(c, first.nextAgent())

	after, _ := h.entry("main/s0/approval")
	assert.JSONEq(t, string(before), string(after), "the recorded deadline is unchanged")
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Succeeded"))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// A successor that finds the recorded deadline passed does not wait afresh.
func TestDurable_ApprovalRecordedDeadlinePassedFailsStep(t *testing.T) {
	clock := setFakeClock(t, time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC))
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-appr-late",
		api.ClaimStep{Name: "gate", Approval: &api.ClaimApproval{TimeoutMinutes: 10}}))
	ApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { ApprovalPollInterval = 3 * time.Second })

	first := newFakeDurableBackend()
	h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "approval-poll" })

	h.takeover()
	*clock = clock.Add(2 * time.Hour)
	h.resume(c, first.nextAgent())

	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Failed"))
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
}

// The cache restore result is journaled; a successor does not restore again
// but registers the same save, which runs once in the first drain.
func TestDurable_CacheRestoreReplayReregistersSave(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-cache",
		api.ClaimStep{Name: "deps", Cache: &dsl.CacheStep{Key: "deps-v1", Path: "node_modules", TTLDays: 7}}))

	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/cache-restore#r"))
	assert.Equal(t, []string{"deps-v1"}, first.cacheRestoreKeys())
	assert.Empty(t, first.cacheSaveKeys(), "a stopping agent runs no drain")
	assert.Empty(t, h.finishStatuses())

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	assert.Equal(t, []string{"deps-v1"}, second.cacheRestoreKeys(), "the restore is not repeated")
	assert.Equal(t, []string{"deps-v1"}, second.cacheSaveKeys(), "exactly one save with the recorded key")
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Succeeded"))
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Running"), "a replayed start does not re-send Running")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// An upload cut off by the agent's death left only its intent: the successor
// uploads again (the controller overwrites by name) and the step succeeds once.
func TestDurable_UploadCutOffIsRerun(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-up",
		api.ClaimStep{Name: "up", UploadArtifact: &api.UploadArtifactStep{Name: "out", Path: "out.bin"}}))

	first := newFakeDurableBackend()
	first.onUpload = func(ctx context.Context) error {
		h.cancelAgent()
		<-ctx.Done()
		return ctx.Err()
	}
	h.runUntil(c, first, nil)
	calls, done := first.uploadCounts()
	assert.Equal(t, 1, calls)
	assert.Equal(t, 0, done)
	_, haveIntent := h.entry("main/s0/upload")
	_, haveRes := h.entry("main/s0/upload#r")
	assert.True(t, haveIntent)
	assert.False(t, haveRes)
	assert.Equal(t, []string{"Running"}, h.stepStatuses(0), "a stopping agent reports no failure")
	assert.Empty(t, h.finishAttempts())

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	calls, done = second.uploadCounts()
	assert.Equal(t, 2, calls, "the cut-off upload is run once more")
	assert.Equal(t, 1, done)
	assert.Equal(t, []string{"Running", "Succeeded"}, h.stepStatuses(0))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// A call: step whose result row was written before the agent died: the
// successor creates no child and does not send Running again, reads the child's
// outputs from the controller and sends them once.
func TestDurable_CallStepReplayReadsOutputsAgain(t *testing.T) {
	h := newDurableHarness(t)
	h.childOutputs = map[string]string{"k": "v"}
	c := h.begin(simpleDurableClaim("run-call-replay",
		api.ClaimStep{Name: "call-child", Call: &api.ClaimCallStep{Job: "child-job"}}))

	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/call#r"))
	require.Len(t, h.childRequests(), 1)
	require.Empty(t, h.stepOutputs(0), "the agent died before sending outputs")
	runningBefore := countOf(h.stepStatuses(0), "Running")

	h.takeover()
	h.resume(c, first.nextAgent())

	assert.Len(t, h.childRequests(), 1, "a replayed call creates no child")
	assert.Equal(t, []map[string]string{{"k": "v"}}, h.stepOutputs(0))
	assert.Equal(t, runningBefore, countOf(h.stepStatuses(0), "Running"), "a replayed start does not re-send Running")
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Succeeded"))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// ---------------------------------------------------------------------------
// Hooks, finally: and the close phase
// ---------------------------------------------------------------------------

// waitEntry blocks until the controller holds a journal row with key (or ctx
// ends). It orders parallel steps without sleeping for a fixed time.
func waitEntry(ctx context.Context, h *durableHarness, key string) {
	for {
		if _, ok := h.entry(key); ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// Post hooks run in reverse registration order, and the order survives a
// takeover: registration sequence numbers are journaled, so the successor
// resumes the hook the first agent had started (it is not started again) and
// then runs the rest last-registered-first.
func TestDurable_PostHookLIFOAfterReplay(t *testing.T) {
	h := newDurableHarness(t)
	post := func(n string) *api.PostStep { return &api.PostStep{Run: "post-" + n} }
	c := api.ClaimResponse{RunID: "run-lifo", JobName: "durable-job"}
	c.Stages = []api.ClaimStage{{Parallel: []api.ClaimStep{
		{Index: 0, StageIndex: 0, Name: "A", Run: "a", Post: post("A")},
		{Index: 1, StageIndex: 0, Name: "B", Run: "b", Post: post("B")},
		{Index: 2, StageIndex: 0, Name: "C", Run: "c", Post: post("C")},
	}}}
	c = h.begin(c)

	first := newFakeDurableBackend().shipLogsTo(h)
	// B registers first, then A, then C.
	first.onRun = func(ctx context.Context, step api.ClaimStep) {
		switch step.Name {
		case "A":
			waitEntry(ctx, h, "main/s1/post-reg")
		case "C":
			waitEntry(ctx, h, "main/s0/post-reg")
		}
	}
	// The agent dies right after drain 1 started hook C (registered third).
	h.runUntil(c, first, onJournalKey("drain1/hook/3"))

	for key, seq := range map[string]string{"main/s1/post-reg": "1", "main/s0/post-reg": "2", "main/s2/post-reg": "3"} {
		raw, ok := h.entry(key)
		require.True(t, ok, key)
		assert.JSONEq(t, `{"seq":`+seq+`}`, string(raw), key)
	}
	assert.Equal(t, []string{"post-C"}, first.hookScripts(), "a stopping agent starts no further hook")
	assert.Empty(t, h.finishAttempts())

	h.takeover()
	second := first.nextAgent().shipLogsTo(h)
	h.resume(c, second)

	assert.Equal(t, []string{"post-C", "post-A", "post-B"}, second.hookScripts(), "last registered first, across the takeover")
	ck := ExecKey("run-lifo", "drain1/hook/3")
	assert.Equal(t, 1, second.startsOf(ck), "hook C was started once")
	assert.Equal(t, 1, second.resumesOf(ck), "and resumed by the successor")
	assert.Equal(t, 1, second.startsOf(ExecKey("run-lifo", "drain1/hook/2")))
	assert.Equal(t, 1, second.startsOf(ExecKey("run-lifo", "drain1/hook/1")))
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// finally: sees the status, failures and duration frozen when the first agent
// entered it, and keeps the phase deadline, however long the takeover took.
func TestDurable_FinallyReplayKeepsFrozenView(t *testing.T) {
	h := newDurableHarness(t)
	t0 := time.Now().UTC()
	clock := setFakeClock(t, t0)
	c := simpleDurableClaim("run-frozen", api.ClaimStep{Name: "build", Run: "build"})
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{Name: "cleanup", Index: 1, StageIndex: 1, Run: "cleanup"}}}
	c = h.begin(c)

	first := newFakeDurableBackend()
	first.scripts["build"] = durableScript{Exit: 1}
	h.runUntil(c, first, onJournalKey("finally/s1/a1"))

	raw, ok := h.entry("finally/enter")
	require.True(t, ok, "entering finally is journaled")
	var rec map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &rec))
	for _, k := range []string{"failed", "cancelled", "durationNanos", "failures", "deadline"} {
		assert.Contains(t, rec, k)
	}
	firstEnv := first.envOf("cleanup")
	firstDL, ok := first.deadlineOf("cleanup")
	require.True(t, ok)

	*clock = t0.Add(90 * time.Second)
	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	pick := func(env []string, name string) string {
		for _, e := range env {
			if strings.HasPrefix(e, name+"=") {
				return e
			}
		}
		return ""
	}
	for _, name := range []string{"UNIFIED_RUN_STATUS", "UNIFIED_RUN_FAILURES_JSON", "UNIFIED_RUN_DURATION_SECONDS"} {
		want := pick(firstEnv, name)
		require.NotEmpty(t, want, name)
		assert.Equal(t, want, pick(second.envOf("cleanup"), name), name)
	}
	assert.Equal(t, "UNIFIED_RUN_STATUS=Failed", pick(second.envOf("cleanup"), "UNIFIED_RUN_STATUS"))
	assert.Contains(t, pick(second.envOf("cleanup"), "UNIFIED_RUN_FAILURES_JSON"), `"build"`)
	secondDL, ok := second.deadlineOf("cleanup")
	require.True(t, ok)
	assert.True(t, firstDL.Equal(secondDL), "finally keeps its recorded deadline: %v vs %v", firstDL, secondDL)
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
}

// Hooks and cache saves registered by finally: steps run in drain 2, once each,
// even when the agent dies between two of them.
func TestDurable_FinallyHooksDrainOnceEach(t *testing.T) {
	h := newDurableHarness(t)
	c := simpleDurableClaim("run-fin-hooks", api.ClaimStep{Name: "main", Run: "main"})
	c.Finally = []api.ClaimStage{
		{Step: &api.ClaimStep{Name: "f1", Index: 1, StageIndex: 1, Run: "f1", Post: &api.PostStep{Run: "post-f1"}}},
		{Step: &api.ClaimStep{Name: "f2", Index: 2, StageIndex: 2, Run: "f2", Post: &api.PostStep{Run: "post-f2"}}},
		{Step: &api.ClaimStep{Name: "fc", Index: 3, StageIndex: 3, Cache: &dsl.CacheStep{Key: "fc-key", Path: "p"}}},
	}
	c = h.begin(c)

	first := newFakeDurableBackend().shipLogsTo(h)
	// Registration order: post-f1 (1), post-f2 (2), cache save (3). Drain 2 runs
	// the save, then hooks last-first; the agent dies after hook f2 finished.
	h.runUntil(c, first, onJournalKey("drain2/hook/2#r"))
	assert.Equal(t, []string{"post-f2"}, first.hookScripts())
	assert.Equal(t, []string{"fc-key"}, first.cacheSaveKeys())

	h.takeover()
	second := first.nextAgent().shipLogsTo(h)
	h.resume(c, second)

	assert.Equal(t, []string{"post-f1"}, second.hookScripts(), "only the hook that never ran")
	assert.Equal(t, []string{"fc-key"}, second.cacheSaveKeys(), "the cache is saved once in total")
	for _, k := range []string{"drain2/hook/1", "drain2/hook/2"} {
		assert.Equal(t, 1, second.startsOf(ExecKey("run-fin-hooks", k)), k)
		assert.Equal(t, 0, second.resumesOf(ExecKey("run-fin-hooks", k)), k)
	}
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// Promoting job outputs is journaled: an agent that died after it does not
// send the outputs again.
func TestDurable_RunOutputsPromotedOnce(t *testing.T) {
	h := newDurableHarness(t)
	c := simpleDurableClaim("run-outs",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"url": "{{ .Stdout }}"}})
	c.JobOutputs = []string{"url"}
	c = h.begin(c)

	first := newFakeDurableBackend().shipLogsTo(h)
	first.scripts["x"] = durableScript{Stdout: "http://example.test/r"}
	h.runUntil(c, first, onJournalKey("close/run-outputs#r"))
	require.Len(t, h.eventsOf("run-outputs"), 1)
	assert.Empty(t, h.finishAttempts(), "a stopping agent does not finish the run")

	h.takeover()
	h.resume(c, first.nextAgent().shipLogsTo(h))

	runOuts := h.eventsOf("run-outputs")
	require.Len(t, runOuts, 1, "the outputs are promoted once in total")
	assert.Equal(t, map[string]string{"url": "http://example.test/r"}, runOuts[0].Outputs)
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// An agent that stops while hooks are draining writes nothing more: no
// truncation record, no failure, no finish, and the run's scopes stay.
func TestDurable_StoppedDuringDrainWritesNothing(t *testing.T) {
	h := newDurableHarness(t)
	c := simpleDurableClaim("run-drain-stop", api.ClaimStep{Name: "s", Run: "s", Post: &api.PostStep{Run: "post-s"}})
	c = h.begin(c)
	first := newFakeDurableBackend().shipLogsTo(h)
	first.onHook = func(ctx context.Context, _ string) { <-ctx.Done() }
	h.runUntil(c, first, onJournalKey("drain1/hook/1"))

	assert.Empty(t, h.finishAttempts())
	assert.Equal(t, 0, first.closeCount())
	assert.Empty(t, h.systemLines())
	_, haveRes := h.entry("drain1/hook/1#r")
	assert.False(t, haveRes, "an interrupted hook has no result row")
	_, haveFinally := h.entry("finally/enter")
	assert.False(t, haveFinally)
}

// A finally: matrix expands once and its variants replay from the record.
func TestDurable_FinallyMatrixReplaysRecordedVariants(t *testing.T) {
	h := newDurableHarness(t)
	c := simpleDurableClaim("run-fin-matrix", api.ClaimStep{Name: "main", Run: "main"})
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{
		Name: "fm", Index: 1, StageIndex: 1, Run: "fm",
		Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Literal: []string{"a", "b"}}},
		}},
	}}}
	c = h.begin(c)
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("finally/s1/matrix"))
	_, ok := h.entry("finally/s1/matrix")
	require.True(t, ok, "finally matrix expansion is journaled")

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)
	assert.ElementsMatch(t, []string{"fm/a", "fm/b"}, second.ranSteps())
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// stepReportMultiset returns the accepted step reports as sorted
// "index|name|status" entries, one per report (duplicates are kept: a report
// sent twice is a difference). running selects the "Running" reports; the
// others are the terminal ones.
func stepReportMultiset(h *durableHarness, running bool) []string {
	var out []string
	for _, e := range h.eventsOf("step") {
		if (e.Status == "Running") == running {
			out = append(out, fmt.Sprintf("%d|%s|%s", e.StepIndex, e.Key, e.Status))
		}
	}
	sort.Strings(out)
	return out
}

// storedLogLines groups the accepted log lines by step index (order within a
// step is storage order).
func storedLogLines(h *durableHarness) map[int][]string {
	out := map[int][]string{}
	for _, e := range h.eventsOf("log") {
		out[e.StepIndex] = append(out[e.StepIndex], e.Line)
	}
	return out
}

// equivalenceClaim is a job with a matrix, a parallel group, a retry, post
// hooks, a cache and a finally: block (matrix included).
func equivalenceClaim(h *durableHarness, runID string) api.ClaimResponse {
	mx := func(name string, vals ...string) *api.ClaimMatrixDef {
		return &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{{Name: name, Source: api.ClaimForeachSource{Literal: vals}}}}
	}
	c := api.ClaimResponse{RunID: runID, JobName: "durable-job"}
	c.Stages = []api.ClaimStage{
		{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "setup", Run: "setup", Post: &api.PostStep{Run: "post-setup"}}},
		{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "m", Run: "m", Matrix: mx("env", "x", "y")}},
		{Parallel: []api.ClaimStep{
			{Index: 2, StageIndex: 2, Name: "p1", Run: "p1", Post: &api.PostStep{Run: "post-p1"}},
			{Index: 3, StageIndex: 2, Name: "p2", Run: "p2"},
		}},
		{Step: &api.ClaimStep{Index: 4, StageIndex: 3, Name: "flaky", Run: "flaky", ContinueOnError: true,
			Retry: &dsl.RetrySpec{Attempts: 2, Backoff: "1s"}}},
		{Step: &api.ClaimStep{Index: 5, StageIndex: 4, Name: "deps", Cache: &dsl.CacheStep{Key: "deps-v1", Path: "node_modules"}}},
	}
	c.Finally = []api.ClaimStage{
		{Step: &api.ClaimStep{Index: 6, StageIndex: 5, Name: "fin", Run: "fin", Post: &api.PostStep{Run: "post-fin"}}},
		{Step: &api.ClaimStep{Index: 7, StageIndex: 6, Name: "fm", Run: "fm", Matrix: mx("v", "a", "b")}},
	}
	return h.begin(c)
}

// equivalenceBackend scripts the equivalence job. The members of a concurrent
// group run on their own goroutines but start their bodies one after the other
// (the second waits for the first one's report to be journaled): a death that
// falls between a report being sent and its result row being appended is
// at-least-once by design, and with overlapping members such a window would
// open at almost every append. One member at a time keeps every death point
// outside any such window, so a duplicate report is a defect.
func equivalenceBackend(h *durableHarness) *fakeDurableBackend {
	b := newFakeDurableBackend()
	b.onRun = equivalenceGate(h)
	for _, n := range []string{"setup", "m", "p1", "p2", "fin", "fm"} {
		b.scripts[n] = durableScript{Stdout: "out-" + n + "\n"}
	}
	b.scripts["flaky"] = durableScript{Exit: 1, Stdout: "out-flaky\n"}
	return b
}

// reportWindowOpen reports whether some terminal step report has its intent
// row ("<StepKey>/report") journaled but not yet its result row. A death in
// that window is the at-least-once case of Ruling T11a (the report may have
// been sent already and the successor sends it again). equivalenceGate holds
// the second member of a group back only when its body starts, but its
// bookkeeping appends (if, start, attempt) interleave freely with the first
// member's report window, so a death caused by one of those appends lands
// inside the window. The death predicate therefore moves such a death to the
// append that closes the last open window, which is outside every window.
func reportWindowOpen(h *durableHarness) bool {
	entries := h.journalEntries()
	open := map[string]bool{}
	for _, e := range entries {
		switch {
		case e.Kind == "report":
			open[e.Key] = true
		case e.Kind == kindResult && strings.HasSuffix(e.Key, "/report"+resultSuffix):
			delete(open, strings.TrimSuffix(e.Key, resultSuffix))
		}
	}
	return len(open) > 0
}

func equivalenceGate(h *durableHarness) func(context.Context, api.ClaimStep) {
	return func(ctx context.Context, step api.ClaimStep) {
		switch {
		case step.Name == "m" && step.MatrixKey == "y":
			waitEntry(ctx, h, "main/s1/v=x/report#r")
		case step.Name == "p2":
			waitEntry(ctx, h, "main/s2/report#r")
		case step.Name == "fm" && step.MatrixKey == "b":
			waitEntry(ctx, h, "finally/s7/v=a/report#r")
		}
	}
}

// Whatever journal append the agent dies after, the run the successor finishes
// is the run an undisturbed agent would have finished: same status, same
// multiset of step reports, same stored log lines, and no execution started
// twice.
func TestDurable_EndToEndEquivalence(t *testing.T) {
	recordSleeps(t)
	prevWait := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = prevWait })

	baseH := newDurableHarness(t)
	baseC := equivalenceClaim(baseH, "run-equiv")
	baseB := equivalenceBackend(baseH).shipLogsTo(baseH)
	baseH.resume(baseC, baseB)
	wantStatus := baseH.finishStatuses()
	require.Equal(t, []string{"Succeeded"}, wantStatus)
	wantReports := stepReportMultiset(baseH, false)
	wantRunning := stepReportMultiset(baseH, true)
	wantLogs := storedLogLines(baseH)
	require.NotEmpty(t, wantLogs[0], "the scenario produces step logs")
	// Journal appends before the run finished (later ones cannot be a death
	// point: a finished run has no journal).
	points := 0
	for _, e := range baseH.events {
		if e.Kind == "finish" {
			break
		}
		if e.Kind == "journal" {
			points++
		}
	}
	require.Greater(t, points, 20)

	for k := 1; k <= points; k++ {
		t.Run(fmt.Sprintf("die-after-append-%d", k), func(t *testing.T) {
			h := newDurableHarness(t)
			c := equivalenceClaim(h, "run-equiv")
			first := equivalenceBackend(h).shipLogsTo(h)
			n := 0
			var mu sync.Mutex
			h.runUntil(c, first, func(e durableEvent) bool {
				if e.Kind != "journal" {
					return false
				}
				mu.Lock()
				defer mu.Unlock()
				n++
				// The k-th append is the death point, unless a terminal report
				// is mid-flight (intent journaled, result row not yet): then
				// the agent dies when the last one closes. See
				// reportWindowOpen.
				return n >= k && !reportWindowOpen(h)
			})
			assert.Empty(t, h.finishAttempts(), "the dying agent does not finish the run")

			h.takeover()
			second := first.nextAgent().shipLogsTo(h)
			second.onRun = equivalenceGate(h)
			h.resume(c, second)

			assert.Equal(t, wantStatus, h.finishStatuses())
			for _, a := range h.finishAttempts() {
				assert.True(t, strings.HasPrefix(a, "agent-2:"), "only the successor finishes: %v", a)
			}
			assert.Equal(t, wantReports, stepReportMultiset(h, false), "terminal step reports, duplicates counted")
			// Running is advisory and sent only by the agent that recorded the
			// step's start, so an agent that dies between the record and the
			// report loses it; it is never sent twice.
			for _, r := range stepReportMultiset(h, true) {
				assert.Equal(t, 1, countOf(wantRunning, r), "Running report %q appears in the undisturbed run", r)
			}
			assert.Len(t, stepReportMultiset(h, true), len(uniqueStrings(stepReportMultiset(h, true))), "no duplicate Running report")
			gotLogs := storedLogLines(h)
			for idx, want := range wantLogs {
				assert.ElementsMatch(t, want, gotLogs[idx], "log lines of step %d", idx)
			}
			assert.Len(t, gotLogs, len(wantLogs))
			second.execs.mu.Lock()
			defer second.execs.mu.Unlock()
			for key, starts := range second.execs.starts {
				if isExecKey(key) {
					assert.LessOrEqual(t, starts, 1, "exec %s started %d times", key, starts)
				}
			}
		})
	}
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// An agent that dies right after journaling a step's report intent
// ("<StepKey>/report", before "#r") must not send the report (it is stopping),
// and the successor sends it exactly once. This is the sequential case the
// equivalence test steps around (its death points avoid report windows).
func TestDurable_DeathAfterReportIntentSendsReportOnce(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-intent",
		api.ClaimStep{Name: "one", Run: "echo one"},
		api.ClaimStep{Name: "two", Run: "echo two"}))

	h.stepsSurviveDeath.Store(true) // make a report the dying agent wrongly sends visible
	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s0/report"))
	_, haveIntent := h.entry("main/s0/report")
	_, haveResult := h.entry("main/s0/report#r")
	require.True(t, haveIntent, "the dying agent journaled the report intent")
	require.False(t, haveResult, "and died before the result row")
	assert.Equal(t, []string{"Running"}, h.stepStatuses(0), "a stopping agent must not send the terminal report")

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)

	assert.Equal(t, []string{"Running", "Succeeded"}, h.stepStatuses(0), "step one: running once, terminal report exactly once across both agents")
	assert.Equal(t, 1, countOf(h.stepStatuses(0), "Succeeded"))
	assert.Equal(t, []string{"two"}, second.ranSteps(), "the finished step one is not run again")
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// Item B-I1 (a): the step finished in time, then the controller was out long
// enough for the step's deadline to pass while its outputs were being sent.
// The send is bookkeeping for a finished attempt: it must not inherit the
// step's deadline, so the outputs land and the step is reported with its real
// result, and no journal failure is recorded.
func TestDurable_OutputSendOutlivesStepDeadline(t *testing.T) {
	prevInit := RetryInitialWait
	RetryInitialWait = 50 * time.Millisecond
	t.Cleanup(func() { RetryInitialWait = prevInit })

	h := newDurableHarness(t)
	h.outputsFail = 5 // about 1.5s of retries, past the 0.3s step deadline
	c := h.begin(simpleDurableClaim("run-outdeadline",
		api.ClaimStep{Name: "x", Run: "emit", TimeoutMinutes: 0.005, Outputs: map[string]string{"k": "v"}}))
	b := newFakeDurableBackend()
	h.runUntil(c, b, nil)

	assert.Equal(t, []map[string]string{{"k": "v"}}, h.stepOutputs(0), "the outputs reach the controller")
	st := h.stepStatuses(0)
	require.NotEmpty(t, st)
	assert.Equal(t, "Succeeded", st[len(st)-1])
	raw, ok := h.entry("main/s0/outputs#r")
	require.True(t, ok)
	assert.JSONEq(t, `{"value":{"sent":["k"]},"error":""}`, string(raw), "no deadline error is journaled as the send's result")
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "run journal failure")
	}
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// Item B-I1 (a): a master cancel that arrives while the outputs are being sent
// does not turn into a journal failure: no false "run journal failure" line,
// a finally step gated on failure() does not run, the step gets its terminal
// report and the run finishes Cancelled.
func TestDurable_MasterCancelDuringOutputSendIsNoFailure(t *testing.T) {
	prevInit := RetryInitialWait
	RetryInitialWait = 50 * time.Millisecond
	t.Cleanup(func() { RetryInitialWait = prevInit })

	h := newDurableHarness(t)
	h.outputsFail = 4
	h.onOutputs = func() {
		h.mu.Lock()
		h.runStatus = api.RunCancelled
		h.mu.Unlock()
	}
	c := h.begin(simpleDurableClaim("run-outcancel",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "v"}}))
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{Name: "onfail", Index: 1, StageIndex: 1, Run: "onfail", If: "failure()"}}}
	b := newFakeDurableBackend()
	h.runUntil(c, b, nil)

	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "run journal failure")
	}
	assert.NotContains(t, b.ranSteps(), "onfail", "a cancel is not a failure()")
	st := h.stepStatuses(0)
	require.NotEmpty(t, st)
	assert.NotEqual(t, "Running", st[len(st)-1], "the step gets its terminal report")
	assert.NotEqual(t, "Failed", st[len(st)-1])
	assert.Equal(t, []string{"Cancelled"}, h.finishStatuses())
}

// Item B-I1 (b): the agent died after the attempt's result and before the
// outputs were sent, and the successor arrives after the step's deadline. The
// step finished in time, so re-reading its stdout for the outputs must not
// fail on the expired deadline.
func TestDurable_OutputsRecoveredAfterStepDeadline(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-outlate",
		api.ClaimStep{Name: "x", Run: "emit", TimeoutMinutes: 0.005, Outputs: map[string]string{"k": "{{ .Stdout }}"}}))
	first := newFakeDurableBackend()
	first.scripts["x"] = durableScript{Stdout: "hello"}
	h.runUntil(c, first, onJournalKey("main/s0/a1#r"))

	time.Sleep(500 * time.Millisecond) // past the step's 0.3s deadline
	h.takeover()
	h.resume(c, first.nextAgent())

	assert.Equal(t, []map[string]string{{"k": "hello"}}, h.stepOutputs(0))
	st := h.stepStatuses(0)
	require.NotEmpty(t, st)
	assert.Equal(t, "Succeeded", st[len(st)-1])
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "re-evaluated")
	}
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

// Item B-M4: an agent that stops while it evaluates a step's if: (the journal
// stopped after the intent row) sends neither the Skipped report nor the
// fail-closed Failed report: it writes nothing after its own shutdown, and the
// successor decides and reports once.
func TestDurable_StoppedDuringIfSendsNoReport(t *testing.T) {
	for _, tc := range []struct{ name, cond, want string }{
		{"skipped", "false", "Skipped"},
		{"fail closed", "nosuchfunc()", "Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDurableHarness(t)
			c := h.begin(simpleDurableClaim("run-ifstop", api.ClaimStep{Name: "gated", Run: "echo gated", If: tc.cond}))
			h.stepsSurviveDeath.Store(true) // make a report the dying agent wrongly sends visible
			first := newFakeDurableBackend()
			h.runUntil(c, first, onJournalKey("main/s0/if"))
			_, haveIntent := h.entry("main/s0/if")
			_, haveResult := h.entry("main/s0/if#r")
			require.True(t, haveIntent)
			require.False(t, haveResult)
			assert.Empty(t, h.stepStatuses(0), "a stopping agent must not report the if: outcome")

			h.takeover()
			h.resume(c, first.nextAgent())
			assert.Equal(t, []string{tc.want}, h.stepStatuses(0), "the successor reports once")
		})
	}
}

// The step's exec key carries a fresh random nonce. It is journaled with the
// attempt's intent before the step is started, and the agent that takes the
// run over resumes the same execution under the same key.
func TestDurable_ExecKeyNonceJournaledBeforeStartAndReusedOnTakeover(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-nonce",
		api.ClaimStep{Name: "one", Run: "stream"}))

	first := newFakeDurableBackend().shipLogsTo(h)
	first.scripts["one"] = durableScript{Lines: 100, HangAfter: 50}
	var journaledAtStart string
	first.onRun = func(_ context.Context, _ api.ClaimStep) {
		if p, ok := h.entry("main/s0/a1"); ok {
			var row struct {
				Intent attemptIntent `json:"intent"`
			}
			_ = json.Unmarshal(p, &row)
			journaledAtStart = row.Intent.ExecKey
		}
	}
	h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "log" && e.StepIndex == 0 && e.Line == "l030" })

	require.NotEmpty(t, journaledAtStart, "the intent must be journaled before the step is started")
	require.Regexp(t, `^[0-9a-f]{32}-[0-9a-f]{32}$`, journaledAtStart, "a new attempt gets a nonce-carrying key")
	require.Equal(t, ExecKey("run-nonce", "main/s0/a1"), journaledAtStart[:32])
	calls := first.execs.callsOf(ExecKey("run-nonce", "main/s0/a1"))
	require.Len(t, calls, 1)
	assert.Equal(t, execCall{Key: journaledAtStart}, calls[0], "a new start is neither a resume nor an attach")

	h.takeover()
	second := first.nextAgent().shipLogsTo(h)
	second.scripts["one"] = durableScript{Lines: 100}
	h.resume(c, second)

	calls = second.execs.callsOf(ExecKey("run-nonce", "main/s0/a1"))
	require.Len(t, calls, 2)
	assert.Equal(t, execCall{Key: journaledAtStart, Resume: true}, calls[1], "the successor resumes the journaled execution")
}

// A repeated matrix value (here "a,a") is two variants: in a durable run each
// has its own journal key, so the second is executed, not replayed from the
// first, and a successor that takes over after the first only runs the second.
func TestDurable_DuplicateMatrixValuesRunEachVariantOnce(t *testing.T) {
	claim := func() api.ClaimResponse {
		return simpleDurableClaim("run-dupmatrix", api.ClaimStep{
			Name: "m", Run: "echo {{ .Matrix.env }}",
			Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
				{Name: "env", Source: api.ClaimForeachSource{Literal: []string{"a", "a"}}},
			}},
		})
	}

	ref := newDurableHarness(t)
	rc := ref.begin(claim())
	refB := newFakeDurableBackend()
	ref.runUntil(rc, refB, nil)
	assert.ElementsMatch(t, []string{"m/a", "m/a#1"}, refB.ranSteps(), "both variants run")
	assert.Equal(t, []string{"Succeeded"}, ref.finishStatuses())

	// Each variant has its own journal key, so a successor replays both from
	// the record and starts neither again.
	h := newDurableHarness(t)
	c := h.begin(claim())
	first := newFakeDurableBackend()
	h.runUntil(c, first, nil)
	for _, k := range []string{"main/s0/v=a/a1#r", "main/s0/v=a%231/a1#r"} {
		_, ok := h.entry(k)
		assert.True(t, ok, "journal entry %q", k)
	}
	assert.ElementsMatch(t, []string{"m/a", "m/a#1"}, first.ranSteps())
	assert.Equal(t, 1, first.startsOf(ExecKey("run-dupmatrix", "main/s0/v=a/a1")))
	assert.Equal(t, 1, first.startsOf(ExecKey("run-dupmatrix", "main/s0/v=a%231/a1")))
	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)
	assert.Empty(t, second.ranSteps(), "a finished variant is never run again")
}

// After a takeover the outputs of a step are re-read from the execution's
// output file under the key journaled for the attempt, never a fresh one:
// first when the attempt already has a result, then when it is resumed
// mid-stream.
func TestDurable_OutputsReReadUsesJournaledExecKey(t *testing.T) {
	t.Run("attempt already has a result", func(t *testing.T) {
		h := newDurableHarness(t)
		c := h.begin(simpleDurableClaim("run-rr1",
			api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}},
			api.ClaimStep{Name: "after", Run: "echo after"}))
		first := newFakeDurableBackend()
		first.scripts["x"] = durableScript{Stdout: "hello"}
		h.runUntil(c, first, onJournalKey("main/s0/a1#r"))
		h.takeover()
		second := first.nextAgent()
		h.resume(c, second)

		base := ExecKey("run-rr1", "main/s0/a1")
		calls := second.execs.callsOf(base)
		require.Len(t, calls, 2, "%+v", calls)
		assert.False(t, calls[0].Attach)
		assert.True(t, calls[1].Attach)
		assert.Equal(t, calls[0].Key, calls[1].Key, "the outputs re-read attaches to the journaled key")
		assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
		assert.Equal(t, []string{"hello"}, outputsValues(h.stepOutputs(0), "k"))
	})
	t.Run("attempt resumed mid-stream", func(t *testing.T) {
		h := newDurableHarness(t)
		c := h.begin(simpleDurableClaim("run-rr2",
			api.ClaimStep{Name: "x", Run: "stream", Outputs: map[string]string{"k": "{{ .Stdout }}"}}))
		first := newFakeDurableBackend().shipLogsTo(h)
		first.scripts["x"] = durableScript{Lines: 10, HangAfter: 5}
		h.runUntil(c, first, func(e durableEvent) bool { return e.Kind == "log" && e.StepIndex == 0 && e.Line == "l003" })
		h.takeover()
		second := first.nextAgent().shipLogsTo(h)
		second.scripts["x"] = durableScript{Lines: 10}
		h.resume(c, second)

		calls := second.execs.callsOf(ExecKey("run-rr2", "main/s0/a1"))
		require.Len(t, calls, 3, "%+v", calls) // start, resume, outputs attach
		assert.True(t, calls[1].Resume)
		assert.True(t, calls[2].Attach)
		assert.Equal(t, calls[0].Key, calls[1].Key)
		assert.Equal(t, calls[0].Key, calls[2].Key, "the outputs re-read attaches to the journaled key")
		assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
	})
}

func outputsValues(outs []map[string]string, key string) []string {
	var r []string
	for _, o := range outs {
		if v, ok := o[key]; ok {
			r = append(r, v)
		}
	}
	return r
}

// A v0.29.0 intent holds the plain, nonce-less key. A successor resumes it
// under that same name (it attaches, or starts under it when the directory is
// absent); only a new attempt gets a nonce.
func TestDurable_NonceLessIntentIsResumedUnderItsOldKey(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-old",
		api.ClaimStep{Name: "x", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}}))
	first := newFakeDurableBackend()
	first.scripts["x"] = durableScript{Stdout: "hello"}
	h.runUntil(c, first, onJournalKey("main/s0/a1"))

	// Rewrite the journaled intent as v0.29.0 wrote it.
	old := ExecKey("run-old", "main/s0/a1")
	h.mu.Lock()
	for i := range h.entries {
		if h.entries[i].Key == "main/s0/a1" {
			var row struct {
				Intent attemptIntent `json:"intent"`
			}
			require.NoError(t, json.Unmarshal(h.entries[i].Payload, &row))
			row.Intent.ExecKey = old
			b, err := json.Marshal(row)
			require.NoError(t, err)
			h.entries[i].Payload = b
		}
	}
	h.mu.Unlock()

	h.takeover()
	second := first.nextAgent()
	h.resume(c, second)
	var onOld []execCall
	for _, cl := range second.execs.calls {
		if cl.Key == old {
			onOld = append(onOld, cl)
		}
	}
	require.NotEmpty(t, onOld, "the successor drives the execution under the journaled plain key: %+v", second.execs.calls)
	assert.True(t, onOld[0].Resume)
	for _, cl := range onOld {
		assert.Equal(t, old, cl.Key)
	}
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}
