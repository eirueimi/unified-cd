package controller

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/go-chi/chi/v5"
)

const (
	// maxJournalEntries and maxJournalPayloadBytes bound one append request.
	maxJournalEntries      = 100
	maxJournalPayloadBytes = 64 * 1024
	// maxJournalBodyBytes caps the request body read before decoding: every
	// payload at its limit plus room for the envelope.
	maxJournalBodyBytes = maxJournalEntries*(maxJournalPayloadBytes+1024) + 4096

	// claimJournalKey is the key and kind of the seq-0 claim snapshot.
	claimJournalKey = "claim"
)

var dns1123Label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// takeoverGroup derives the takeover group of a Kubernetes agent: its ID with
// the pod UID replaced by the Deployment's stable agentName. Only IDs of the
// form k8s:<cluster>:<namespace>:<podUID> and a DNS-1123 label agentName
// qualify.
func takeoverGroup(agentID, agentName string) (string, bool) {
	if len(agentName) == 0 || len(agentName) > 63 || !dns1123Label.MatchString(agentName) {
		return "", false
	}
	parts := strings.Split(agentID, ":")
	if len(parts) != 4 || parts[0] != "k8s" || parts[1] == "" || parts[2] == "" || parts[3] == "" {
		return "", false
	}
	return agentID[:strings.LastIndex(agentID, ":")] + ":" + agentName, true
}

// writeClaimSnapshot stores the final claim response as journal seq 0 so a
// takeover agent can rebuild the run without re-resolving the job. The
// response carries secret names only, never values.
func (s *Server) writeClaimSnapshot(ctx context.Context, runID string, resp api.ClaimResponse) error {
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return s.store.AppendRunJournal(ctx, runID, resp.ClaimEpoch, []store.JournalEntry{
		{Seq: 0, Key: claimJournalKey, Kind: claimJournalKey, Payload: payload},
	})
}

