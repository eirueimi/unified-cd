package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/gittemplate"
	"github.com/eirueimi/unified-cd/internal/store"
)

// podTemplateNotDeclaredError reports a job that names a PodTemplate the
// controller has no definition for.
type podTemplateNotDeclaredError struct{ Name string }

func (e *podTemplateNotDeclaredError) Error() string {
	return fmt.Sprintf("PodTemplate %q is not declared", e.Name)
}

// podTemplateLoadError wraps a store failure while loading a PodTemplate, so
// callers can tell an internal error (500) from a bad job (400).
type podTemplateLoadError struct{ err error }

func (e *podTemplateLoadError) Error() string { return e.err.Error() }
func (e *podTemplateLoadError) Unwrap() error { return e.err }

// podTemplateErrStatus maps a resolveRunPodTemplate error to an HTTP status.
func podTemplateErrStatus(err error) int {
	var le *podTemplateLoadError
	if errors.As(err, &le) {
		return http.StatusInternalServerError
	}
	return http.StatusBadRequest
}

// resolveRunPodTemplate snapshots the PodTemplate that spec names into both
// spec.PodTemplate.Resolved and the run spec JSON (podTemplate.resolved), so
// the run keeps the definition it was created with even if the resource is
// re-applied later. See resolvePodTemplate.
func (s *Server) resolveRunPodTemplate(ctx context.Context, runSpec []byte, spec *dsl.Spec) ([]byte, error) {
	return resolvePodTemplate(ctx, s.store, runSpec, spec)
}

// resolvePodTemplate is the store-level implementation of
// resolveRunPodTemplate, shared with the schedule firer, which has no Server.
//
// With a named template it loads the PodTemplate (a missing one returns
// *podTemplateNotDeclaredError) and sets the snapshot on both spec and
// runSpec. Without a name it deletes any stored snapshot from both, so a
// stray "resolved" in job JSON never reaches an agent. When the spec has no
// git uses: step it then validates step container references against the
// snapshot; a spec with uses: is validated after the resolver merges the
// template contributions (RunGitResolver). Callers compute dsl.RequiredCaps
// after this returns, so routing sees the snapshot.
//
// The stored job spec has no JSON tags on dsl.Spec, so the key is
// "PodTemplate"; it is matched case-insensitively like prepareRunSpec does.
func resolvePodTemplate(ctx context.Context, st store.Store, runSpec []byte, spec *dsl.Spec) ([]byte, error) {
	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader(runSpec))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("decode run spec: %w", err)
	}
	if root == nil {
		return nil, fmt.Errorf("run spec must be an object")
	}
	key, ptRaw, found, err := findJSONField(root, "PodTemplate")
	if err != nil {
		return nil, err
	}
	ptMap, _ := ptRaw.(map[string]any)

	if spec.PodTemplate != nil && spec.PodTemplate.Name != "" {
		name := spec.PodTemplate.Name
		rec, err := st.GetPodTemplate(ctx, name)
		if err != nil {
			return nil, &podTemplateLoadError{err: err}
		}
		if rec == nil {
			return nil, &podTemplateNotDeclaredError{Name: name}
		}
		var tspec dsl.PodTemplateSpec
		if err := json.Unmarshal(rec.Spec, &tspec); err != nil {
			return nil, &podTemplateLoadError{err: fmt.Errorf("invalid stored PodTemplate %q: %w", name, err)}
		}
		resolved := &dsl.ResolvedPodTemplate{
			Workspace:          tspec.Workspace,
			WorkspaceSizeLimit: tspec.WorkspaceSizeLimit,
			Template:           tspec.Template,
			UpdatedAt:          rec.UpdatedAt,
		}
		spec.PodTemplate.Resolved = resolved
		if ptMap == nil {
			return nil, fmt.Errorf("run spec podTemplate must be an object")
		}
		raw, err := json.Marshal(resolved)
		if err != nil {
			return nil, fmt.Errorf("marshal resolved podTemplate: %w", err)
		}
		var obj any
		rd := json.NewDecoder(bytes.NewReader(raw))
		rd.UseNumber()
		if err := rd.Decode(&obj); err != nil {
			return nil, fmt.Errorf("decode resolved podTemplate: %w", err)
		}
		ptMap["resolved"] = obj
	} else {
		if spec.PodTemplate != nil {
			spec.PodTemplate.Resolved = nil
		}
		if found && ptMap != nil {
			delete(ptMap, "resolved")
			root[key] = ptMap
		}
	}

	out, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("marshal run spec: %w", err)
	}
	if !gittemplate.HasGitURIs(out) {
		if err := dsl.ValidateContainerReferences(*spec); err != nil {
			return nil, err
		}
	}
	return out, nil
}
