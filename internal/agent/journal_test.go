package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
)

type fakeJournalTransport struct {
	mu      sync.Mutex
	entries []api.JournalEntry
	errs    []error // consumed one per call; nil entry = success
	err     error   // returned on every call when set
	calls   int
}

func (f *fakeJournalTransport) AppendJournal(_ context.Context, _ string, _ int, es []api.JournalEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return f.err
	}
	if len(f.errs) > 0 {
		e := f.errs[0]
		f.errs = f.errs[1:]
		if e != nil {
			return e
		}
	}
	f.entries = append(f.entries, es...)
	return nil
}

func (f *fakeJournalTransport) snapshot() []api.JournalEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]api.JournalEntry(nil), f.entries...)
}

func newTestJournal(t *testing.T, ft *fakeJournalTransport, entries []api.JournalEntry) (*Journal, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewJournal(ft, "run1", 0, entries, nil, ctx), cancel
}

func double(_ context.Context, _ json.RawMessage) (int, error) { return 2, nil }

func TestJournalDo_NilJournalCallsFnDirectly(t *testing.T) {
	v, fresh, err := JournalDo(context.Background(), nil, "k", "step", ReplayRerun, nil, double)
	if err != nil || v != 2 || !fresh {
		t.Fatalf("got %v %v %v", v, fresh, err)
	}
}

func TestJournalDo_LiveAppendsIntentThenResult(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	v, fresh, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, map[string]int{"a": 1}, double)
	if err != nil || v != 2 || !fresh {
		t.Fatalf("got %v %v %v", v, fresh, err)
	}
	es := ft.snapshot()
	if len(es) != 2 || es[0].Seq != 1 || es[0].Key != "k" || es[0].Kind != "step" || es[1].Seq != 2 || es[1].Key != "k#r" || es[1].Kind != "result" {
		t.Fatalf("entries: %+v", es)
	}
	if string(es[0].Payload) != `{"intent":{"a":1}}` || string(es[1].Payload) != `{"value":2,"error":""}` {
		t.Fatalf("payloads: %s %s", es[0].Payload, es[1].Payload)
	}
	if !j.HasResult("k") {
		t.Fatal("HasResult false")
	}
	if raw, ok := j.Lookup("k"); !ok || string(raw) != "2" {
		t.Fatalf("lookup: %s %v", raw, ok)
	}
}

func recorded(key string, seq int64, intent string, value string, errMsg string) []api.JournalEntry {
	es := []api.JournalEntry{{Seq: seq, Key: key, Kind: "step", Payload: json.RawMessage(`{"intent":` + intent + `}`)}}
	if value != "" {
		es = append(es, api.JournalEntry{Seq: seq + 1, Key: key + "#r", Kind: "result",
			Payload: mustRaw(resultRow{Value: json.RawMessage(value), Error: errMsg})})
	}
	return es
}

func TestJournalDo_ReplayReturnsRecordedWithoutCallingFn(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, recorded("k", 1, "null", "7", ""))
	calls := 0
	v, fresh, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil,
		func(context.Context, json.RawMessage) (int, error) { calls++; return 2, nil })
	if err != nil || v != 7 || fresh || calls != 0 || len(ft.snapshot()) != 0 {
		t.Fatalf("got %v %v %v calls=%d", v, fresh, err, calls)
	}
}

func TestJournalDo_ReplayRecordedErrorReturnsReplayedError(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, recorded("k", 1, "null", "0", "boom"))
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	var re *ReplayedError
	if !errors.As(err, &re) || re.Msg != "boom" {
		t.Fatalf("err = %v", err)
	}
}