// handleAgentAppendJournal appends entries to a durable run's journal.
func (s *Server) handleAgentAppendJournal(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	runID := chi.URLParam(r, "runId")
	var req api.JournalAppendRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxJournalBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Entries) > maxJournalEntries {
		http.Error(w, "too many journal entries", http.StatusBadRequest)
		return
	}
	entries := make([]store.JournalEntry, 0, len(req.Entries))
	for _, e := range req.Entries {
		if e.Key == "" || e.Kind == "" || len(e.Payload) == 0 || e.Seq < 0 {
			http.Error(w, "journal entry needs seq >= 0, key, kind and payload", http.StatusBadRequest)
			return
		}
		if len(e.Payload) > maxJournalPayloadBytes {
			http.Error(w, "journal entry payload too large", http.StatusBadRequest)
			return
		}
		entries = append(entries, store.JournalEntry{Seq: e.Seq, Key: e.Key, Kind: e.Kind, Payload: e.Payload})
	}
	v, err := s.agentRunGuard(r.Context(), agentID, runID, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, runID) {
		return
	}
	err = s.store.AppendRunJournal(r.Context(), runID, req.ClaimEpoch, entries)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrRunFinalized):
		respondRunWriteVerdict(w, runWriteTerminal, runID)
	case errors.Is(err, store.ErrJournalEpoch):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, store.ErrJournalSeq), errors.Is(err, store.ErrJournalConflict):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, store.ErrRunNotFound):
		http.Error(w, "run not found", http.StatusNotFound)
	default:
		slog.Error("append run journal", "runId", runID, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleAgentGetJournal returns a durable run's journal to its owner.
func (s *Server) handleAgentGetJournal(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	runID := chi.URLParam(r, "runId")
	v, err := s.agentRunGuard(r.Context(), agentID, runID, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, runID) {
		return
	}
	epoch, entries, err := s.store.GetRunJournal(r.Context(), runID)
	if errors.Is(err, store.ErrRunNotFound) {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := api.JournalResponse{ClaimEpoch: epoch, Entries: make([]api.JournalEntry, 0, len(entries))}
	for _, e := range entries {
		resp.Entries = append(resp.Entries, api.JournalEntry{Seq: e.Seq, Key: e.Key, Kind: e.Kind, Payload: e.Payload})
	}
	if resp.LogOffsets, err = s.store.GetLogOffsets(r.Context(), runID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if resp.SidecarLogSince, err = s.store.GetSidecarLogSince(r.Context(), runID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

const (
	defaultOrphanedRunsLimit = 10
	maxOrphanedRunsLimit     = 100
)

// handleAgentListOrphanedRuns lists the durable runs awaiting takeover that
// the caller may take over: runs of its stored takeover group that its
// controller-authorized labels and capabilities could have claimed. An agent
// without a group gets an empty list.
func (s *Server) handleAgentListOrphanedRuns(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	limit := defaultOrphanedRunsLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = min(n, maxOrphanedRunsLimit)
	}
	detached := r.URL.Query().Get("kind") == "detached"
	out := []api.OrphanedRun{}
	refs, err := s.store.ListOrphanedRuns(r.Context(), agentID, agentAuthorizedLabels(r), detached, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, ref := range refs {
		out = append(out, api.OrphanedRun{RunID: ref.ID, Detached: ref.Detached, TakeoverAfter: ref.TakeoverAfter})
	}
	writeJSON(w, http.StatusOK, out)
}

// agentAuthorizedLabels returns the calling agent's controller-authorized
// labels, the same set a claim is matched against.
func agentAuthorizedLabels(r *http.Request) []string {
	principal, ok := agentPrincipalFromContext(r.Context())
	if !ok {
		return []string{}
	}
	return append([]string{}, principal.AuthorizedLabels...)
}

// handleAgentTakeoverRun hands a run awaiting takeover to the calling agent.
// It is not owner-guarded: the caller is not the owner until it wins. The
// store decides atomically, so concurrent callers get exactly one winner, and
// applies the claim's label and capability predicate, so an agent can only
// take over a run it could have claimed. Until it wins, the ownership guard of
// the journal and /secrets/fetch keeps it out of the run.
func (s *Server) handleAgentTakeoverRun(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	runID := chi.URLParam(r, "runId")
	epoch, ok, err := s.store.TakeoverRun(r.Context(), runID, agentID, agentAuthorizedLabels(r))
	if err != nil {
		slog.Error("takeover run", "runId", runID, "agentId", agentID, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		s.auditAgentEvent(r, agentID, "run.takeover", runID, http.StatusConflict, nil)
		http.Error(w, "run is not available for takeover", http.StatusConflict)
		return
	}
	s.auditAgentEvent(r, agentID, "run.takeover", runID, http.StatusOK, nil)
	writeJSON(w, http.StatusOK, api.TakeoverResponse{RunID: runID, ClaimEpoch: epoch})
}

// handleAgentRequeueRun puts a run the calling agent owns back in the queue.
// A run whose journal records its pod as ready is refused with 409: steps may
// have run (Ruling T4c). Only durable runs can be requeued through this route:
// a non-durable run's owner is cached by the ownership guard on the premise
// that it never changes, so such a run is refused with 409.
func (s *Server) handleAgentRequeueRun(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	runID := chi.URLParam(r, "runId")
	v, err := s.agentRunGuard(r.Context(), agentID, runID, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, runID) {
		return
	}
	run, err := s.store.GetRun(r.Context(), runID)
	if errors.Is(err, store.ErrRunNotFound) {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !run.Durable {
		http.Error(w, "run is not durable and cannot be requeued by the agent", http.StatusConflict)
		return
	}
	requeued, err := s.store.RequeueClaimedDurableRun(r.Context(), runID, agentID)
	if errors.Is(err, store.ErrRequeueAfterPodReady) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		slog.Error("requeue run", "runId", runID, "agentId", agentID, "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Durable runs are never cached; dropping the entry is cheap insurance
	// that no ownership cached on this replica outlives the requeue.
	s.claimedBy.forget(runID)
	writeJSON(w, http.StatusOK, map[string]bool{"requeued": requeued})
}
