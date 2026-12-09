package paritycases

import (
	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
)

// Cases returns the shared DSL-conformance scenarios. Each Case's Claim
// func must be called independently by each driver (host, k8s) so the two
// runs never share mutable ClaimResponse state.
func Cases() []Case {
	return []Case{
		ifSkipsStep(),
		envReachesScript(),
		continueOnError(),
		finallyRunsOnFailure(),
		postHooksLIFO(),
		matrixVariants(),
		secretsResolveAndMask(),
		stepTimeoutFails(),
		stdoutOutputs(),
		callSucceedsWithLink(),
		cacheEmptyKeySkips(),
		matrixStructuralErrorAborts(),
		isolatedDispatch(),
		parallelGroupMembersAllSucceed(),
		finallyPostHookRuns(),
		finallyOutputPromoted(),
		varsReachStepIdentically(),
	}
}

// 1. if-skips-step: a step with `if: "false"` must be reported Skipped (never
// run), while a prior unconditional step succeeds normally, and the overall
// run still finishes Succeeded (a Skipped step is not a failure).
func ifSkipsStep() Case {
	return Case{
		Name: "if-skips-step",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-if-skips-step",
				JobName: "if-skips-step",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "first", Run: "echo first-ran"}},
					{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "second", If: "false", Run: "echo should-not-run"}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"first":  "Succeeded",
				"second": "Skipped",
			},
			RunFinished: "Succeeded",
		},
	}
}

// 2. env-reaches-script: a step-level `env:` entry must be visible to the
// script's environment, and UNIFIED_AGENT_OS must be injected. This is now
// done once by the shared orchestration loop (agentlib.RunClaim,
// internal/agent/orchestrator.go) via agentOSForStep(step, b.DefaultAgentOS())
// for every non-scoped/non-image step, regardless of which agent's
// ExecBackend is plugged in. The OS value legitimately differs between
// drivers (host: runtime.GOOS: "windows" here; k8s: "linux", hardcoded via
// k8sBackend.DefaultAgentOS for pod-exec steps) so it is asserted with a
// permissive regex (any non-whitespace value) rather than pinned to one OS
// string.
func envReachesScript() Case {
	return Case{
		Name: "env-reaches-script",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-env-reaches-script",
				JobName: "env-reaches-script",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "envstep",
						Env: map[string]string{"FOO": "bar"},
						Run: "echo got=$FOO && echo os=$UNIFIED_AGENT_OS",
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"envstep": "Succeeded"},
			RunFinished: "Succeeded",
			LogMustContain: []LogLine{
				{Step: "envstep", Stream: "stdout", Substring: "got=bar"},
			},
			// LogMustMatch: Substring here is a REGEX pattern (not a literal
			// substring) matched against the full captured line via
			// regexp.MatchString. Used because the concrete OS value
			// legitimately differs between the host and k8s drivers.
			LogMustMatch: []LogLine{
				{Step: "envstep", Stream: "stdout", Substring: `os=\S+`},
			},
		},
	}
}

// 3. continue-on-error: a step that fails with `continueOnError: true` must
// not block later steps, and — per docs/user-guide/writing-jobs/steps.md ("Continue on Error": "run
// will continue even if this step fails") and both agents' recordFailure
// (early-returns on step.ContinueOnError before ever setting the
// run-failed flag) — the run finishes Succeeded overall, since no
// non-continueOnError step failed.
func continueOnError() Case {
	return Case{
		Name: "continue-on-error",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-continue-on-error",
				JobName: "continue-on-error",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "flaky", Run: "exit 1", ContinueOnError: true}},
					{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "after", Run: "echo after-ran"}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"flaky": "Failed",
				"after": "Succeeded",
			},
			RunFinished: "Succeeded",
		},
	}
}

