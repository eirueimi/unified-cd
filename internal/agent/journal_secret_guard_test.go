package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertNoSecretInJournal fails when any stored journal row holds the secret,
// raw or JSON-escaped.
func assertNoSecretInJournal(t *testing.T, h *durableHarness, secret string) {
	t.Helper()
	esc, _ := json.Marshal(secret)
	for _, e := range h.journalEntries() {
		p := string(e.Payload)
		assert.NotContains(t, p, secret, "journal row %q", e.Key)
		assert.NotContains(t, p, strings.Trim(string(esc), `"`), "journal row %q", e.Key)
	}
}

// assertSecretRefusal checks that the agent refused the value before it was
// journaled (the journal guard is the second line, covered by the unit tests
// below): the run failed, the log names the field and never the value.
func assertSecretRefusal(t *testing.T, h *durableHarness, secret, wantFragment string) {
	t.Helper()
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
	found := false
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, secret, "the run log must never print the secret")
		if strings.Contains(l, wantFragment) {
			found = true
		}
	}
	assert.True(t, found, "the run log must explain the refusal: %v", h.systemLines())
	assertNoSecretInJournal(t, h, secret)
}

func TestDurableSecretGuard_CacheKeyWithSecretFailsRun(t *testing.T) {
	const secret = "s3cr3t-cache-value"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-cache-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"t": "{{ .Secrets.TOKEN }}"}},
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps-{{ .Steps.gen.Outputs.t }}", Path: "node_modules", TTLDays: 7}}))
	c.SecretsNeeded = []string{"TOKEN"}

	b := newFakeDurableBackend()
	h.resume(c, b)

	assertSecretRefusal(t, h, secret, `step "build": cache key contains a secret value`)
	assert.Empty(t, b.cacheSaveKeys(), "no cache save is registered")
	// The refused step IS recorded (JournalDo stores a failed result row), but
	// only with the masked refusal text: the row exists and holds no value.
	row, stored := h.entry("main/s1/cache-restore#r")
	require.True(t, stored, "a failed result row is recorded")
	assert.Contains(t, string(row), "cache key contains a secret value")
	assert.NotContains(t, string(row), secret)
}

func TestDurableSecretGuard_CachePathWithSecretFailsRun(t *testing.T) {
	const secret = "s3cr3t-path-value"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-cache-path-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"t": "{{ .Secrets.TOKEN }}"}},
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps", Path: "dir-{{ .Steps.gen.Outputs.t }}", TTLDays: 7}}))
	c.SecretsNeeded = []string{"TOKEN"}

	h.resume(c, newFakeDurableBackend())
	assertSecretRefusal(t, h, secret, `step "build": cache path contains a secret value`)
}

func TestDurableSecretGuard_MatrixValueFromSecretOutputFailsRun(t *testing.T) {
	const secret = "s3cr3t-matrix-value"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-matrix-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}},
		api.ClaimStep{Name: "deploy", Run: "deploy", Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Expr: "{{ .Steps.gen.Outputs.k }}"}},
		}}}))
	c.SecretsNeeded = []string{"TOKEN"}

	b := newFakeDurableBackend()
	b.scripts["gen"] = durableScript{Stdout: secret}
	h.resume(c, b)

	assertSecretRefusal(t, h, secret, `matrix expansion for step "deploy": dimension "env" contains a secret value`)
	_, stored := h.entry("main/s1/matrix")
	assert.False(t, stored)
	assert.NotContains(t, b.ranSteps(), "deploy")
}

func TestDurableSecretGuard_EscapedSecretIsDetected(t *testing.T) {
	const secret = "p\"a\\ss<w&rdé "
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-cache-escaped",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"t": "{{ .Secrets.TOKEN }}"}},
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "k-{{ .Steps.gen.Outputs.t }}", Path: "p", TTLDays: 1}}))
	c.SecretsNeeded = []string{"TOKEN"}

	h.resume(c, newFakeDurableBackend())
	assertSecretRefusal(t, h, secret, `cache key contains a secret value`)
}

func TestDurableSecretGuard_NoSecretInTemplatesSucceeds(t *testing.T) {
	const secret = "s3cr3t-unused-value"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-no-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"k": "{{ .Stdout }}"}},
		api.ClaimStep{Name: "deploy", Run: "deploy", Matrix: &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{
			{Name: "env", Source: api.ClaimForeachSource{Expr: "{{ .Steps.gen.Outputs.k }}"}},
		}}},
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps-v1", Path: "node_modules", TTLDays: 7}}))
	c.SecretsNeeded = []string{"TOKEN"}

	b := newFakeDurableBackend()
	b.scripts["gen"] = durableScript{Stdout: "a b"}
	h.resume(c, b)

	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
	assertNoSecretInJournal(t, h, secret)
	assert.Equal(t, []string{"deps-v1"}, b.cacheSaveKeys())
}

