package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/secrets"
)

// JournalTransport appends entries to a durable run's journal. Errors are
// classified by the Journal: *HTTPError (403 or 409 = ownership lost, 401 =
// this agent's identity refused, so the run is left for takeover, 408 and 429
// = retried honouring Retry-After, other 4xx = rejected, 5xx = retried),
// ErrRunAlreadyFinalized, anything else is treated as a network error and
// retried.
type JournalTransport interface {
	AppendJournal(ctx context.Context, runID string, epoch int, entries []api.JournalEntry) error
}

type clientJournalTransport struct {
	c       *Client
	agentID string
}

// NewClientJournalTransport adapts the controller client to a JournalTransport.
func NewClientJournalTransport(c *Client, agentID string) JournalTransport {
	return &clientJournalTransport{c: c, agentID: agentID}
}

func (t *clientJournalTransport) AppendJournal(ctx context.Context, runID string, epoch int, entries []api.JournalEntry) error {
	return t.c.AppendJournal(ctx, t.agentID, runID, api.JournalAppendRequest{ClaimEpoch: epoch, Entries: entries})
}

// ReplayPolicy says what to do with an intent row that has no result row.
type ReplayPolicy int

const (
	// ReplayRerun calls fn again, passing the recorded intent as prior.
	ReplayRerun ReplayPolicy = iota
	// ReplayResume calls fn with the recorded intent so it can resume the
	// effect (for example attach to an execution already started).
	ReplayResume
	// ReplayFail returns *UnprovableEffectError without calling fn.
	ReplayFail
)

var (
	// ErrRunTakenOver means the controller no longer lets this agent journal
	// the run (HTTP 403 or 409): another agent took it over. Callers stop quietly
	// without failing the run or deleting its pod.
	ErrRunTakenOver = errors.New("run was taken over by another agent")
	// ErrJournalAbandoned means the journal's lifecycle ended; no result row
	// was written for the call that returned it.
	ErrJournalAbandoned = errors.New("journal abandoned: agent is stopping")
	// ErrStepDirMissing means a detached step's directory is gone from the pod
	// (consumed by the detached-exec code).
	ErrStepDirMissing = errors.New("detached step directory is missing")
)

// UnprovableEffectError is returned under ReplayFail when an intent has no
// result: whether the effect happened cannot be proved.
type UnprovableEffectError struct{ Key string }

func (e *UnprovableEffectError) Error() string {
	return fmt.Sprintf("journal key %q: effect started but its outcome was not recorded", e.Key)
}

// ReplayedError is the error recorded by a previous execution of a call.
type ReplayedError struct{ Msg string }

func (e *ReplayedError) Error() string { return e.Msg }

// JournalRejectedError is a permanent controller rejection of an append
// (4xx other than 403 and 409).
type JournalRejectedError struct {
	Key    string
	Status int
}

func (e *JournalRejectedError) Error() string {
	return fmt.Sprintf("journal append for key %q rejected by controller (http %d)", e.Key, e.Status)
}

// JournalSecretError is returned when a payload about to be journaled contains a
// secret value of the run. Nothing was appended. It is a permanent fault of the
// run (the job's templates put a secret into a journaled value), not an
// ownership problem, so the run fails instead of being left for takeover. The
// error text never contains the secret.
type JournalSecretError struct {
	Key  string
	Kind string
}

func (e *JournalSecretError) Error() string {
	what := "a journaled value contains"
	fix := "remove the secret from it"
	switch e.Kind {
	case "cache-restore":
		what = "cache key or path contains"
		fix = "do not use {{ .Secrets.* }} or a secret-bearing step output in cache: key: or path:"
	case "matrix":
		what = "matrix values contain"
		fix = "do not derive matrix values from secrets or secret-bearing step outputs"
	}
	return fmt.Sprintf("%s a secret value; durable runs cannot store secret values in the run journal (journal key %q; %s)",
		what, e.Key, fix)
}