func TestJournalDo_IntentOnly(t *testing.T) {
	for _, p := range []ReplayPolicy{ReplayRerun, ReplayResume} {
		ft := &fakeJournalTransport{}
		j, _ := newTestJournal(t, ft, recorded("k", 1, `{"x":1}`, "", ""))
		var got json.RawMessage
		v, fresh, err := JournalDo(context.Background(), j, "k", "step", p, nil,
			func(_ context.Context, prior json.RawMessage) (int, error) { got = prior; return 5, nil })
		if err != nil || v != 5 || !fresh || string(got) != `{"x":1}` {
			t.Fatalf("policy %d: %v %v %v prior=%s", p, v, fresh, err, got)
		}
		es := ft.snapshot()
		if len(es) != 1 || es[0].Key != "k#r" || es[0].Seq != 2 {
			t.Fatalf("policy %d entries: %+v", p, es)
		}
	}
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, recorded("k", 1, "null", "", ""))
	calls := 0
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayFail, nil,
		func(context.Context, json.RawMessage) (int, error) { calls++; return 1, nil })
	var ue *UnprovableEffectError
	if !errors.As(err, &ue) || ue.Key != "k" || calls != 0 || len(ft.snapshot()) != 0 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

// Review focus: a result computed while the agent was being torn down must not
// be recorded, or the takeover agent would replay a result the dying agent
// produced only because it was cancelled.
func TestJournalDo_LifecycleCancelledRecordsNoResult(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, cancel := newTestJournal(t, ft, nil)
	v, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil,
		func(context.Context, json.RawMessage) (int, error) { cancel(); return 1, nil })
	if !errors.Is(err, ErrJournalAbandoned) {
		t.Fatalf("err = %v (v=%d)", err, v)
	}
	es := ft.snapshot()
	if len(es) != 1 || es[0].Key != "k" {
		t.Fatalf("entries: %+v", es)
	}
}

func TestJournalDo_Forbidden403MarksLostAndStops(t *testing.T) {
	ft := &fakeJournalTransport{err: &HTTPError{StatusCode: 403}}
	j, _ := newTestJournal(t, ft, nil)
	n := 0
	j.OnStop(func() { n++ })
	calls := 0
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil,
		func(context.Context, json.RawMessage) (int, error) { calls++; return 1, nil })
	if !errors.Is(err, ErrRunTakenOver) || !j.Lost() || !j.Stopped() || n != 1 || calls != 0 {
		t.Fatalf("err=%v lost=%v n=%d calls=%d", err, j.Lost(), n, calls)
	}
	j.MarkLost()
	if n != 1 {
		t.Fatalf("OnStop ran %d times", n)
	}
}

func TestJournalDo_OtherClientErrorsAreRejectedNotRetried(t *testing.T) {
	for _, status := range []int{400, 422} {
		ft := &fakeJournalTransport{err: &HTTPError{StatusCode: status}}
		j, _ := newTestJournal(t, ft, nil)
		_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
		var re *JournalRejectedError
		if !errors.As(err, &re) || re.Status != status || re.Key != "k" || ft.calls != 1 || j.Lost() {
			t.Fatalf("status %d: err=%v calls=%d", status, err, ft.calls)
		}
	}
}

func TestJournalDo_RetriesNetworkAnd5xxUntilSuccess(t *testing.T) {
	old := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = old })
	ft := &fakeJournalTransport{errs: []error{errors.New("connection reset"), &HTTPError{StatusCode: 503}, nil, nil}}
	j, _ := newTestJournal(t, ft, nil)
	v, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	if err != nil || v != 2 {
		t.Fatalf("v=%v err=%v", v, err)
	}
	es := ft.snapshot()
	if len(es) != 2 || es[0].Seq != 1 || es[1].Seq != 2 {
		t.Fatalf("entries: %+v", es)
	}
}

func TestJournalDo_RetryStopsWhenLifecycleEnds(t *testing.T) {
	old := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = old })
	ft := &fakeJournalTransport{err: errors.New("network down")}
	j, cancel := newTestJournal(t, ft, nil)
	time.AfterFunc(20*time.Millisecond, cancel)
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	if !errors.Is(err, ErrJournalAbandoned) {
		t.Fatalf("err = %v", err)
	}
}

func TestJournalDo_AlreadyFinalizedDisablesJournaling(t *testing.T) {
	ft := &fakeJournalTransport{err: ErrRunAlreadyFinalized}
	j, _ := newTestJournal(t, ft, nil)
	calls := 0
	fn := func(context.Context, json.RawMessage) (int, error) { calls++; return 9, nil }
	v, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, fn)
	if err != nil || v != 9 || j.Enabled() || calls != 1 {
		t.Fatalf("v=%v err=%v enabled=%v calls=%d", v, err, j.Enabled(), calls)
	}
	ft.err = nil
	if v, _, err = JournalDo(context.Background(), j, "k2", "step", ReplayRerun, nil, fn); err != nil || v != 9 || calls != 2 {
		t.Fatalf("second: %v %v", v, err)
	}
	if len(ft.snapshot()) != 0 {
		t.Fatalf("appended after finalize: %+v", ft.snapshot())
	}
}