// 4. finally-runs-on-failure: a main-stage step fails; a `finally:` step must
// still run (and its marker must be shipped), and the run finishes Failed.
func finallyRunsOnFailure() Case {
	return Case{
		Name: "finally-runs-on-failure",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-finally-runs-on-failure",
				JobName: "finally-runs-on-failure",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "boom", Run: "exit 1"}},
				},
				Finally: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 1, StageIndex: 0, Name: "cleanup", Run: "echo FINALLY_MARKER"}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"boom":    "Failed",
				"cleanup": "Succeeded",
			},
			RunFinished: "Failed",
			LogMustContain: []LogLine{
				{Step: "cleanup", Stream: "stdout", Substring: "FINALLY_MARKER"},
			},
		},
	}
}

// 5. post-hooks-lifo: two succeeding steps each declare a `post:` hook; the
// hooks must drain in LIFO order (step2's post fires before step1's post)
// after the main DAG completes.
//
// IMPORTANT: both PRODUCTION backends now stream a post: hook's stdout/stderr
// into the log pipeline, attributed to the owning step's index (see
// ExecBackend.RunPostHook's doc comment, internal/agent/backend.go, and the
// hookStack drain in internal/agent/orchestrator.go, which opens the owning
// step's StepLogWriters around each hook invocation). This case's own two
// TEST DRIVERS, however, still don't exercise that path end-to-end: the host
// driver (parity_host_test.go) runs the real hostBackend with the writers
// wired, but this case's post scripts redirect ALL their output into the
// marker file (`>> "$POSTHOOK_MARKER_FILE"`), so no bytes reach the shipped
// logs for this particular case — LIFO order is verified out-of-band via that
// file (one file's append order is a simpler ordering signal than diffing
// timestamps across two log streams); the k8s driver's
// parityK8sBackend.RunPostHook (parity_k8s_test.go)
// is a fake that deliberately does NOT execute the post script at all — it
// only records invocation order — so LogMustContain still cannot be used
// for this case without first teaching that fake to actually run scripts.
// LogMustContain is therefore intentionally left empty here; each driver's
// test independently asserts LIFO order via its own mechanism (host: marker
// file; k8s: the fake's recorded postOrder). See parity_host_test.go /
// parity_k8s_test.go for exactly how each driver observes and asserts LIFO
// order for this case. See internal/agent/post_hook_logs_test.go and
// internal/k8sagent's post-hook-output test for dedicated coverage of the
// output-reaches-the-owning-step's-log behavior itself.
func postHooksLIFO() Case {
	return Case{
		Name: "post-hooks-lifo",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-post-hooks-lifo",
				JobName: "post-hooks-lifo",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "step1", Run: "echo step1-ran",
						Post: &api.PostStep{Run: "echo post-1 >> \"$POSTHOOK_MARKER_FILE\""},
					}},
					{Step: &api.ClaimStep{
						Index: 1, StageIndex: 1, Name: "step2", Run: "echo step2-ran",
						Post: &api.PostStep{Run: "echo post-2 >> \"$POSTHOOK_MARKER_FILE\""},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"step1": "Succeeded",
				"step2": "Succeeded",
			},
			RunFinished: "Succeeded",
		},
	}
}

// 6. matrix-variants: a single step with a 2-value matrix dimension expands
// into 2 variants, each succeeding independently. Asserted set-wise (map
// comparison) rather than by sequence, since the host may run matrix
// variants concurrently (runParallel) while the k8s agent runs them
// sequentially — both are valid expansions of the same DAG, order is not
// part of the contract here.
func matrixVariants() Case {
	return Case{
		Name: "matrix-variants",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-matrix-variants",
				JobName: "matrix-variants",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "build", Run: "echo building-{{ .Matrix.version }}",
						Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
							{Name: "version", Source: api.ClaimForeachSource{Literal: []string{"a", "b"}}},
						}},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"build@a": "Succeeded",
				"build@b": "Succeeded",
			},
			RunFinished: "Succeeded",
		},
	}
}

