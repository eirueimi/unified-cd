package agent

// Secret scope of every journal payload type (see JournalPayload). Each method
// lists only the strings that are replayed as data and derive from job
// templates or step outputs. Everything else in the payload is agent-generated
// (clocks, deadlines, exec keys, ids, counters), static job-definition text, or
// a display-only diagnostic that is masked where it is produced.
//
// To add a payload type: implement JournalSecretStrings, and return every
// string a template or a step output can reach. Returning nil is a statement
// that none can, so say why in a comment.

var (
	_ JournalPayload = runStart{}
	_ JournalPayload = runCancel{}
	_ JournalPayload = ifOutcome{}
	_ JournalPayload = stepStartRec{}
	_ JournalPayload = attemptIntent{}
	_ JournalPayload = attemptResult{}
	_ JournalPayload = backoffRec{}
	_ JournalPayload = outputsRec{}
	_ JournalPayload = approvalIntent{}
	_ JournalPayload = approvalRec{}
	_ JournalPayload = callRec{}
	_ JournalPayload = effectDone{}
	_ JournalPayload = regRec{}
	_ JournalPayload = drainEnter{}
	_ JournalPayload = hookRec{}
	_ JournalPayload = finallyEnter{}
	_ JournalPayload = closeEnter{}
	_ JournalPayload = reportRec{}
	_ JournalPayload = cacheRec{}
	_ JournalPayload = matrixVariants(nil)
)

// Clocks, deadlines, counters and booleans only.
func (runStart) JournalSecretStrings() []string      { return nil }
func (runCancel) JournalSecretStrings() []string     { return nil }
func (stepStartRec) JournalSecretStrings() []string  { return nil }
func (attemptIntent) JournalSecretStrings() []string { return nil }
func (backoffRec) JournalSecretStrings() []string    { return nil }
func (approvalIntent) JournalSecretStrings() []string {
	return nil
}
func (approvalRec) JournalSecretStrings() []string { return nil }
func (regRec) JournalSecretStrings() []string      { return nil }
func (drainEnter) JournalSecretStrings() []string  { return nil }
func (closeEnter) JournalSecretStrings() []string  { return nil }
func (effectDone) JournalSecretStrings() []string  { return nil }

// A fixed status word.
func (reportRec) JournalSecretStrings() []string { return nil }

// A controller-generated child run id and a status word.
func (callRec) JournalSecretStrings() []string { return nil }

// The output key names are static job-definition text (the claim row stores
// them); the values are never journaled and secret-bearing outputs are not sent.
func (outputsRec) JournalSecretStrings() []string { return nil }

// ExitCode, the error class, a clock and an exec key. ErrMsg is a diagnostic,
// masked with the run masker where it is produced.
func (attemptResult) JournalSecretStrings() []string { return nil }

// Err is a diagnostic masked where it is produced.
func (hookRec) JournalSecretStrings() []string { return nil }

// Err and Warnings are diagnostics masked where they are produced.
func (ifOutcome) JournalSecretStrings() []string { return nil }

// Flags, a duration, a clock and the failed steps (static step names, a
// matrix key built from variants that were already checked, exit codes, clocks).
func (finallyEnter) JournalSecretStrings() []string { return nil }

// The expanded cache key and path: templates may interpolate secrets or
// secret-bearing step outputs.
func (r cacheRec) JournalSecretStrings() []string { return []string{r.Key, r.Path} }
