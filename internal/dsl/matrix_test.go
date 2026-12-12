package dsl

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func lit(items ...string) ForeachSource { return ForeachSource{Literal: items} }

func TestEvalMatrix_CartesianOrderAndKey(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "os", Source: lit("linux", "windows")},
		{Name: "arch", Source: lit("amd64", "arm64")},
	}}
	combos, err := EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	keys := make([]string, len(combos))
	for i, c := range combos {
		keys[i] = c.Key
	}
	// Dimensions are in declaration order, values are in list order
	require.Equal(t, []string{"linux/amd64", "linux/arm64", "windows/amd64", "windows/arm64"}, keys)
	require.Equal(t, map[string]string{"os": "linux", "arch": "amd64"}, combos[0].Values)
}

func TestEvalMatrix_Exclude(t *testing.T) {
	def := MatrixDef{
		Dimensions: []MatrixDimension{
			{Name: "os", Source: lit("linux", "windows")},
			{Name: "arch", Source: lit("amd64", "arm64")},
		},
		Exclude: []map[string]string{{"os": "windows", "arch": "arm64"}},
	}
	combos, err := EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	require.Len(t, combos, 3)
	for _, c := range combos {
		require.NotEqual(t, "windows/arm64", c.Key)
	}
}

func TestEvalMatrix_ExcludePartialMatch(t *testing.T) {
	// A partial specification excludes all matching combinations (GHA-compatible)
	def := MatrixDef{
		Dimensions: []MatrixDimension{
			{Name: "os", Source: lit("linux", "windows")},
			{Name: "arch", Source: lit("amd64", "arm64")},
		},
		Exclude: []map[string]string{{"os": "windows"}},
	}
	combos, err := EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	require.Len(t, combos, 2)
}

func TestEvalMatrix_EmptyDimensionYieldsZeroCombos(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "os", Source: ForeachSource{Expr: "{{ .Params.none }}"}},
	}}
	combos, err := EvalMatrix(def, TemplateData{Params: map[string]string{}}, 0)
	require.NoError(t, err)
	require.Empty(t, combos)
}

func TestEvalMatrix_SlashInValueRejected(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{{Name: "os", Source: lit("linux/gnu")}}}
	_, err := EvalMatrix(def, TemplateData{}, 0)
	require.ErrorContains(t, err, "must not contain")
}

func TestEvalMatrix_CapExceeded(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "a", Source: lit("1", "2", "3")},
		{Name: "b", Source: lit("1", "2", "3")},
	}}
	_, err := EvalMatrix(def, TemplateData{}, 8)
	require.ErrorContains(t, err, "exceed")
}

func TestEvalMatrix_CapExceeded_BailsBeforeFullMaterialization(t *testing.T) {
	// 3 dimensions of 100 items each = 1,000,000 combinations. If EvalMatrix
	// materialized the full cartesian product before checking the cap, this
	// test would allocate ~1M MatrixCombo values (each with its own map) just
	// to then discard them. maxCombos is tiny (10) so a correct implementation
	// must detect the overflow while still expanding dimensions, not after.
	hundred := make([]string, 100)
	for i := range hundred {
		hundred[i] = fmt.Sprintf("v%d", i)
	}
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "a", Source: lit(hundred...)},
		{Name: "b", Source: lit(hundred...)},
		{Name: "c", Source: lit(hundred...)},
	}}

	start := time.Now()
	combos, err := EvalMatrix(def, TemplateData{}, 10)
	elapsed := time.Since(start)

	require.Nil(t, combos)
	require.ErrorContains(t, err, "exceed")
	require.ErrorContains(t, err, "10")
	// A naive implementation that first builds the full 1,000,000-element
	// product before checking the cap is dramatically slower and far more
	// memory-hungry than one that bails during expansion. This threshold is
	// generous but still catches full materialization.
	require.Less(t, elapsed, 500*time.Millisecond, "EvalMatrix took too long; looks like it materialized the full cartesian product before enforcing the cap")
}

func TestEvalMatrix_WithinCap_MatchesPreviousBehavior(t *testing.T) {
	def := MatrixDef{
		Dimensions: []MatrixDimension{
			{Name: "os", Source: lit("linux", "windows")},
			{Name: "arch", Source: lit("amd64", "arm64")},
		},
		Exclude: []map[string]string{{"os": "windows", "arch": "arm64"}},
	}
	combos, err := EvalMatrix(def, TemplateData{}, 8)
	require.NoError(t, err)
	require.Len(t, combos, 3)
	keys := make([]string, len(combos))
	for i, c := range combos {
		keys[i] = c.Key
	}
	require.Equal(t, []string{"linux/amd64", "linux/arm64", "windows/amd64"}, keys)
	require.Equal(t, map[string]string{"os": "linux", "arch": "amd64"}, combos[0].Values)
	for _, c := range combos {
		require.NotEqual(t, "windows/arm64", c.Key)
	}
}