// JournalPayload is implemented by every journal payload type the agent
// writes. JournalSecretStrings returns the strings of the value that are
// replayed as data AND derive from job templates or step outputs (a cache key,
// matrix values): only those can carry a secret, so only those are checked
// against the run's secret masker. Agent-generated fields (timestamps,
// deadlines, exec keys, pod names and UIDs, ids, counters) and static
// job-definition text (step and output names, which the claim row already
// stores) are never returned: a short or numeric secret would otherwise match a
// timestamp or a hash and fail runs at random. Free-text diagnostics (error
// messages) are not returned either; they are masked with the run masker where
// they are produced and in JournalDo, never refused.
//
// A new payload type whose value comes from a template MUST return it here. A
// payload type that does not implement the interface (including a type from a
// test) is checked in full, so forgetting the method fails closed.
type JournalPayload interface {
	JournalSecretStrings() []string
}

// secretScope says which strings of a payload the secret check covers.
type secretScope struct {
	strs []string
	full bool
}

func scopeOf(v any) secretScope {
	if v == nil {
		return secretScope{}
	}
	if p, ok := v.(JournalPayload); ok {
		return secretScope{strs: p.JournalSecretStrings()}
	}
	return secretScope{full: true}
}

// maskDiagnostic masks a free-text diagnostic with the run masker.
func (j *Journal) maskDiagnostic(s string) string {
	if m := j.masker.Load(); m != nil {
		return m.Mask(s)
	}
	return s
}

// isJournalFault reports whether err is a permanent journal problem that must
// fail the run: a controller rejection or a refused secret value.
func isJournalFault(err error) bool {
	var rejected *JournalRejectedError
	var secret *JournalSecretError
	return errors.As(err, &rejected) || errors.As(err, &secret)
}

// withStepName prefixes a refused-secret error with the step it came from.
func withStepName(err error, name string) error {
	var secret *JournalSecretError
	if errors.As(err, &secret) {
		return fmt.Errorf("step %q: %w", name, err)
	}
	return err
}

const (
	kindResult   = "result"
	kindReg      = "reg"
	claimKey     = "claim"
	resultSuffix = "#r"
)

type resultRow struct {
	Value json.RawMessage `json:"value"`
	Error string          `json:"error"`
}

type intentRow struct {
	Intent json.RawMessage `json:"intent"`
}

// Journal records and replays a durable run's decisions. A nil *Journal means
// journaling is off (host agent): every method is a safe no-op.
type Journal struct {
	t         JournalTransport
	runID     string
	epoch     int
	lifecycle context.Context

	// mu serializes appends and guards the maps and counters below.
	mu         sync.Mutex
	lastSeq    int64
	regSeq     int64
	plain      map[string]json.RawMessage // rows other than results: intents and record values
	results    map[string]resultRow       // by journaled key (without the "#r" suffix)
	claim      *api.ClaimResponse
	logOffsets map[string]int64

	// masker holds the run's secret masker once the secrets are fetched. Rows
	// appended before that (run/start, run/pod-ready, run/workspace-cleared,
	// an early close/enter) cannot contain a secret value by construction:
	// they are built from the claim (the controller never holds secret values;
	// the claim row is stored without them) and from agent-generated values
	// (clocks, pod names and UIDs). Every row after SetMasker is checked.
	masker atomic.Pointer[secrets.Masker]

	disabled atomic.Bool
	lost     atomic.Bool
	lostCh   chan struct{}

	stopMu    sync.Mutex
	stopFired bool
	onStop    []func()
}

// NewJournal builds a journal over the entries already recorded for the run
// (nil for a fresh claim: the controller already wrote seq 0, the claim row,
// so appending starts at seq 1). lifecycle ends when the agent stops.
func NewJournal(t JournalTransport, runID string, epoch int, entries []api.JournalEntry, logOffsets map[string]int64, lifecycle context.Context) *Journal {
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	j := &Journal{
		t: t, runID: runID, epoch: epoch, lifecycle: lifecycle,
		plain: map[string]json.RawMessage{}, results: map[string]resultRow{},
		logOffsets: logOffsets, lostCh: make(chan struct{}),
	}
	for _, e := range entries {
		if e.Seq > j.lastSeq {
			j.lastSeq = e.Seq
		}
		switch {
		case e.Kind == kindResult && len(e.Key) > len(resultSuffix) && e.Key[len(e.Key)-len(resultSuffix):] == resultSuffix:
			var r resultRow
			if json.Unmarshal(e.Payload, &r) == nil {
				j.results[e.Key[:len(e.Key)-len(resultSuffix)]] = r
			}
		default:
			j.plain[e.Key] = e.Payload
			if e.Key == claimKey {
				var c api.ClaimResponse
				if json.Unmarshal(e.Payload, &c) == nil {
					j.claim = &c
				}
			}
			if e.Kind == kindReg {
				var reg struct {
					Seq int64 `json:"seq"`
				}
				if json.Unmarshal(e.Payload, &reg) == nil && reg.Seq > j.regSeq {
					j.regSeq = reg.Seq
				}
			}
		}
	}
	context.AfterFunc(lifecycle, j.fireStop)
	return j
}

