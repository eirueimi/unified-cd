package agent

import (
	"context"
	"encoding/json"
	"strings"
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
	assert.Equal(t, 0, b.closeCount(), "a lost agent must not tear down the claim pod or scopes")
	ran := b.ranSteps()
	assert.Equal(t, []string{"long"}, ran, "no later step and no finally: step may start: %v", ran)
	for _, l := range h.systemLines() {
		assert.False(t, strings.Contains(l, "cleanup"), "no cleanup phase output: %s", l)
	}
}
