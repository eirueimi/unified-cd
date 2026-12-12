package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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

func assertSecretRefusal(t *testing.T, h *durableHarness, secret, wantFragment string) {
	t.Helper()
	assert.Equal(t, []string{"Failed"}, h.finishStatuses())
	found := false
	for _, l := range h.systemLines() {
		assert.NotContains(t, l, secret, "the run log must never print the secret")
		if strings.Contains(l, "cannot store secret values in the run journal") && strings.Contains(l, wantFragment) {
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
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps-{{ .Secrets.TOKEN }}", Path: "node_modules", TTLDays: 7}}))
	c.SecretsNeeded = []string{"TOKEN"}

	b := newFakeDurableBackend()
	h.resume(c, b)

	assertSecretRefusal(t, h, secret, `step "build": cache key or path contains a secret value`)
	_, stored := h.entry("main/s0/cache-restore#r")
	assert.False(t, stored, "nothing is appended for the refused row")
	assert.Empty(t, b.cacheSaveKeys(), "no cache save is registered")
}

func TestDurableSecretGuard_CachePathWithSecretFailsRun(t *testing.T) {
	const secret = "s3cr3t-path-value"
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-cache-path-secret",
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "deps", Path: "dir-{{ .Secrets.TOKEN }}", TTLDays: 7}}))
	c.SecretsNeeded = []string{"TOKEN"}

	h.resume(c, newFakeDurableBackend())
	assertSecretRefusal(t, h, secret, `step "build": cache key or path contains a secret value`)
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

	assertSecretRefusal(t, h, secret, `step "deploy": matrix values contain a secret value`)
	_, stored := h.entry("main/s1/matrix")
	assert.False(t, stored)
	assert.NotContains(t, b.ranSteps(), "deploy")
}

func TestDurableSecretGuard_EscapedSecretIsDetected(t *testing.T) {
	const secret = "p\"a\\ss<w&rdé "
	h := newDurableHarness(t)
	h.secrets = map[string]string{"TOKEN": secret}
	c := h.begin(simpleDurableClaim("run-cache-escaped",
		api.ClaimStep{Name: "build", Cache: &dsl.CacheStep{Key: "k-{{ .Secrets.TOKEN }}", Path: "p", TTLDays: 1}}))
	c.SecretsNeeded = []string{"TOKEN"}

	h.resume(c, newFakeDurableBackend())
	assertSecretRefusal(t, h, secret, `cache key or path contains a secret value`)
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
		for _, e := range ft.snapshot() {
			assert.NotContains(t, string(e.Payload), "ss")
		}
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