// 7. secrets-resolve-and-mask: a step references {{ .Secrets.TOKEN }}; the
// raw secret value must reach the script (run succeeds) but must NEVER
// appear in any shipped log line — the masker (internal/secrets.Masker,
// replacement "***", see masker.go) must replace it before the line reaches
// the controller.
func secretsResolveAndMask() Case {
	return Case{
		Name: "secrets-resolve-and-mask",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:         "run-secrets-resolve-and-mask",
				JobName:       "secrets-resolve-and-mask",
				Native:        true,
				SecretsNeeded: []string{"TOKEN"},
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "leaky", Run: "echo tok={{ .Secrets.TOKEN }}"}},
				},
			}
		},
		Secrets: map[string]string{"TOKEN": "s3cr3t-value"},
		Expect: Expectation{
			StepStatus:        map[string]string{"leaky": "Succeeded"},
			RunFinished:       "Succeeded",
			LogMustNotContain: []string{"s3cr3t-value"},
			LogMustContain: []LogLine{
				// The masker replaces the entire matched secret token with the
				// literal "***" (see internal/secrets/masker.go: Mask
				// replaces each registered pattern with "***"), so the shipped
				// line reads "tok=***".
				{Step: "leaky", Stream: "stdout", Substring: "tok=***"},
			},
		},
	}
}

// 8. step-timeout-fails: a step with a ~1.2s timeout runs `sleep 10`, which
// must be interrupted and reported Failed well before the sleep would
// naturally complete; the run finishes Failed. The driver (not this data
// file) additionally asserts wall-clock duration < 8s around the
// executeRun/orchestrate call.
func stepTimeoutFails() Case {
	return Case{
		Name: "step-timeout-fails",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-step-timeout-fails",
				JobName: "step-timeout-fails",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "slow", Run: "sleep 10", TimeoutMinutes: 0.02}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"slow": "Failed"},
			RunFinished: "Failed",
		},
	}
}

// 9. stdout-outputs: a step captures `{{ .Stdout }}` into an output key; the
// recorded SetStepOutputs value must contain the printed text ("hello").
// Substring (not exact) match, since captured stdout may carry trailing
// whitespace/newlines the template preserves verbatim.
func stdoutOutputs() Case {
	return Case{
		Name: "stdout-outputs",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-stdout-outputs",
				JobName: "stdout-outputs",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "printer", Run: "printf hello",
						Outputs: map[string]string{"val": "{{ .Stdout }}"},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"printer": "Succeeded"},
			RunFinished: "Succeeded",
			Outputs: map[string]map[string]string{
				"printer": {"val": "hello"},
			},
		},
	}
}

// 10. call-succeeds-with-link: a `call:` step launches a child run; the fake
// controller's CreateRun returns a fixed child id, GetRun reports it
// Succeeded, GetRunOutputs returns empty. The step must succeed and its
// terminal StepReport must carry ChildRunID == the fixed id (both agents
// share ExecuteCallStep/callstep.go for this, so they cannot diverge on the
// wire contract — this case pins that shared behavior from both call sites).
func callSucceedsWithLink() Case {
	const childRunID = "child-run-123"
	return Case{
		Name: "call-succeeds-with-link",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-call-succeeds-with-link",
				JobName: "call-succeeds-with-link",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "callChild",
						Call: &api.ClaimCallStep{Job: "child-job"},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"callChild": "Succeeded"},
			RunFinished: "Succeeded",
		},
	}
}

// ChildRunIDFixture is the fixed child run id both drivers' fake CreateRun
// must return for the call-succeeds-with-link case (exported so both driver
// test files can wire their fake CreateRun/GetRun endpoints to the same
// constant without duplicating a magic string).
const ChildRunIDFixture = "child-run-123"

// 11. cache-empty-key-skips: a cache step whose `path` template expands
// SUCCESSFULLY to an empty string (Params.novalue == "") must not fail the
// step or the run — per the approved spec, template expansion succeeding but
// yielding an empty key/path is warn+skip (cache operation skipped), not a
// hard failure, on BOTH agents. k8s already implements this (see
// internal/k8sagent/agent.go's empty-key/empty-path branches); this case
// pins the host agent to the same behavior. Pre-fix, the host agent's
// executeCacheStep hard-failed the step when the expanded path was empty
// (internal/agent/agent.go: `if cachePath == "" { return fmt.Errorf(...) }`),
// which is the actual pre-fix drift this case targets — a fixed non-empty
// literal path would not exercise that branch. A second step then runs to
// confirm the pipeline continues normally past the cache step.
func cacheEmptyKeySkips() Case {
	return Case{
		Name: "cache-empty-key-skips",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-cache-empty-key-skips",
				JobName: "cache-empty-key-skips",
				Native:  true,
				Params:  map[string]string{"novalue": ""},
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "cacheit",
						Cache: &dsl.CacheStep{Key: "some-key", Path: "{{ .Params.novalue }}"},
					}},
					{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "after", Run: "echo after-cache"}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"cacheit": "Succeeded",
				"after":   "Succeeded",
			},
			RunFinished: "Succeeded",
			LogMustContain: []LogLine{
				{Step: "after", Stream: "stdout", Substring: "after-cache"},
			},
		},
	}
}

