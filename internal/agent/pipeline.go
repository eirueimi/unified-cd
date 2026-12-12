package agent

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/secrets"
)

// safeStepCtx protects a dsl.TemplateData with a sync.RWMutex.
// Allows goroutines running in parallel to safely read and write step outputs.
type safeStepCtx struct {
	mu   sync.RWMutex
	data dsl.TemplateData
	// fails lists every main-pipeline step that ended Failed. It is kept apart
	// from data.Run.Failures, which is only populated for finally: steps.
	fails []dsl.StepFailure
}

// snapshot returns a copy of the current template data (for template expansion).
func (s *safeStepCtx) snapshot() dsl.TemplateData {
	s.mu.RLock()
	defer s.mu.RUnlock()
	steps := make(map[string]dsl.StepData, len(s.data.Steps))
	for k, v := range s.data.Steps {
		steps[k] = v
	}
	params := make(map[string]string, len(s.data.Params))
	for k, v := range s.data.Params {
		params[k] = v
	}
	secr := make(map[string]string, len(s.data.Secrets))
	for k, v := range s.data.Secrets {
		secr[k] = v
	}
	// Vars is fixed for the whole run (merged once by the controller at claim
	// assembly) and nothing ever writes to it here, but it is copied like the
	// rest so a snapshot never shares a map with the live context.
	vars := make(map[string]string, len(s.data.Vars))
	for k, v := range s.data.Vars {
		vars[k] = v
	}
	// Run, Job and Agent are run-scoped metadata. Step is per-step (the
	// orchestrator sets it on the returned copy), so it stays zero here.
	run := s.data.Run
	run.Failures = append([]dsl.StepFailure(nil), s.data.Run.Failures...)
	job := s.data.Job
	job.Labels = copyStringMap(s.data.Job.Labels)
	job.Annotations = copyStringMap(s.data.Job.Annotations)
	return dsl.TemplateData{
		Params:  params,
		Vars:    vars,
		Steps:   steps,
		Secrets: secr,
		Run:     run,
		Job:     job,
		Agent:   s.data.Agent,
	}
}

// copyStringMap returns an independent copy of m, nil for a nil map.
func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// setStep writes the outputs for a step.
func (s *safeStepCtx) setStep(name string, data dsl.StepData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Steps == nil {
		s.data.Steps = make(map[string]dsl.StepData)
	}
	s.data.Steps[name] = data
}

// setStepResult records how a step ended (status, exit code, start and end)
// under name, keeping any outputs and child run ID already stored there. A
// matrix or foreach step calls it once per combination and the results
// aggregate: Failed if any combination failed, the earliest start and the
// latest end. The Steps map is rebuilt copy-on-write like the other writers.
func (s *safeStepCtx) setStepResult(name string, r dsl.StepData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	newSteps := make(map[string]dsl.StepData, len(s.data.Steps)+1)
	for k, v := range s.data.Steps {
		newSteps[k] = v
	}
	newSteps[name] = mergeStepResult(newSteps[name], r)
	s.data.Steps = newSteps
}

// addFailure records a failed main-pipeline step for UNIFIED_RUN_FAILURES_JSON.
func (s *safeStepCtx) addFailure(f dsl.StepFailure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = append(s.fails, f)
}

// failures returns a sorted copy of the recorded failures.
func (s *safeStepCtx) failures() []dsl.StepFailure {
	s.mu.RLock()
	out := append([]dsl.StepFailure(nil), s.fails...)
	s.mu.RUnlock()
	sortFailures(out)
	return out
}

// setStepMatrixOutputs merges one matrix copy's outputs into the aggregated
// per-combination map under the base step name. Every map at every level —
// the outer s.data.Steps map, the per-step Outputs map, and each per-key
// combo map — is rebuilt fresh on every write and only swapped in at the end
// under the lock. snapshot() takes an RLock and only copies the outer Steps
// map one level deep, so it can end up holding the very same inner Outputs
// map (and combo map) instance that a concurrent setStepMatrixOutputs call
// mutated in place; without rebuilding the outer map too, a snapshot taken
// concurrently with this call could observe a StepData whose Outputs map is
// being written to from another goroutine. Reassigning a fresh outer map
// (and fresh StepData/Outputs values into it) ensures any snapshot taken
// before or after this call's critical section sees a fully-formed,
// never-mutated-after-publish set of maps.
func (s *safeStepCtx) setStepMatrixOutputs(name, comboKey string, outputs map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	newSteps := make(map[string]dsl.StepData, len(s.data.Steps)+1)
	for k, v := range s.data.Steps {
		newSteps[k] = v
	}

	ApplyStepOutputs(newSteps, name, comboKey, outputs)

	s.data.Steps = newSteps
}

