package dsl

import (
	"errors"
	"fmt"
)

// errTemplateParse marks a template that does not parse. Such a template is
// reported by the validation that owns template syntax, not here.
var errTemplateParse = errors.New("template does not parse")

// referencesSecrets reports whether the template text reads the run's secrets
// in any form: {{ .Secrets.NAME }}, {{ secrets.NAME }}, {{ index .Secrets "N" }}
// or a dynamic name.
func referencesSecrets(tpl string) bool {
	names, err := referencedSecretNamesFromAST(tpl)
	if err != nil {
		return !errors.Is(err, errTemplateParse)
	}
	return len(names) > 0
}

// secretExpansionError is the apply-time error for a secret reference in a
// field whose expanded value leaves the run (see ValidateNoSecretExpansions).
func secretExpansionError(path, name, field string) error {
	return fmt.Errorf("%s (%s): %s must not reference {{ .Secrets.* }}: its expanded value is stored outside the run's secret store "+
		"(a cache key in the audit log and object storage, a matrix value in step names, variants and metrics labels); "+
		"use a non-secret value such as a params or vars value", path, name, field)
}

// checkStepNoSecretExpansions rejects a static {{ .Secrets.* }} reference in a
// cache key, path or restoreKeys entry and in a matrix/foreach source. Such a
// secret would not even be fetched for the run (the controller collects secret
// names from run: and env: only), so the field would render with an empty
// value; rejecting it up front says so. A secret that arrives through a step
// output is caught when the run expands the value (the agent refuses it).
func checkStepNoSecretExpansions(path, name string, cache *CacheStep, foreach *ForeachDef, matrix *MatrixDef) error {
	if cache != nil {
		if referencesSecrets(cache.Key) {
			return secretExpansionError(path, name, "cache.key")
		}
		if referencesSecrets(cache.Path) {
			return secretExpansionError(path, name, "cache.path")
		}
		for i, rk := range cache.RestoreKeys {
			if referencesSecrets(rk) {
				return secretExpansionError(path, name, fmt.Sprintf("cache.restoreKeys[%d]", i))
			}
		}
	}
	if foreach != nil && referencesSecrets(foreach.Source.Expr) {
		return secretExpansionError(path, name, "foreach.in")
	}
	if matrix != nil {
		for _, d := range matrix.Dimensions {
			if referencesSecrets(d.Source.Expr) {
				return secretExpansionError(path, name, "matrix."+d.Name)
			}
		}
	}
	return nil
}

// ValidateNoSecretExpansions applies the check to every step of a resolved
// spec, including steps a uses: template contributed after apply-time
// validation.
func ValidateNoSecretExpansions(spec Spec) error {
	for _, l := range []struct {
		path    string
		entries []StepEntry
	}{{"spec.steps", spec.Steps}, {"spec.finally", spec.Finally}} {
		for i, e := range l.entries {
			p := fmt.Sprintf("%s[%d]", l.path, i)
			if err := checkStepNoSecretExpansions(p, e.Name, e.Cache, e.Foreach, e.Matrix); err != nil {
				return err
			}
			for j, s := range e.Parallel {
				if err := checkStepNoSecretExpansions(fmt.Sprintf("%s.parallel[%d]", p, j), s.Name, s.Cache, s.Foreach, s.Matrix); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