// SetMasker installs the run's secret masker; from then on an append whose
// payload contains a secret value is refused with *JournalSecretError. It is
// called as soon as the masker exists, before any step runs.
func (j *Journal) SetMasker(m *secrets.Masker) {
	if j == nil || m == nil {
		return
	}
	j.masker.Store(m)
}

// containsSecret reports whether any decoded string (value or object key) in
// the JSON payload contains a secret value. Decoded strings are checked, not the
// marshalled bytes: a secret with quotes, backslashes, angle brackets,
// ampersands, control characters or non-ASCII text is escaped in the bytes.
func containsSecret(m *secrets.Masker, raw []byte) bool {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return m.Detects(string(raw))
	}
	var walk func(any) bool
	walk = func(x any) bool {
		switch t := x.(type) {
		case string:
			return m.Detects(t)
		case []any:
			for _, e := range t {
				if walk(e) {
					return true
				}
			}
		case map[string]any:
			for k, e := range t {
				if m.Detects(k) || walk(e) {
					return true
				}
			}
		}
		return false
	}
	return walk(v)
}

// Enabled reports whether this journal records (false for nil and once the
// controller reported the run finalized).
func (j *Journal) Enabled() bool { return j != nil && !j.disabled.Load() }

// Epoch is the claim epoch appends echo.
func (j *Journal) Epoch() int {
	if j == nil {
		return 0
	}
	return j.epoch
}

// Claim returns the claim recorded as journal row "claim", if present.
func (j *Journal) Claim() (api.ClaimResponse, bool) {
	if j == nil || j.claim == nil {
		return api.ClaimResponse{}, false
	}
	return *j.claim, true
}

// HasResult reports whether key has a recorded result.
func (j *Journal) HasResult(key string) bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.results[key]
	return ok
}

// RecordedExecKey returns the exec key journaled in the intent of key (an
// attempt or hook), whether or not the attempt already has a result. ok is
// false when no intent with a key is recorded (or the journal is disabled).
func (j *Journal) RecordedExecKey(key string) (string, bool) {
	if !j.Enabled() {
		return "", false
	}
	j.mu.Lock()
	raw, ok := j.plain[key]
	j.mu.Unlock()
	if !ok {
		return "", false
	}
	var ir intentRow
	if json.Unmarshal(raw, &ir) != nil {
		return "", false
	}
	var in attemptIntent
	if json.Unmarshal(ir.Intent, &in) != nil || in.ExecKey == "" {
		return "", false
	}
	return in.ExecKey, true
}