// 12. matrix-structural-error-aborts: a step whose matrix dimension carries a
// malformed template expression fails EXPANSION (not execution). The shared
// RunPipeline contract — established on the host and adopted by the k8s agent
// in the shared-orchestrator refactor (TODO #44 stage 2, task 5) — is that a
// structural expansion error aborts ALL remaining steps/stages of that
// pipeline immediately (the pre-refactor k8s loop instead skipped the broken
// step and kept going). The later step's marker must therefore never be
// executed or shipped, and the run must finish Failed.
func matrixStructuralErrorAborts() Case {
	return Case{
		Name: "matrix-structural-error-aborts",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-matrix-structural-error",
				JobName: "matrix-structural-error",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "broken",
						Run: "echo broken-ran",
						Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
							// Unclosed template action: EvalForeachSource fails to
							// parse it, so ExpandMatrixStep returns an error before
							// any variant exists.
							{Name: "v", Source: api.ClaimForeachSource{Expr: "{{ .Params.envs"}},
						}},
					}},
					{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "later", Run: "echo never-ran-marker"}},
				},
			}
		},
		Expect: Expectation{
			RunFinished: "Failed",
			// Neither the broken step's body nor anything after it may run.
			LogMustNotContain: []string{"broken-ran", "never-ran-marker"},
		},
	}
}

// 13. isolated dispatch: this is the one case that deliberately leaves
// Native unset (Native == false), so BOTH backends run it through the
// isolated/job-container path rather than the native host-process path. It
// proves the two backends dispatch identically: a default step (no
// container:) lands in the primary "job" container, while a `container: X`
// step lands in the named container X, and each step's stdout still flows
// through the log pipeline. The observable log/status contract lives here in
// the shared Expectation; each driver additionally asserts its own dispatch
// TARGET (host: the exec'd claim-pod container handle; k8s: the exec'd
// container name) in its test file, since the concrete dispatch surface
// differs per backend even though the semantics are identical.
func isolatedDispatch() Case {
	return Case{
		Name: "isolated dispatch: default step hits the job container, container: hits the named one",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID: "run-isolated", JobName: "isolated-job",
				PodTemplate: &dsl.JobPodTemplate{Spec: map[string]any{
					"containers": []any{
						map[string]any{"name": "tools", "image": "busybox"},
					},
				}},
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "main",
						Run: "echo from-primary"}},
					{Step: &api.ClaimStep{Index: 1, StageIndex: 1, Name: "side",
						Container: "tools", Run: "echo from-tools"}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"main": "Succeeded", "side": "Succeeded"},
			RunFinished: "Succeeded",
			LogMustContain: []LogLine{
				{Step: "main", Stream: "stdout", Substring: "from-primary"},
				{Step: "side", Stream: "stdout", Substring: "from-tools"},
			},
		},
	}
}

