package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		err := runPipelineJ(context.Background(), j, PhaseMain, stages, getData, 0, Sequential,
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
		func() dsl.TemplateData { return dsl.TemplateData{} }, 0, Sequential,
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