func TestDurableSecretGuard_NoSecretsRunIsUnaffected(t *testing.T) {
	h := newDurableHarness(t)
	c := h.begin(simpleDurableClaim("run-plain",
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps-v1", Path: "node_modules", TTLDays: 7}}))
	h.resume(c, newFakeDurableBackend())
	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
}

func TestDurableSecretGuard_ShortNumericSecretsDoNotFailRun(t *testing.T) {
	// The fake clock prints "42" and "1234" into every timestamp the agent
	// journals. Those are agent-generated values and must never be checked.
	setFakeClock(t, time.Date(2042, 12, 12, 10, 11, 12, 123412340, time.UTC))
	ApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { ApprovalPollInterval = 3 * time.Second })
	h := newDurableHarness(t)
	h.secrets = map[string]string{"PIN": "42", "PORT": "1234"}
	h.decideApproval("Approved")
	c := simpleDurableClaim("run-short",
		api.ClaimStep{Name: "build", Run: "build", Retry: &dsl.RetrySpec{Attempts: 2}, Post: &api.PostStep{Run: "post-build"}},
		api.ClaimStep{Name: "gate", Approval: &api.ClaimApproval{TimeoutMinutes: 60}},
		api.ClaimStep{Name: "deps", Cache: &dsl.CacheStep{Key: "deps-v1", Path: "node_modules", TTLDays: 7}})
	c.Finally = []api.ClaimStage{{Step: &api.ClaimStep{Name: "cleanup", Index: 3, StageIndex: 3, Run: "cleanup"}}}
	c = h.begin(c)
	c.SecretsNeeded = []string{"PIN", "PORT"}

	b := newFakeDurableBackend()
	h.resume(c, b)

	assert.Equal(t, []string{"Succeeded"}, h.finishStatuses())
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "run journal failure")
	}
	assert.Contains(t, b.ranSteps(), "cleanup")
	assert.Equal(t, []string{"post-build"}, b.hookScripts())
}

func TestDurableSecretGuard_RetriedErrorTextIsMaskedNotRefused(t *testing.T) {
	const secret = "s3cr3t-in-error-text"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-err-secret",
		api.ClaimStep{Name: "flaky", Run: "x", Retry: &dsl.RetrySpec{Attempts: 2}}))
	c.SecretsNeeded = []string{"TOKEN"}

	b := newFakeDurableBackend()
	b.scripts["flaky"] = durableScript{ErrAfter: errors.New("exec failed with " + secret)}
	h.resume(c, b)

	assert.Equal(t, []string{"flaky", "flaky"}, b.ranSteps(), "the step is retried as before")
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, "contains a secret value", "a diagnostic is masked, never refused")
	}
	raw, ok := h.entry("main/s0/a1#r")
	require.True(t, ok, "the attempt result is recorded")
	assert.Contains(t, string(raw), "exec failed with ***")
	assertNoSecretInJournal(t, h, secret)
}

func TestDurableSecretGuard_TakeoverChecksAgainstTheRefetchedSecret(t *testing.T) {
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": "tok-A-first"}
	c := h.begin(simpleDurableClaim("run-takeover-secret",
		api.ClaimStep{Name: "gen", Run: "emit", Outputs: map[string]string{"t": "{{ .Secrets.TOKEN }}"}},
		api.ClaimStep{Name: "one", Cache: &dsl.CacheStep{Key: "k1", Path: "p", TTLDays: 1}},
		api.ClaimStep{Name: "two", Cache: &dsl.CacheStep{Key: "k2-{{ .Steps.gen.Outputs.t }}", Path: "p", TTLDays: 1}}))
	c.SecretsNeeded = []string{"TOKEN"}

	first := newFakeDurableBackend()
	h.runUntil(c, first, onJournalKey("main/s1/cache-reg"))

	h.takeover()
	h.mu.Lock()
	h.secrets = map[string]string{"TOKEN": "tok-B-second"}
	h.mu.Unlock()
	second := first.nextAgent()
	h.resume(c, second)

	// The backend's call log is shared across the agents: step one's restore
	// ran once (it is replayed, not repeated), and step two's key is refused
	// against the refetched secret before any restore is attempted.
	assert.Equal(t, []string{"k1"}, second.cacheRestoreKeys())
	assertSecretRefusal(t, h, "tok-B-second", `step "two": cache key contains a secret value`)
	assertNoSecretInJournal(t, h, "tok-A-first")
}

