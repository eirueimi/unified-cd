package controller

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/go-chi/chi/v5"
)

const (
	podTemplateClassPortable       = "portable"
	podTemplateClassKubernetesOnly = "kubernetes-only"
)

// podTemplateClass classifies a stored PodTemplate by running the same
// Kubernetes-only predicate the job router uses against a job that names it.
// It is recomputed on every read so a classifier change never leaves a stale
// stored class behind.
func podTemplateClass(name string, spec dsl.PodTemplateSpec) (class, reason string) {
	pt := &dsl.JobPodTemplate{
		Name: name,
		Resolved: &dsl.ResolvedPodTemplate{
			Workspace:          spec.Workspace,
			WorkspaceSizeLimit: spec.WorkspaceSizeLimit,
			Template:           spec.Template,
		},
	}
	if reason = dsl.KubernetesOnlyReason(pt); reason != "" {
		return podTemplateClassKubernetesOnly, reason
	}
	return podTemplateClassPortable, ""
}

func newPodTemplateMeta(name string, spec dsl.PodTemplateSpec) api.PodTemplateMeta {
	class, reason := podTemplateClass(name, spec)
	return api.PodTemplateMeta{Name: name, Spec: spec, Class: class, Reason: reason}
}

// handleApplyPodTemplate accepts a PodTemplate manifest YAML and creates or
// updates it.
func (s *Server) handleApplyPodTemplate(w http.ResponseWriter, r *http.Request) {
	var req api.ApplyPodTemplateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reqYAML, ok := requireSingleDocument(w, req.YAML)
	if !ok {
		return
	}
	pt, err := dsl.ParsePodTemplate(strings.NewReader(reqYAML))
	if err != nil {
		http.Error(w, "invalid yaml: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.guardManagedResource(r.Context(), "PodTemplate", pt.Metadata.Name); err != nil {
		writeGuardError(w, err)
		return
	}
	specJSON, err := json.Marshal(pt.Spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.store.UpsertPodTemplate(r.Context(), pt.Metadata.Name, specJSON); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rec, err := s.store.GetPodTemplate(r.Context(), pt.Metadata.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	meta := newPodTemplateMeta(pt.Metadata.Name, pt.Spec)
	if rec != nil {
		meta.UpdatedAt = rec.UpdatedAt
	}
	writeJSON(w, http.StatusOK, meta)
}

// handleListPodTemplates returns every registered PodTemplate manifest.
func (s *Server) handleListPodTemplates(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListPodTemplates(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	result := make([]api.PodTemplateMeta, 0, len(list))
	for _, rec := range list {
		var spec dsl.PodTemplateSpec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		meta := newPodTemplateMeta(rec.Name, spec)
		meta.UpdatedAt = rec.UpdatedAt
		result = append(result, meta)
	}
	writeJSON(w, http.StatusOK, result)
}

// handleGetPodTemplate returns one PodTemplate manifest with the number of
// jobs that use it.
func (s *Server) handleGetPodTemplate(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	rec, err := s.store.GetPodTemplate(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if rec == nil {
		http.Error(w, "pod template not found", http.StatusNotFound)
		return
	}
	var spec dsl.PodTemplateSpec
	if err := json.Unmarshal(rec.Spec, &spec); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	used, err := s.store.CountJobsUsingPodTemplate(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	meta := newPodTemplateMeta(rec.Name, spec)
	meta.UsedByJobs = &used
	meta.UpdatedAt = rec.UpdatedAt
	writeJSON(w, http.StatusOK, meta)
}

// handleDeletePodTemplate deletes the PodTemplate manifest with the given name.
func (s *Server) handleDeletePodTemplate(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := s.guardManagedResource(r.Context(), "PodTemplate", name); err != nil {
		writeGuardError(w, err)
		return
	}
	if err := s.store.DeletePodTemplate(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