func TestEvalMatrix_DynamicSource(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "env", Source: ForeachSource{Expr: "$envs"}},
	}}
	combos, err := EvalMatrix(def, TemplateData{Params: map[string]string{"envs": `["dev","prod"]`}}, 0)
	require.NoError(t, err)
	require.Len(t, combos, 2)
	require.Equal(t, "dev", combos[0].Values["env"])
}

func TestOutputValueString(t *testing.T) {
	require.Equal(t, "plain", OutputValueString("plain"))
	require.Equal(t, `{"linux/amd64":"1.2"}`, OutputValueString(map[string]string{"linux/amd64": "1.2"}))
}

func TestTemplate_MatrixVarAndAggregatedOutputs(t *testing.T) {
	data := TemplateData{
		Matrix: map[string]string{"os": "linux"},
		Steps: map[string]StepData{
			"build": {Outputs: map[string]any{
				"version": map[string]string{"linux/amd64": "1.2", "linux/arm64": "1.3"},
			}},
		},
	}
	out, err := ExpandTemplate(`{{ .Matrix.os }}`, data)
	require.NoError(t, err)
	require.Equal(t, "linux", out)

	out, err = ExpandTemplate(`{{ index .Steps.build.Outputs.version "linux/arm64" }}`, data)
	require.NoError(t, err)
	require.Equal(t, "1.3", out)

	// keys are sorted
	out, err = ExpandTemplate(`{{ keys .Steps.build.Outputs.version }}`, data)
	require.NoError(t, err)
	require.Equal(t, "[linux/amd64 linux/arm64]", out)
}

func TestEvalMatrixChecked_SeesRawExpressionBeforeSplit(t *testing.T) {
	data := TemplateData{Params: map[string]string{"v": "a b/c,d"}}
	def := MatrixDef{Dimensions: []MatrixDimension{{Name: "env", Source: ForeachSource{Expr: "{{ .Params.v }}"}}}}
	var gotDim, gotRaw string
	sentinel := errors.New("refused")
	_, err := EvalMatrixChecked(def, data, 0, func(dim, raw string) error {
		gotDim, gotRaw = dim, raw
		return sentinel
	})
	if !errors.Is(err, sentinel) || err.Error() != "refused" {
		t.Fatalf("want the unwrapped hook error, got %v", err)
	}
	if gotDim != "env" || gotRaw != "a b/c,d" {
		t.Fatalf("hook got %q %q", gotDim, gotRaw)
	}
	// Without a hook the "/" validation still runs.
	if _, err := EvalMatrix(def, data, 0); err == nil {
		t.Fatal("expected the separator error")
	}
}

// A repeated value keeps running once per occurrence, but each occurrence has
// its own Key: the Key is the identity of a variant (journal key, step
// results, outputs, log streams).
func TestEvalMatrix_DuplicateValuesGetDistinctKeys(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "env", Source: lit("a", "a", "b", "a")},
	}}
	combos, err := EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	var keys, vals []string
	for _, c := range combos {
		keys = append(keys, c.Key)
		vals = append(vals, c.Values["env"])
	}
	require.Equal(t, []string{"a", "a#1", "b", "a#3"}, keys)
	require.Equal(t, []string{"a", "a", "b", "a"}, vals)

	// A real value that looks like a generated key is not clobbered.
	def.Dimensions[0].Source = lit("a", "a", "a#1")
	combos, err = EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, c := range combos {
		require.False(t, seen[c.Key], "duplicate key %q", c.Key)
		seen[c.Key] = true
	}
	require.Equal(t, "a#1", combos[2].Key)
}

func TestEvalMatrix_DuplicateInOneDimensionOfTwo(t *testing.T) {
	def := MatrixDef{Dimensions: []MatrixDimension{
		{Name: "os", Source: lit("linux")},
		{Name: "arch", Source: lit("amd64", "amd64")},
	}}
	combos, err := EvalMatrix(def, TemplateData{}, 0)
	require.NoError(t, err)
	require.Equal(t, "linux/amd64", combos[0].Key)
	require.Equal(t, "linux/amd64#1", combos[1].Key)
}
