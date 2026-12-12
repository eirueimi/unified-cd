package dsl

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func jobWithStep(step string) string {
	return "apiVersion: unified-cd/v1\nkind: Job\nmetadata: {name: j}\nspec:\n  steps:\n" + step
}

func TestValidate_RejectsSecretsInCacheAndMatrixSources(t *testing.T) {
	cases := []struct {
		name, step, field string
	}{
		{"cache key", "    - name: c\n      cache: {key: 'k-{{ .Secrets.TOK }}', path: p}", "cache.key"},
		{"cache key lowercase form", "    - name: c\n      cache: {key: 'k-{{ secrets.TOK }}', path: p}", "cache.key"},
		{"cache key index form", "    - name: c\n      cache: {key: 'k-{{ index .Secrets \"TOK\" }}', path: p}", "cache.key"},
		{"cache key dynamic", "    - name: c\n      cache: {key: 'k-{{ index .Secrets .Params.n }}', path: p}", "cache.key"},
		{"cache path", "    - name: c\n      cache: {key: k, path: 'd-{{ .Secrets.TOK }}'}", "cache.path"},
		{"cache restoreKeys", "    - name: c\n      cache: {key: k, path: p, restoreKeys: ['ok-', 'r-{{ .Secrets.TOK }}']}", "cache.restoreKeys[1]"},
		{"foreach", "    - name: f\n      run: x\n      foreach: {key: e, in: '{{ .Secrets.TOK }}'}", "foreach.in"},
		{"matrix", "    - name: m\n      run: x\n      matrix: {env: '{{ .Secrets.TOK }}'}", "matrix.env"},
		{"in parallel", "    - parallel:\n        - name: c\n          cache: {key: 'k-{{ .Secrets.TOK }}', path: p}", "cache.key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(jobWithStep(tc.step)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.field+" must not reference {{ .Secrets.* }}")
			assert.NotContains(t, err.Error(), "TOK }}'", "the error does not echo the template")
		})
	}
}

func TestValidate_RejectsSecretsInFinallyCache(t *testing.T) {
	_, err := Parse(strings.NewReader("apiVersion: unified-cd/v1\nkind: Job\nmetadata: {name: j}\nspec:\n  steps:\n    - {name: a, run: x}\n  finally:\n    - name: c\n      cache: {key: 'k-{{ .Secrets.TOK }}', path: p}"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.finally[0] (c): cache.key must not reference")
}

func TestValidate_AllowsNonSecretCacheAndMatrixSources(t *testing.T) {
	step := `    - name: gen
      run: x
      outputs: {t: "{{ .Secrets.TOK }}"}
    - name: c
      cache: {key: 'k-{{ .Params.v }}-{{ .Steps.gen.Outputs.t }}-{{ .Vars.x }}', path: 'p-{{ hashFile "go.sum" }}', restoreKeys: ['k-']}
    - name: m
      run: x
      matrix: {env: '{{ .Params.envs | split "," }}', arch: [a, b]}
    - name: f
      run: x
      foreach: {key: e, in: '{{ .Steps.gen.Outputs.t }}'}`
	_, err := Parse(strings.NewReader(jobWithStep(step)))
	require.NoError(t, err, "a step output is checked at run time, not here")
}

func TestValidateNoSecretExpansions_ResolvedSpec(t *testing.T) {
	spec := Spec{Steps: []StepEntry{{Parallel: []Step{{Name: "c", Cache: &CacheStep{Key: "{{ .Secrets.X }}", Path: "p"}}}}}}
	err := ValidateNoSecretExpansions(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.steps[0].parallel[0] (c): cache.key must not reference")
	assert.NoError(t, ValidateNoSecretExpansions(Spec{Steps: []StepEntry{{Name: "c", Cache: &CacheStep{Key: "k", Path: "p"}}}}))
	// An unparsable template is not this check's business.
	assert.NoError(t, ValidateNoSecretExpansions(Spec{Steps: []StepEntry{{Name: "c", Cache: &CacheStep{Key: "{{ .Secrets.X", Path: "p"}}}}))
}