// setCallStepResult records a completed call step's child outputs and child
// run ID in one critical section, with the same copy-on-write rebuild as
// setStepMatrixOutputs so concurrent snapshots never observe partial writes.
func (s *safeStepCtx) setCallStepResult(name, comboKey string, outputs map[string]string, childRunID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	newSteps := make(map[string]dsl.StepData, len(s.data.Steps)+1)
	for k, v := range s.data.Steps {
		newSteps[k] = v
	}

	ApplyStepOutputs(newSteps, name, comboKey, outputs)
	ApplyChildRunID(newSteps, name, comboKey, childRunID)

	s.data.Steps = newSteps
}

// ConcurrencyMode controls how stage members (parallel groups / matrix
// expansions) are executed.
type ConcurrencyMode int

const (
	// Concurrent runs parallel-group / matrix-expanded members as goroutines
	// (the host agent's historical behavior).
	Concurrent ConcurrencyMode = iota
	// Sequential runs them one at a time in declaration order (the k8s
	// agent's documented behavior — its scope-pod map and hook stack are not
	// concurrency-safe).
	Sequential
)

// RunPipeline executes stages sequentially. Within a stage, matrix expansion
// applies to the single step and to every member of a parallel group; all
// resulting copies run according to mode (concurrently as goroutines, or
// sequentially in declaration order). When a stage fails, subsequent stages
// are not executed.
func RunPipeline(
	ctx context.Context,
	stages []api.ClaimStage,
	getData func() dsl.TemplateData,
	maxCombos int,
	mode ConcurrencyMode,
	run func(ctx context.Context, step api.ClaimStep) error,
) error {
	return runPipelineJ(ctx, nil, "", stages, getData, maxCombos, nil, mode, run)
}

// matrixVariant is one recorded combination of an expanded matrix step.
type matrixVariant struct {
	Key    string            `json:"key"`
	Values map[string]string `json:"values"`
}

// matrixVariants is the journal payload of "<phase>/s<n>/matrix".
type matrixVariants []matrixVariant

// JournalSecretStrings: the variant values are expanded from step outputs and
// templates, so they are replayed as data and must not hold a secret. The key
// is the values joined with "/" (no dimension names), so it adds nothing.
func (m matrixVariants) JournalSecretStrings() []string {
	var out []string
	for _, v := range m {
		for _, val := range v.Values {
			out = append(out, val)
		}
	}
	return out
}

// expandStepJ expands step's matrix. With a journal the ordered variant list
// is recorded under "<phase>/s<Index>/matrix" and a replay builds the variants
// from the record, not from the template data (which a takeover may rebuild
// differently). A failed expansion is not recorded.
func expandStepJ(ctx context.Context, j *Journal, phase string, step api.ClaimStep,
	getData func() dsl.TemplateData, maxCombos int, masker *secrets.Masker) ([]api.ClaimStep, error) {
	if step.Matrix == nil || !j.Enabled() {
		expanded, err := ExpandMatrixStep(step, getData(), maxCombos, masker)
		if err != nil {
			return nil, err
		}
		if err := refuseSecretVariants(masker, step, expanded); err != nil {
			return nil, err
		}
		return expanded, nil
	}
	key := fmt.Sprintf("%s/s%d/matrix", phase, step.Index)
	if _, recorded := j.Lookup(key); !recorded {
		expanded, err := ExpandMatrixStep(step, getData(), maxCombos, masker)
		if err != nil {
			return nil, err
		}
		if err := refuseSecretVariants(masker, step, expanded); err != nil {
			return nil, err
		}
		variants := make(matrixVariants, len(expanded))
		for i, s := range expanded {
			variants[i] = matrixVariant{Key: s.MatrixKey, Values: s.MatrixValues}
		}
		if _, err := JournalRecord(ctx, j, key, "matrix", func() matrixVariants { return variants }); err != nil {
			return nil, withStepName(err, step.Name)
		}
		return expanded, nil
	}
	variants, err := JournalRecord(ctx, j, key, "matrix", func() matrixVariants { return nil })
	if err != nil {
		return nil, err
	}
	out := make([]api.ClaimStep, len(variants))
	for i, v := range variants {
		s := step
		s.Matrix = nil
		s.MatrixValues = v.Values
		s.MatrixKey = v.Key
		out[i] = s
	}
	return out, nil
}