// Lookup returns the recorded value for key: the value of a JournalDo result
// or the payload of a JournalRecord row.
func (j *Journal) Lookup(key string) (json.RawMessage, bool) {
	if j == nil {
		return nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if r, ok := j.results[key]; ok {
		return r.Value, true
	}
	if p, ok := j.plain[key]; ok {
		return p, true
	}
	return nil, false
}

// LogOffsets returns the accepted log offsets of an execution.
func (j *Journal) LogOffsets(execKey string) LogOffsets {
	if j == nil {
		return LogOffsets{}
	}
	return LogOffsets{
		Stdout: j.logOffsets[StepExec{Key: execKey}.StreamKey("stdout")],
		Stderr: j.logOffsets[StepExec{Key: execKey}.StreamKey("stderr")],
	}
}

// MarkLost records that this agent no longer owns the run and runs the OnStop
// callbacks.
func (j *Journal) MarkLost() {
	if j == nil {
		return
	}
	if j.lost.CompareAndSwap(false, true) {
		close(j.lostCh)
	}
	j.fireStop()
}

// Lost reports whether ownership was lost.
func (j *Journal) Lost() bool { return j != nil && j.lost.Load() }

// Stopped reports Lost() or the lifecycle having ended.
func (j *Journal) Stopped() bool {
	return j != nil && (j.lost.Load() || j.lifecycle.Err() != nil)
}

// OnStop registers fn to run once when the journal stops (ownership lost or
// lifecycle ended); if it already stopped, fn runs immediately.
func (j *Journal) OnStop(fn func()) {
	if j == nil {
		return
	}
	j.stopMu.Lock()
	if j.stopFired {
		j.stopMu.Unlock()
		fn()
		return
	}
	j.onStop = append(j.onStop, fn)
	j.stopMu.Unlock()
}

func (j *Journal) fireStop() {
	j.stopMu.Lock()
	if j.stopFired {
		j.stopMu.Unlock()
		return
	}
	j.stopFired = true
	fns := j.onStop
	j.onStop = nil
	j.stopMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// NextRegSeq returns the next registration sequence number (continuing after
// the highest replayed "reg" row). Callers record it with kind "reg".
func (j *Journal) NextRegSeq() int64 {
	if j == nil {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.regSeq++
	return j.regSeq
}

// stopErr is the error for a stopped journal, or nil.
func (j *Journal) stopErr() error {
	if j.lost.Load() {
		return ErrRunTakenOver
	}
	if j.lifecycle.Err() != nil {
		return ErrJournalAbandoned
	}
	return nil
}

// append writes one row with the next seq. It holds the mutex across retries so
// seqs stay contiguous, and updates the in-memory view on success. A
// non-nil return of ErrRunAlreadyFinalized has already disabled the journal.
func (j *Journal) append(ctx context.Context, key, kind string, payload any, scope secretScope, apply func()) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("journal key %q: marshal payload: %w", key, err)
	}
	if m := j.masker.Load(); m != nil && scope.refuses(m, raw) {
		return &JournalSecretError{Key: key, Kind: journalBaseKind(key, kind)}
	}
	err = j.appendSerialized(ctx, key, kind, raw, apply)
	if errors.Is(err, ErrRunTakenOver) {
		// Outside the mutex: OnStop callbacks may call back into the journal.
		j.MarkLost()
	}
	return err
}

// refuses reports whether the payload holds a secret within the scope.
func (sc secretScope) refuses(m *secrets.Masker, raw []byte) bool {
	if sc.full {
		return containsSecret(m, raw)
	}
	for _, s := range sc.strs {
		if m.Detects(s) {
			return true
		}
	}
	return false
}

// journalBaseKind names the kind of a row for error text: a result row
// ("<key>#r", kind "result") reports the kind of the key it belongs to, which
// is the last path element of the key.
func journalBaseKind(key, kind string) string {
	if kind != kindResult {
		return kind
	}
	base := strings.TrimSuffix(key, resultSuffix)
	if i := strings.LastIndex(base, "/"); i >= 0 {
		return base[i+1:]
	}
	return base
}

func (j *Journal) appendSerialized(ctx context.Context, key, kind string, raw json.RawMessage, apply func()) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	// A caller's cancellation must not lose a decision made while cancelling
	// (finally phases); only the journal's own stop ends the retry.
	ctx = context.WithoutCancel(ctx)
	entry := api.JournalEntry{Seq: j.lastSeq + 1, Key: key, Kind: kind, Payload: raw}
	wait := RetryInitialWait
	for {
		if err := j.stopErr(); err != nil {
			return err
		}
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := j.t.AppendJournal(callCtx, j.runID, j.epoch, []api.JournalEntry{entry})
		cancel()
		if err == nil {
			j.lastSeq = entry.Seq
			apply()
			return nil
		}
		if errors.Is(err, ErrRunAlreadyFinalized) {
			j.disabled.Store(true)
			return ErrRunAlreadyFinalized
		}
		if errors.Is(err, ErrRunTakenOver) {
			return ErrRunTakenOver
		}
		var he *HTTPError
		sleep := wait
		if errors.As(err, &he) && he.StatusCode < 500 {
			switch he.StatusCode {
			case 403, 409:
				return ErrRunTakenOver
			case 401:
				// The controller no longer accepts this agent's identity
				// (the transport already retried with a fresh credential).
				// That is agent loss, not a fault of the run (Ruling T16a):
				// leave it for takeover instead of failing it.
				slog.Warn("controller refused the agent's credentials on a journal append; leaving the run for takeover", "runId", j.runID, "key", key)
				return ErrRunTakenOver
			case 408, 429:
				// A timing-out or rate-limiting proxy: transient. Honour
				// Retry-After, bounded by the usual maximum wait.
				if he.RetryAfter > sleep {
					sleep = min(he.RetryAfter, RetryMaxWait)
				}
			default:
				return &JournalRejectedError{Key: key, Status: he.StatusCode}
			}
		}
		slog.Warn("journal append failed; retrying", "runId", j.runID, "key", key, "error", err, "nextWait", sleep)
		select {
		case <-j.lifecycle.Done():
		case <-j.lostCh:
		case <-time.After(sleep):
		}
		if wait < RetryMaxWait {
			wait *= 2
		}
	}
}