// 14. parallelGroupMembersAllSucceed pins the behaviour that must not diverge
// once the k8s backend reports Concurrent: every member of a parallel: group
// runs and reports its own terminal status, on both backends.
//
// It deliberately asserts nothing about ORDER or timing. Both backends now
// run members concurrently, so any assertion about which finished first would
// be a flaky test wearing a parity check's clothes. Each member writes to a
// distinct path so the case says nothing about workspace contention either —
// that is a property of the DSL contract, not of backend parity.
func parallelGroupMembersAllSucceed() Case {
	return Case{
		Name: "parallel-group-members-all-succeed",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-parallel-group-members",
				JobName: "parallel-group-members",
				Native:  true,
				Stages: []api.ClaimStage{
					{Parallel: []api.ClaimStep{
						{Index: 0, StageIndex: 0, Name: "alpha", Run: "echo alpha > alpha.txt"},
						{Index: 1, StageIndex: 0, Name: "beta", Run: "echo beta > beta.txt"},
						{Index: 2, StageIndex: 0, Name: "gamma", Run: "echo gamma > gamma.txt"},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"alpha": "Succeeded",
				"beta":  "Succeeded",
				"gamma": "Succeeded",
			},
			RunFinished: "Succeeded",
		},
	}
}

// 15. finally-post-hook-runs: a step inside `finally:` declares a `post:`
// hook, and the main DAG has already failed — the situation `finally:` exists
// for. Both hooks must actually RUN, and in LIFO order within the finally
// block (cleanup2's post before cleanup1's).
//
// Regression guard: RunClaim used to drain the post-hook stack exactly once,
// between the main DAG and `finally`, and never again. A hook a finally step
// registered therefore landed on a stack nobody popped and was silently
// dropped — no step status, no run status, and no log line said so. RunClaim
// now drains a second time after the finally pipeline (see drainHooks in
// internal/agent/orchestrator.go). Both agents share that one loop, so this
// case pins the fix on both backends at once.
//
// Observation mechanism, per driver (the same split as post-hooks-lifo, and
// for the same reason — the k8s driver's parityK8sBackend.RunPostHook is a
// fake that records invocation order without executing the script, so a
// hook's own output never reaches the shipped logs for it): the shared
// Expectation below asserts only step/run OUTCOMES, and each driver
// additionally asserts that both post hooks were invoked, in LIFO order, via
// its own recorder (host: the $POSTHOOK_MARKER_FILE append order; k8s: the
// fake's postOrder). Nothing here asserts on timing or duration.
func finallyPostHookRuns() Case {
	return Case{
		Name: "finally-post-hook-runs",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-finally-post-hook-runs",
				JobName: "finally-post-hook-runs",
				Native:  true,
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "boom", Run: "exit 1"}},
				},
				Finally: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 1, StageIndex: 0, Name: "cleanup1", Run: "echo cleanup1-ran",
						Post: &api.PostStep{Run: "echo finally-post-1 >> \"$POSTHOOK_MARKER_FILE\""},
					}},
					{Step: &api.ClaimStep{
						Index: 2, StageIndex: 1, Name: "cleanup2", Run: "echo cleanup2-ran",
						Post: &api.PostStep{Run: "echo finally-post-2 >> \"$POSTHOOK_MARKER_FILE\""},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"boom":     "Failed",
				"cleanup1": "Succeeded",
				"cleanup2": "Succeeded",
			},
			RunFinished: "Failed",
			LogMustContain: []LogLine{
				{Step: "cleanup1", Stream: "stdout", Substring: "cleanup1-ran"},
				{Step: "cleanup2", Stream: "stdout", Substring: "cleanup2-ran"},
			},
		},
	}
}

// FinallyPostHookScripts are finally-post-hook-runs' two post: hook scripts
// in the LIFO order they must be invoked (cleanup2's first). Exported so both
// drivers assert the same sequence against their own recorder instead of each
// hard-coding a copy; the host driver matches on the marker token each script
// echoes, the k8s driver on the whole script string its fake recorded.
var FinallyPostHookScripts = []string{
	`echo finally-post-2 >> "$POSTHOOK_MARKER_FILE"`,
	`echo finally-post-1 >> "$POSTHOOK_MARKER_FILE"`,
}

// FinallyPostHookMarkers are the tokens FinallyPostHookScripts append to
// $POSTHOOK_MARKER_FILE, in the same LIFO order.
var FinallyPostHookMarkers = []string{"finally-post-2", "finally-post-1"}