// runPipelineJ is RunPipeline with a run journal: matrix expansions are
// recorded and replayed (see expandStepJ). A nil journal makes it identical to
// RunPipeline. phase is the journal phase (PhaseMain, PhaseFinally, ...).
func runPipelineJ(
	ctx context.Context,
	j *Journal,
	phase string,
	stages []api.ClaimStage,
	getData func() dsl.TemplateData,
	maxCombos int,
	masker *secrets.Masker,
	mode ConcurrencyMode,
	run func(ctx context.Context, step api.ClaimStep) error,
) error {
	for _, stage := range stages {
		members := stage.Parallel
		if stage.Step != nil {
			members = []api.ClaimStep{*stage.Step}
		}
		var expanded []api.ClaimStep
		for _, st := range members {
			ex, err := expandStepJ(ctx, j, phase, st, getData, maxCombos, masker)
			if err != nil {
				return err
			}
			expanded = append(expanded, ex...)
		}
		// Preserve the historical single-step path (no goroutine) for a plain
		// non-matrix single-step stage.
		if stage.Step != nil && stage.Step.Matrix == nil {
			if err := runOne(ctx, expanded[0], run); err != nil {
				return err
			}
			continue
		}
		if mode == Sequential {
			if err := runSequential(ctx, expanded, run); err != nil {
				return err
			}
			continue
		}
		if err := runParallel(ctx, expanded, run); err != nil {
			return err
		}
	}
	return nil
}

// runParallel starts all steps concurrently and waits for all to finish.
// Returns a combined error if any step fails (respecting ContinueOnError).
func runParallel(ctx context.Context, steps []api.ClaimStep, run func(context.Context, api.ClaimStep) error) error {
	var wg sync.WaitGroup
	errs := make([]error, len(steps))
	for i, step := range steps {
		wg.Add(1)
		go func(idx int, s api.ClaimStep) {
			defer wg.Done()
			errs[idx] = runOne(ctx, s, run)
		}(i, step)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// runSequential runs each step one at a time, in declaration order, stopping
// at (and returning) the first error not suppressed by ContinueOnError.
func runSequential(ctx context.Context, steps []api.ClaimStep, run func(context.Context, api.ClaimStep) error) error {
	for _, step := range steps {
		if err := runOne(ctx, step, run); err != nil {
			return err
		}
	}
	return nil
}

// runOne calls run for a single step, suppressing the error when
// ContinueOnError is set. It also recovers a panic raised by run — from the
// step body, template expansion, or backend exec — converting it into an
// error naming the panic value (with a stack trace logged at Error level) so
// a single panicking step fails only its own run instead of crashing the
// whole agent process (and, via runParallel/runSequential calling runOne per
// step, so a panic in one parallel-group member doesn't abort its siblings).
// The recovered panic is subject to ContinueOnError exactly like a normal
// returned error.
func runOne(ctx context.Context, step api.ClaimStep, run func(context.Context, api.ClaimStep) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			// Structured "stack" field: runOne's returned error is often
			// discarded upstream (the orchestrator's step-runner closure always
			// returns nil in production and handles its own failures via the
			// in-closure recover in orchestrator.go), so the stack must reach a
			// log here rather than only living inside the error string.
			slog.Error("step panicked", "step", step.Name, "index", step.Index, "panic", r, "stack", string(stack))
			perr := fmt.Errorf("step %q panicked: %v\n%s", step.Name, r, stack)
			if step.ContinueOnError {
				err = nil
			} else {
				err = perr
			}
		}
	}()
	e := run(ctx, step)
	if e != nil && step.ContinueOnError {
		return nil
	}
	return e
}

// refuseSecretVariants fails the expansion when a matrix/foreach value holds a
// secret value of the run. The values become MatrixKey, which is sent to the
// controller inside every step report's name/variant, step outputs, child-run
// step identity and metric labels. The error names the dimension, never the
// value.
func refuseSecretVariants(masker *secrets.Masker, step api.ClaimStep, expanded []api.ClaimStep) error {
	if masker == nil {
		return nil
	}
	for _, s := range expanded {
		for dim, val := range s.MatrixValues {
			if err := refuseSecret(masker, fmt.Sprintf("matrix expansion for step %q: dimension %q", step.Name, dim), val); err != nil {
				return err
			}
		}
	}
	return nil
}