func TestJournalSecretGuard_ObjectKeyIsChecked(t *testing.T) {
	m := secrets.NewMasker([]string{"key-secret-1"})
	assert.True(t, containsSecret(m, []byte(`{"a":{"key-secret-1":"x"}}`)))
	assert.True(t, containsSecret(m, []byte(`{"k":["y",{"z":"has key-secret-1 inside"}]}`)))
	assert.False(t, containsSecret(m, []byte(`{"k":"clean"}`)))

	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	j.SetMasker(m)
	_, err := JournalRecord(context.Background(), j, "main/s0/x", "other",
		func() map[string]string { return map[string]string{"key-secret-1": "v"} })
	var se *JournalSecretError
	require.ErrorAs(t, err, &se)
	assert.Empty(t, ft.snapshot())
}

func TestJournalSecretGuard_PayloadScope(t *testing.T) {
	// A JournalPayload is checked only over the strings it lists; a type
	// without the method is checked in full.
	m := secrets.NewMasker([]string{"42"})
	ft := &fakeJournalTransport{}
	j, _ := newTestJournal(t, ft, nil)
	j.SetMasker(m)
	ctx := context.Background()
	_, err := JournalRecord(ctx, j, "main/s0/attempt", "attempt", func() attemptIntent {
		return attemptIntent{ExecKey: "a42b", StartedAt: time.Date(2042, 1, 1, 0, 0, 0, 0, time.UTC)}
	})
	require.NoError(t, err, "agent-generated fields are not checked")
	_, err = JournalRecord(ctx, j, "main/s0/m", "matrix", func() matrixVariants {
		return matrixVariants{{Key: "k", Values: map[string]string{"env": "x42"}}}
	})
	var se *JournalSecretError
	require.ErrorAs(t, err, &se, "matrix values are checked")
	_, err = JournalRecord(ctx, j, "main/s0/u", "other", func() map[string]string { return map[string]string{"a": "42"} })
	require.ErrorAs(t, err, &se, "a payload type without a scope is checked in full")
}

func TestJournalSecretGuard_Unit(t *testing.T) {
	const secret = "p\"a\\ss<w&rdé\u0001"
	type rec struct {
		V string `json:"v"`
	}
	ctx := context.Background()

	t.Run("escaped secret in any kind is refused and nothing is appended", func(t *testing.T) {
		ft := &fakeJournalTransport{}
		j, _ := newTestJournal(t, ft, nil)
		j.SetMasker(secrets.NewMasker([]string{secret}))
		_, err := JournalRecord(ctx, j, "main/s0/x", "other", func() rec { return rec{V: "a-" + secret} })
		var se *JournalSecretError
		require.ErrorAs(t, err, &se)
		assert.NotContains(t, err.Error(), secret)
		assert.Empty(t, ft.snapshot())
		assert.False(t, j.Stopped())
	})
	t.Run("secret in a result row is refused", func(t *testing.T) {
		ft := &fakeJournalTransport{}
		j, _ := newTestJournal(t, ft, nil)
		j.SetMasker(secrets.NewMasker([]string{secret}))
		_, _, err := JournalDo(ctx, j, "main/s0/cache-restore", "cache-restore", ReplayRerun, nil,
			func(context.Context, json.RawMessage) (rec, error) { return rec{V: secret}, nil })
		var se *JournalSecretError
		require.ErrorAs(t, err, &se)
		assert.Contains(t, err.Error(), "cache key or path contains a secret value")
		rows := ft.snapshot()
		require.Len(t, rows, 1, "only the intent row is stored")
		assert.Equal(t, "main/s0/cache-restore", rows[0].Key)
	})
	t.Run("clean value and no-op masker pass", func(t *testing.T) {
		ft := &fakeJournalTransport{}
		j, _ := newTestJournal(t, ft, nil)
		j.SetMasker(secrets.NewMasker([]string{secret}))
		_, err := JournalRecord(ctx, j, "k1", "other", func() rec { return rec{V: "clean"} })
		require.NoError(t, err)
		j.SetMasker(secrets.NoOpMasker)
		_, err = JournalRecord(ctx, j, "k2", "other", func() rec { return rec{V: secret} })
		require.NoError(t, err)
		assert.Len(t, ft.snapshot(), 2)
	})
	t.Run("before SetMasker nothing is checked", func(t *testing.T) {
		ft := &fakeJournalTransport{}
		j, _ := newTestJournal(t, ft, nil)
		_, err := JournalRecord(ctx, j, "k1", "run", func() rec { return rec{V: "x"} })
		require.NoError(t, err)
	})
}