func TestJournalDo_ConcurrentSeqsContiguous(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "k" + string(rune('A'+i/26)) + string(rune('a'+i%26))
			if _, _, err := JournalDo(context.Background(), j, key, "step", ReplayRerun, nil, double); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	es := ft.snapshot()
	if len(es) != 100 {
		t.Fatalf("len = %d", len(es))
	}
	for i, e := range es {
		if e.Seq != int64(i+1) {
			t.Fatalf("entry %d has seq %d", i, e.Seq)
		}
	}
}

func TestNewJournal_FreshClaimAppendsFromSeq1(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	if _, err := JournalRecord(context.Background(), j, "run/start", "start", func() int { return 1 }); err != nil {
		t.Fatal(err)
	}
	if es := ft.snapshot(); len(es) != 1 || es[0].Seq != 1 {
		t.Fatalf("entries: %+v", es)
	}
}

func TestNewJournal_ResumesAfterHighestSeqAndReadsClaim(t *testing.T) {
	ft := &fakeJournalTransport{}
	entries := []api.JournalEntry{{Seq: 0, Key: "claim", Kind: "claim", Payload: json.RawMessage(`{"runId":"r9","jobName":"j"}`)}}
	entries = append(entries, recorded("k", 1, "null", "1", "")...)
	j, _ := newTestJournal(t, ft, entries)
	c, ok := j.Claim()
	if !ok || c.RunID != "r9" {
		t.Fatalf("claim: %+v %v", c, ok)
	}
	if _, err := JournalRecord(context.Background(), j, "x", "k", func() int { return 1 }); err != nil {
		t.Fatal(err)
	}
	if es := ft.snapshot(); es[0].Seq != 3 {
		t.Fatalf("seq = %d", es[0].Seq)
	}
}

func TestJournalRecord_ReplayIgnoresCompute(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, []api.JournalEntry{{Seq: 1, Key: "run/pod-ready", Kind: "x", Payload: json.RawMessage(`"abc"`)}})
	v, err := JournalRecord(context.Background(), j, "run/pod-ready", "x", func() string { t.Fatal("compute called"); return "" })
	if err != nil || v != "abc" || len(ft.snapshot()) != 0 {
		t.Fatalf("got %q %v", v, err)
	}
	if raw, ok := j.Lookup("run/pod-ready"); !ok || string(raw) != `"abc"` {
		t.Fatalf("lookup %s %v", raw, ok)
	}
}

func TestJournalRecord_RowHasNoWrapper(t *testing.T) {
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	if _, err := JournalRecord(context.Background(), j, "scope/h", "scope", func() map[string]string { return map[string]string{"pod": "p"} }); err != nil {
		t.Fatal(err)
	}
	es := ft.snapshot()
	if len(es) != 1 || es[0].Key != "scope/h" || es[0].Kind != "scope" || string(es[0].Payload) != `{"pod":"p"}` {
		t.Fatalf("entries: %+v", es)
	}
}

func TestNextRegSeq_ContinuesAfterReplayedMax(t *testing.T) {
	entries := []api.JournalEntry{
		{Seq: 1, Key: "reg/1", Kind: "reg", Payload: json.RawMessage(`{"seq":3}`)},
		{Seq: 2, Key: "reg/2", Kind: "reg", Payload: json.RawMessage(`{"seq":7}`)},
	}
	j, _ := newTestJournal(t, &fakeJournalTransport{}, entries)
	if n := j.NextRegSeq(); n != 8 {
		t.Fatalf("next = %d", n)
	}
	if n := j.NextRegSeq(); n != 9 {
		t.Fatalf("next = %d", n)
	}
}