// JournalDo runs fn once per key across agent restarts. Replayed results are
// returned without calling fn; otherwise an intent row is appended, fn runs and
// a result row follows. The bool is true when the value was computed now and
// false when replayed. With a nil or disabled journal fn runs directly.
//
// If the journal stops while fn runs, no result row is written and
// ErrJournalAbandoned (or ErrRunTakenOver) is returned: the outcome belongs to
// the agent that takes over.
func JournalDo[T any](ctx context.Context, j *Journal, key, kind string, policy ReplayPolicy, intent any,
	fn func(ctx context.Context, prior json.RawMessage) (T, error)) (T, bool, error) {
	var zero T
	if !j.Enabled() {
		v, err := fn(ctx, nil)
		return v, true, err
	}

	j.mu.Lock()
	res, haveRes := j.results[key]
	priorIntent, haveIntent := j.plain[key]
	j.mu.Unlock()

	if haveRes {
		if res.Error != "" {
			return zero, false, &ReplayedError{Msg: res.Error}
		}
		var v T
		if len(res.Value) > 0 {
			if err := json.Unmarshal(res.Value, &v); err != nil {
				return zero, false, fmt.Errorf("journal key %q: decode recorded value: %w", key, err)
			}
		}
		return v, false, nil
	}

	var prior json.RawMessage
	if haveIntent {
		if policy == ReplayFail {
			return zero, false, &UnprovableEffectError{Key: key}
		}
		var ir intentRow
		if json.Unmarshal(priorIntent, &ir) == nil {
			prior = ir.Intent
		}
	} else {
		err := j.append(ctx, key, kind, intentRow{Intent: mustRaw(intent)}, scopeOf(intent), func() {
			raw, _ := json.Marshal(intentRow{Intent: mustRaw(intent)})
			j.plain[key] = raw
		})
		if errors.Is(err, ErrRunAlreadyFinalized) {
			v, ferr := fn(ctx, nil)
			return v, true, ferr
		}
		if err != nil {
			return zero, false, err
		}
	}

	v, fnErr := fn(ctx, prior)

	if err := j.stopErr(); err != nil {
		return zero, false, err
	}
	// The error text is a display-only diagnostic: masked, never refused.
	rr := resultRow{Error: j.maskDiagnostic(errString(fnErr))}
	if raw, err := json.Marshal(v); err == nil {
		rr.Value = raw
	} else {
		return zero, false, fmt.Errorf("journal key %q: marshal value: %w", key, err)
	}
	err := j.append(ctx, key+resultSuffix, kindResult, rr, scopeOf(v), func() { j.results[key] = rr })
	if errors.Is(err, ErrRunAlreadyFinalized) {
		return v, true, fnErr
	}
	if err != nil {
		return zero, false, err
	}
	return v, true, fnErr
}

// JournalRecord records one value under key (a single row whose payload is the
// value) and replays it without calling compute.
func JournalRecord[T any](ctx context.Context, j *Journal, key, kind string, compute func() T) (T, error) {
	var zero T
	if !j.Enabled() {
		return compute(), nil
	}
	j.mu.Lock()
	raw, ok := j.plain[key]
	j.mu.Unlock()
	if ok {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return zero, fmt.Errorf("journal key %q: decode recorded value: %w", key, err)
		}
		return v, nil
	}
	v := compute()
	err := j.append(ctx, key, kind, v, scopeOf(v), func() {
		b, _ := json.Marshal(v)
		j.plain[key] = b
	})
	if errors.Is(err, ErrRunAlreadyFinalized) {
		return v, nil
	}
	if err != nil {
		return zero, err
	}
	return v, nil
}

func mustRaw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	if err.Error() == "" {
		return "error"
	}
	return err.Error()
}