// 16. finally-output-promoted: an output DECLARED by the job
// (spec.params.outputs, carried as ClaimResponse.JobOutputs) and SET by a
// `finally:` step must be promoted to the RUN's outputs, not just the step's.
//
// RunClaim's job-output promotion loop used to iterate c.Stages only, so a
// value a teardown step published landed in SetStepOutputs, the run finished
// Succeeded, and SetRunOutputs never carried it — a parent `call:` step read
// nothing back. Both agents share that one loop, so the defect and its fix are
// backend-independent and belong here.
//
// Asserted on outcomes only: the promoted run-output value, the two step
// statuses, and the run status. Nothing about ordering or timing — the
// ordering (promotion happens after the finally pipeline) was already correct;
// only the scan set was wrong.
func finallyOutputPromoted() Case {
	return Case{
		Name: "finally-output-promoted",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:      "run-finally-output-promoted",
				JobName:    "finally-output-promoted",
				Native:     true,
				JobOutputs: []string{"report_url"},
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{Index: 0, StageIndex: 0, Name: "build", Run: "echo build-ran"}},
				},
				Finally: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 1, StageIndex: 0, Name: "publish", Run: "echo publish-ran",
						// A literal rather than a {{ .Stdout }} template, so
						// the case asserts promotion and nothing about how
						// each driver captures stdout.
						Outputs: map[string]string{"report_url": "https://reports.example/parity"},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus: map[string]string{
				"build":   "Succeeded",
				"publish": "Succeeded",
			},
			RunFinished: "Succeeded",
			RunOutputs:  map[string]string{"report_url": "https://reports.example/parity"},
		},
	}
}

// 17. vars-reach-step-identically: Vars must reach a step identically on both
// backends. This case is the guard on the design's central property: the
// merge happens in the shared orchestrator, above the ExecBackend seam, so
// neither backend knows variables exist. If a future change moves any of it
// below the seam, this is what fails.
//
// api.ClaimResponse.Vars already carries the MERGED result (a global Vars
// manifest overlaid by the job's spec.vars -- merged once at claim assembly;
// see ClaimResponse.Vars's doc comment). REGISTRY here is set to the value
// that merge produces when the job's spec.vars overrides a global manifest
// entry of the same key, so this claim starts from exactly the map
// production hands a step; the merge itself (and step env: beating both, the
// third precedence rung) is covered directly by
// TestBuildClaimResponse_VarsPrecedence and TestOrchestrator_VarsPrecedence
// (internal/agent). This case's job is only to prove that map reaches a step
// identically on both backends, through BOTH delivery routes -- the shell
// environment and {{ .Vars.KEY }} template expansion -- so a route left
// unexercised here would leave half the delivery path unguarded.
//
// Both values are captured as step outputs (not asserted via exit code or
// log line alone) so a regression that delivers an empty/garbled value still
// fails loudly even if the step's own exit code stays 0.
func varsReachStepIdentically() Case {
	return Case{
		Name: "vars-reach-step-identically",
		Claim: func() api.ClaimResponse {
			return api.ClaimResponse{
				RunID:   "run-vars-reach-step-identically",
				JobName: "vars-reach-step-identically",
				Native:  true,
				Vars: map[string]string{
					// Present only via the (simulated) global manifest.
					"APP_NAME": "shipper",
					// The merged value after a job var of the same key
					// overrides a global manifest default -- the interesting
					// precedence half, per the merge's own doc comment.
					"REGISTRY": "ghcr.io/from-job",
				},
				Stages: []api.ClaimStage{
					{Step: &api.ClaimStep{
						Index: 0, StageIndex: 0, Name: "varsstep",
						Run: `echo "env=[$APP_NAME] tpl=[{{ .Vars.REGISTRY }}]"`,
						Outputs: map[string]string{
							"env": "{{ .Stdout }}",
							"tpl": "{{ .Stdout }}",
						},
					}},
				},
			}
		},
		Expect: Expectation{
			StepStatus:  map[string]string{"varsstep": "Succeeded"},
			RunFinished: "Succeeded",
			Outputs: map[string]map[string]string{
				"varsstep": {
					"env": "env=[shipper]",
					"tpl": "tpl=[ghcr.io/from-job]",
				},
			},
		},
	}
}
