package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/authz"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/go-chi/chi/v5"
)

// handleApplyJob parses a Job YAML definition and saves it to the database.
//
// Status codes are deliberately distinct: a malformed request/YAML, or a job
// whose annotations.path contains an invalid segment, is a client error
// (400); marshal or store failures are server errors (500).
func (s *Server) handleApplyJob(w http.ResponseWriter, r *http.Request) {
	var req api.ApplyJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}

	reqYAML, ok := requireSingleDocument(w, req.YAML)
	if !ok {
		return
	}
	job, err := dsl.Parse(strings.NewReader(reqYAML))
	if err != nil {
		http.Error(w, "invalid yaml: "+err.Error(), http.StatusBadRequest)
		return
	}

	// The qualified name is computed once: authorization, the managed-resource
	// guard and the store all act on exactly this string.
	name := job.Metadata.QualifiedName()
	// Deliberately no hide: the caller supplied the name, so a refusal tells it
	// what it is missing whether or not it could read the job (spec 5.3).
	if !s.requireJob(w, r, authz.JobConfigure, name, nil) {
		return
	}
	if err := s.guardManagedResource(r.Context(), "Job", name); err != nil {
		writeGuardError(w, err)
		return
	}

	stored, err := s.storeJob(r.Context(), job, name)
	if err != nil {
		var badReq errBadRequest
		if errors.As(err, &badReq) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, stored)
}

// storeJob marshals the parsed Job's spec and upserts it under name, the
// qualified name the caller computed (and authorized). Both failures here are infrastructure/server errors, not client errors.
//
// Direct apply is the only path that reaches here (see handleApplyJob); the
// AppSource reconciler upserts jobs itself using directory names straight from
// a trusted git tree and never calls storeJob. So path-segment validation
// belongs here, not in dsl.Job.Validate — that would also reject legitimate
// AppSource subdirectory names that don't happen to be DNS-1123 subdomains.
func (s *Server) storeJob(ctx context.Context, job *dsl.Job, name string) (*api.Job, error) {
	if err := validatePathAnnotation(job.Metadata.Annotations["path"]); err != nil {
		return nil, errBadRequest{err}
	}
	specJSON, err := json.Marshal(job.Spec)
	if err != nil {
		return nil, fmt.Errorf("marshal spec: %w", err)
	}
	// A metric that clashes with another job's is a client error, like an invalid
	// definition: the check belongs next to the upsert it guards.
	if err := checkMetricConflicts(ctx, s.store, name, job.Spec); err != nil {
		var conflict *metricConflictError
		if errors.As(err, &conflict) {
			return nil, errBadRequest{err}
		}
		return nil, err
	}
	stored, err := s.store.UpsertJob(ctx, name, job.APIVersion, specJSON, store.JobMeta{Labels: job.Metadata.Labels, Annotations: job.Metadata.Annotations})
	if err == nil {
		s.invalidateMetricShapes()
	}
	return stored, err
}

// validatePathAnnotation validates each non-empty segment of the "path"
// annotation using the same DNS-1123 rule already applied to metadata.name.
// This is only meaningful on direct apply, where an untrusted caller supplies
// the annotation directly; an empty path (no annotation) yields no segments
// and is always accepted unchanged.
func validatePathAnnotation(path string) error {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" {
			// Collapse repeated slashes (e.g. "a//b") rather than treating the
			// empty segment as invalid; QualifyName/store behavior for such
			// input is unaffected by this validation either way.
			continue
		}
		if err := dsl.ValidateName(seg); err != nil {
			return fmt.Errorf("invalid path segment %q: %w", seg, err)
		}
	}
	return nil
}

// errBadRequest marks an error as a client error (HTTP 400) rather than the
// default 500 used for other storeJob failures.
type errBadRequest struct{ err error }

func (e errBadRequest) Error() string { return e.err.Error() }
func (e errBadRequest) Unwrap() error { return e.err }

// handleListJobs returns all registered Jobs, decorated with path/leaf.
func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.listJobsDecorated(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	visible := jobs[:0:0]
	for _, j := range jobs {
		if s.canReadJob(r, j.Name) {
			visible = append(visible, j)
		}
	}
	writeJSON(w, http.StatusOK, visible)
}

func (s *Server) listJobsDecorated(ctx context.Context) ([]api.Job, error) {
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	if jobs == nil {
		jobs = []api.Job{}
	}
	lastRuns, err := s.store.LastRunsByJob(ctx)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		jobs[i].Inputs, jobs[i].Description = specMeta(jobs[i].Spec)
		jobs[i].Path, jobs[i].Leaf = dsl.SplitQualifiedName(jobs[i].Name)
		if lr, ok := lastRuns[jobs[i].Name]; ok {
			jobs[i].LastRun = &lr
		}
	}
	return jobs, nil
}

// jobVariant says which representation of a job a /jobs/* request addresses.
type jobVariant uint8

const (
	jobVariantJob jobVariant = iota
	jobVariantYAML
	jobVariantSchedulability
)