func TestJournal_NilSafe(t *testing.T) {
	var j *Journal
	j.MarkLost()
	j.OnStop(func() {})
	if j.Enabled() || j.Lost() || j.Stopped() || j.HasResult("k") || j.Epoch() != 0 || j.NextRegSeq() != 0 || (j.LogOffsets("e") != LogOffsets{}) {
		t.Fatal("nil journal not inert")
	}
	if _, ok := j.Claim(); ok {
		t.Fatal("claim")
	}
	if _, ok := j.Lookup("k"); ok {
		t.Fatal("lookup")
	}
}

func TestJournal_LogOffsets(t *testing.T) {
	j := NewJournal(&fakeJournalTransport{}, "r", 0, nil, map[string]int64{"e1/stdout": 10, "e1/stderr": 4}, context.Background())
	if got := j.LogOffsets("e1"); got != (LogOffsets{Stdout: 10, Stderr: 4}) {
		t.Fatalf("got %+v", got)
	}
}

func TestJournalDo_Conflict409MeansOwnershipMoved(t *testing.T) {
	ft := &fakeJournalTransport{err: &HTTPError{StatusCode: 409}}
	j, _ := newTestJournal(t, ft, nil)
	n := 0
	j.OnStop(func() { n++ })
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	if !errors.Is(err, ErrRunTakenOver) || !j.Lost() || n != 1 || ft.calls != 1 {
		t.Fatalf("err=%v lost=%v n=%d calls=%d", err, j.Lost(), n, ft.calls)
	}
}

// A rate-limiting or timing-out proxy in front of the controller (408, 429)
// is transient: the append is retried, not rejected.
func TestJournalDo_RetriesTimeoutAndRateLimit(t *testing.T) {
	old := RetryInitialWait
	RetryInitialWait = time.Millisecond
	t.Cleanup(func() { RetryInitialWait = old })
	ft := &fakeJournalTransport{errs: []error{&HTTPError{StatusCode: 408}, &HTTPError{StatusCode: 429}, nil, nil}}
	j, _ := newTestJournal(t, ft, nil)
	v, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	if err != nil || v != 2 || j.Lost() {
		t.Fatalf("v=%v err=%v lost=%v", v, err, j.Lost())
	}
	if len(ft.snapshot()) != 2 {
		t.Fatalf("entries: %+v", ft.snapshot())
	}
}

// Retry-After is honoured, bounded by RetryMaxWait.
func TestJournalDo_RateLimitHonoursRetryAfterBounded(t *testing.T) {
	oldInit, oldMax := RetryInitialWait, RetryMaxWait
	RetryInitialWait, RetryMaxWait = time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { RetryInitialWait, RetryMaxWait = oldInit, oldMax })

	ft := &fakeJournalTransport{errs: []error{&HTTPError{StatusCode: 429, RetryAfter: 150 * time.Millisecond}, nil}}
	j, _ := newTestJournal(t, ft, nil)
	start := time.Now()
	if err := JournalRecord0(j); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		t.Fatalf("Retry-After not honoured: waited %v", d)
	}

	ft = &fakeJournalTransport{errs: []error{&HTTPError{StatusCode: 429, RetryAfter: time.Hour}, nil}}
	j, _ = newTestJournal(t, ft, nil)
	start = time.Now()
	if err := JournalRecord0(j); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Retry-After not bounded: waited %v", d)
	}
}

// JournalRecord0 records one decision row and returns the error.
func JournalRecord0(j *Journal) error {
	_, err := JournalRecord(context.Background(), j, "k", "decision", func() int { return 1 })
	return err
}

// A 401 on an append is not a rejection of the row: the controller no longer
// accepts this agent's identity, which is agent loss (Ruling T16a). The run is
// left for takeover, not failed.
func TestJournalDo_Unauthorized401LeavesRunForTakeover(t *testing.T) {
	ft := &fakeJournalTransport{err: &HTTPError{StatusCode: 401}}
	j, _ := newTestJournal(t, ft, nil)
	_, _, err := JournalDo(context.Background(), j, "k", "step", ReplayRerun, nil, double)
	var re *JournalRejectedError
	if errors.As(err, &re) {
		t.Fatalf("401 must not be a rejection: %v", err)
	}
	if !errors.Is(err, ErrRunTakenOver) || !j.Stopped() {
		t.Fatalf("err=%v stopped=%v", err, j.Stopped())
	}
}
