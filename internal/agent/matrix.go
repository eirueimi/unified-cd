package agent

import (
	"errors"
	"fmt"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/secrets"
)

// ExpandMatrixStep expands a matrix-bearing ClaimStep into one copy per
// combination (MatrixValues/MatrixKey set, Matrix cleared). Non-matrix steps
// are returned as a single-element slice unchanged. Shared by the standard
// agent pipeline and the k8s agent orchestrator.
//
// masker, when non-nil, is applied to every dimension's expanded expression
// BEFORE it is split into values: a secret that holds whitespace, a comma or
// "/" would otherwise be broken into fragments that no longer match, or be
// echoed by the separator validation. A hit fails the expansion with a refusal
// that names the dimension.
func ExpandMatrixStep(step api.ClaimStep, data dsl.TemplateData, maxCombos int, masker *secrets.Masker) ([]api.ClaimStep, error) {
	if step.Matrix == nil {
		return []api.ClaimStep{step}, nil
	}
	def := dsl.MatrixDef{Exclude: step.Matrix.Exclude}
	for _, d := range step.Matrix.Dimensions {
		def.Dimensions = append(def.Dimensions, dsl.MatrixDimension{
			Name:   d.Name,
			Source: dsl.ForeachSource{Literal: d.Source.Literal, Expr: d.Source.Expr},
		})
	}
	var check func(dim, raw string) error
	if masker != nil {
		check = func(dim, raw string) error {
			return refuseSecret(masker, fmt.Sprintf("matrix expansion for step %q: dimension %q", step.Name, dim), raw)
		}
	}
	combos, err := dsl.EvalMatrixChecked(def, data, maxCombos, check)
	if err != nil {
		var r *secretRefusal
		if errors.As(err, &r) {
			return nil, err
		}
		return nil, fmt.Errorf("matrix expansion for step %q: %w", step.Name, err)
	}
	out := make([]api.ClaimStep, len(combos))
	for i, c := range combos {
		s := step
		s.Matrix = nil
		s.MatrixValues = c.Values
		s.MatrixKey = c.Key
		out[i] = s
	}
	return out, nil
}