// parseJobWildcard derives the job name and representation from the catch-all
// wildcard of a /jobs/* request. It is the single derivation shared by the
// authorization middleware and the job handlers, so what is authorized is
// what is served. For GET a trailing "/schedulability" is read first, then a
// trailing "/yaml"; every other method addresses the job named by the whole
// wildcard.
func parseJobWildcard(r *http.Request) (name string, variant jobVariant) {
	wild := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if r.Method != http.MethodGet {
		return wild, jobVariantJob
	}
	if strings.HasSuffix(wild, "/schedulability") {
		return strings.TrimSuffix(wild, "/schedulability"), jobVariantSchedulability
	}
	if strings.HasSuffix(wild, "/yaml") {
		return strings.TrimSuffix(wild, "/yaml"), jobVariantYAML
	}
	return wild, jobVariantJob
}

// NOTE: a job whose leaf is literally "yaml" or "schedulability" (qualified
// name ".../yaml" or ".../schedulability") is unreachable via GET as a job —
// the suffix is read as the YAML/schedulability discriminator. Such names are
// not expected; direct apply can still create/delete them.

// handleGetJobOrYAML dispatches GET /jobs/* to the job, its YAML, or its
// schedulability evaluation.
func (s *Server) handleGetJobOrYAML(w http.ResponseWriter, r *http.Request) {
	name, variant := parseJobWildcard(r)
	switch variant {
	case jobVariantSchedulability:
		s.serveJobSchedulability(w, r, name)
	case jobVariantYAML:
		s.serveJobYAML(w, r, name)
	default:
		s.serveJob(w, r, name)
	}
}

// serveJob returns the Job with the given name.
func (s *Server) serveJob(w http.ResponseWriter, r *http.Request, name string) {
	job, err := s.store.GetJob(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	job.Inputs, job.Description = specMeta(job.Spec)
	job.Path, job.Leaf = dsl.SplitQualifiedName(job.Name)
	writeJSON(w, http.StatusOK, job)
}

// serveJobYAML returns the YAML definition of the specified Job.
func (s *Server) serveJobYAML(w http.ResponseWriter, r *http.Request, name string) {
	job, err := s.store.GetJob(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	yamlBytes, err := specJSONToYAML(job.Spec)
	if err != nil {
		slog.Warn("job yaml render failed", "job", name, "error", err)
		http.Error(w, "render yaml: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(yamlBytes)
}

// serveJobSchedulability evaluates whether any registered agent can currently
// run the named Job and returns the Schedulability report as JSON. The stored
// spec is self-produced via json.Marshal when the Job was saved, so a failure
// to unmarshal it here indicates corruption rather than a user input error;
// in that case the request fails with 500 rather than being evaluated as
// requiring nothing.
func (s *Server) serveJobSchedulability(w http.ResponseWriter, r *http.Request, name string) {
	job, err := s.store.GetJob(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	var spec dsl.Spec
	if err := json.Unmarshal(job.Spec, &spec); err != nil {
		http.Error(w, "invalid stored spec: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Resolve the named PodTemplate the way a run does, so the report
	// classifies the merged pod. A missing template makes the job
	// unschedulable rather than an error: the job may be applied before the
	// template is.
	if _, rerr := s.resolveRunPodTemplate(r.Context(), job.Spec, &spec); rerr != nil {
		var nd *podTemplateNotDeclaredError
		if errors.As(rerr, &nd) {
			writeJSON(w, http.StatusOK, Schedulability{RequiredCaps: dsl.RequiredCaps(spec), Selector: spec.AgentSelector, Reason: rerr.Error(), IgnoredOnHost: dsl.HostDroppedPaths(spec.PodTemplate)})
			return
		}
		if podTemplateErrStatus(rerr) == http.StatusInternalServerError {
			http.Error(w, rerr.Error(), http.StatusInternalServerError)
			return
		}
		// An invalid container reference is not a scheduling question; the
		// snapshot is already on spec, so evaluate it as is.
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defs, err := s.store.ListAgentVolumes(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	declared := make(map[string]bool, len(defs))
	for _, d := range defs {
		declared[d.Name] = true
	}
	writeJSON(w, http.StatusOK, EvaluateSchedulability(spec, agents, declared))
}

// handleDeleteJob deletes the Job with the given name. Associated Run history is also cascade-deleted.
func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	name, _ := parseJobWildcard(r)
	if err := s.guardManagedResource(r.Context(), "Job", name); err != nil {
		writeGuardError(w, err)
		return
	}
	if err := s.store.DeleteJob(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.invalidateMetricShapes()
	w.WriteHeader(http.StatusNoContent)
}

// specMeta extracts the WebUI-facing metadata (inputs + description) from the
// stored spec JSON in a single parse. Lenient: a spec that fails to parse or
// omits a field yields the zero value for that field, never an error.
func specMeta(specJSON []byte) (inputs []api.InputDef, description string) {
	var spec dsl.Spec
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return nil, ""
	}
	description = spec.Description
	if len(spec.Params.Inputs) == 0 {
		return nil, description
	}
	inputs = make([]api.InputDef, len(spec.Params.Inputs))
	for i, in := range spec.Params.Inputs {
		inputs[i] = api.InputDef{
			Name:        in.Name,
			Type:        in.Type,
			Required:    in.Required,
			Default:     in.Default,
			Description: in.Description,
			Choices:     in.Choices,
		}
	}
	return inputs, description
}

// writeJSON is a helper that writes a JSON response.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
