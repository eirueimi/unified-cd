package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/go-chi/chi/v5"
)

// handleAgentRegister registers or updates an agent.
func (s *Server) handleAgentRegister(w http.ResponseWriter, r *http.Request) {
	var req api.AgentRegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.AgentID == "" {
		http.Error(w, "agentId is required", http.StatusBadRequest)
		return
	}
	principal, ok := agentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if req.AgentID != principal.AgentID {
		s.recordAgentAuth("access", "failure", "policy")
		http.Error(w, "agent identity mismatch", http.StatusForbidden)
		return
	}
	labels := append([]string(nil), principal.AuthorizedLabels...)
	// Capabilities are the agent's own runtime auto-detection (native; container
	// if a container runtime is present) — a technical advertisement of what it
	// can run, not an authorization boundary. Trust the authenticated agent's
	// self-report, validated against the known vocabulary below. (Labels, by
	// contrast, remain controller-authorized above.)
	capabilities := append([]string(nil), req.Capabilities...)
	// Validate every advertised capability against the known vocabulary before
	// persisting. An unrecognized capability string would silently never match
	// any run's required_caps (or worse, mean something unintended), so reject
	// the whole registration rather than accept a partially-bogus set.
	for _, c := range capabilities {
		if !dsl.ValidCapability(c) {
			http.Error(w, "unknown capability: "+c, http.StatusBadRequest)
			return
		}
	}
	// Store the implied capabilities too (pod implies securitycontext), so an
	// agent that predates securitycontext keeps claiming what it always could.
	capabilities = dsl.NormalizeCapabilities(capabilities)
	// Use an empty slice when labels is nil to avoid a NULL constraint violation.
	if labels == nil {
		labels = []string{}
	}
	// Volumes are the agent's own declaration, like capabilities: the
	// controller keeps no volume state of its own and routes runs by whatever
	// the agent last advertised. A full registration replaces the set, so a
	// volume removed from the agent's config stops attracting runs.
	//
	// Controller-declared volumes arrive later, on the heartbeat. An agent that
	// has not received its set yet (VolumesKnown false) and declares none must
	// not wipe the stored list, so it is kept; an older agent that still lists
	// volumes from its own config keeps the replace semantics.
	volumes := req.Volumes
	if !req.VolumesKnown && len(volumes) == 0 {
		existing, err := s.store.GetAgent(r.Context(), req.AgentID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if existing != nil {
			volumes = existing.Volumes
		}
	}
	if err := s.store.UpsertAgent(r.Context(), req.AgentID, req.Hostname, req.OS, req.Version, labels, capabilities, volumes, req.Env); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	group, _ := takeoverGroup(req.AgentID, req.AgentName) // "" clears it when not eligible
	if err := s.store.SetAgentTakeoverGroup(r.Context(), req.AgentID, group); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// heartbeatReconcileGrace is how long a Running run must have sat claimed
// before an absent-from-the-reported-set heartbeat is allowed to fail it.
// Protects a run the agent only just claimed from being reaped before the
// agent's next heartbeat has had a chance to report it as active.
const heartbeatReconcileGrace = 60 * time.Second

// handleAgentHeartbeat handles POST /api/v1/agents/{agentId}/heartbeat.
// Refreshes the agent's last_seen_at so a busy (non-polling) agent is not
// considered dead by the stuck-run reaper / stale-agent cleanup.
//
// A live agent (built after active-run tracking was added) additionally
// sends a JSON body reporting the run IDs it currently considers active,
// even when that set is empty. When a body is present, any Running run this
// controller has claimed to the agent, that is absent from the reported
// set, and that has sat claimed past heartbeatReconcileGrace, is failed as
// orphaned (e.g. the agent process restarted and forgot about it, or the
// run's goroutine died silently) — mirroring the stuck-run reaper's
// failOrphanedRun semantics but reacting on the agent's own heartbeat
// instead of waiting for last_seen_at staleness.
//
// The body may also carry the agent's storage reading (HeartbeatRequest.Storage).
// It is persisted on every beat, and a beat without one (a legacy agent, a
// bodyless or undecodable body) clears what is held, so an agent that stops
// reporting loses its series. A failed write is logged and never fails the beat.
//
// A legacy agent (built before active-run tracking) sends no body at all,
// so reconcile is gated on BODY PRESENCE (r.ContentLength != 0), not on the
// decoded slice being non-nil: a live agent with zero active runs still
// sends `{"activeRunIds":[]}` (ContentLength > 0) and must reconcile (fail
// all of its stale runs), which a nil-slice check would wrongly skip. A
// decode error or missing body is treated the same as "unknown" and simply
// skips reconcile for this heartbeat — it never fails the heartbeat itself.
//
// The answer is 200 with an api.HeartbeatResponse: the AgentVolumes this
// agent should offer, computed from its authorized labels. The body may also
// carry the agent's volume status (HeartbeatRequest.VolumeStatus), replaced on
// every beat like the storage reading. If the volume definitions cannot be
// read the answer is 503 with no body, so the agent keeps its last set rather
// than treating an error as an empty one.
func (s *Server) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	// The desired set is computed from the principal's authorized labels. Without
	// a principal there is no label set to compute from, and an empty one would
	// deliver a set the agent could treat as complete (and reclaim against), so
	// refuse before doing anything else.
	principal, ok := agentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	recreated, err := s.store.TouchAgent(r.Context(), agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if recreated {
		// The agent is alive and heartbeating but its inventory row had been
		// removed — a state that used to be entirely invisible (the bare UPDATE
		// matched zero rows, this handler still answered 204, and the reaper
		// meanwhile treated the missing row as proof of death). The heartbeat now
		// restores the row; say so, because the deletion itself is still worth an
		// operator's attention (a duplicate-ID sibling deregistering, or a manual
		// DELETE /api/v1/agents/{id} against a live agent).
		slog.Warn("agent heartbeat re-created a missing inventory row; the agent is alive but something deleted its agents row",
			"agentId", agentID)
	}

	// storage stays nil for a bodyless or undecodable beat; SetAgentStorage is
	// called with it regardless (see below).
	var storage *api.AgentStorage
	var volumeStatus []api.AgentVolumeStatus
	if r.ContentLength != 0 {
		var req api.HeartbeatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			storage = req.Storage
			volumeStatus = req.VolumeStatus
			reported := map[string]struct{}{}
			for _, id := range req.ActiveRunIDs {
				reported[id] = struct{}{}
			}
			// A run the agent reports active and still owns is being driven:
			// if it was flagged awaiting takeover while the agent's heartbeat
			// was late (a controller outage, a partition), un-flag it so no
			// other agent takes it over and the takeover timeout does not
			// fail it under its live owner.
			if cleared, err := s.store.ClearTakeoverForOwner(r.Context(), agentID, req.ActiveRunIDs); err != nil {
				slog.Warn("heartbeat: failed to clear takeover flags of the agent's active runs", "agentId", agentID, "error", err)
			} else {
				for _, id := range cleared {
					slog.Info("heartbeat: durable run's owner is alive again; takeover cancelled", "runId", id, "agentId", agentID)
				}
			}
			ids, err := s.store.ListReconcilableRunIDsByAgent(r.Context(), agentID, heartbeatReconcileGrace)
			if err == nil {
				for _, id := range ids {
					if _, ok := reported[id]; ok {
						continue
					}
					if _, ferr := orphanRun(r.Context(), s.store, id); ferr != nil {
						slog.Warn("heartbeat reconcile: fail orphaned run", "runID", id, "error", ferr)
					}
				}
			}

			// PodBindings is only ever non-empty from a Kubernetes agent (see
			// its doc comment); a host agent's heartbeat always has a nil map
			// here, so this loop is a no-op for it — same shape as
			// req.ActiveRunIDs being empty above. Recorded best-effort: a
			// failed upsert must not fail the heartbeat itself (the agent
			// would otherwise be marked stale over a store hiccup), and the
			// NEXT heartbeat re-asserts the same binding, so a single dropped
			// write self-heals within one more interval. See
			// internal/controller/object_requester.go's
			// authenticateObjectSidecar for the reader side.
			// PodBindingSets (every Pod of a run) wins over PodBindings (the old
			// one-Pod report) for a run present in both.
			// Sidecar presign authority is "the Pod UID is bound to the run", so
			// only runs this agent currently owns may be bound: otherwise a
			// compromised agent could bind its own Pod to another agent's run.
			owned := map[string]bool{}
			ownsRun := func(runID string) bool {
				if v, ok := owned[runID]; ok {
					return v
				}
				ok, err := s.agentHoldsActiveRun(r.Context(), agentID, runID)
				if err != nil {
					slog.Warn("heartbeat: failed to verify run ownership for pod binding", "runId", runID, "error", err)
					ok = false
				} else if !ok {
					slog.Warn("heartbeat: dropping pod binding for a run this agent does not own", "runId", runID, "agentId", agentID)
				}
				owned[runID] = ok
				return ok
			}
			for runID, pods := range req.PodBindingSets {
				if !ownsRun(runID) {
					continue
				}
				bindings := make([]store.RunPodBinding, 0, len(pods))
				for _, pod := range pods {
					bindings = append(bindings, store.RunPodBinding{PodName: pod.PodName, PodUID: pod.PodUID})
				}
				if err := s.store.ReplaceRunPodBindings(r.Context(), runID, bindings); err != nil {
					slog.Warn("heartbeat: failed to record run/pod bindings", "runId", runID, "error", err)
				}
			}
			for runID, binding := range req.PodBindings {
				if _, ok := req.PodBindingSets[runID]; ok {
					continue
				}
				if !ownsRun(runID) {
					continue
				}
				if err := s.store.UpsertRunPodBinding(r.Context(), runID, binding.PodName, binding.PodUID); err != nil {
					slog.Warn("heartbeat: failed to record run/pod binding", "runId", runID, "pod", binding.PodName, "error", err)
				}
			}
		}
	}

	// Replace the stored reading on EVERY beat, with nil when this one carried
	// none, so an agent that stops reporting (a downgrade, or a measurement
	// that gave up) loses its series instead of keeping the last reading alive
	// for as long as it keeps heartbeating. Best-effort like the pod bindings
	// above, and for the same reason: liveness matters more than a metric, and
	// the next beat writes the reading again.
	if err := s.store.SetAgentStorage(r.Context(), agentID, storage); err != nil {
		slog.Warn("heartbeat: failed to record agent storage", "agentId", agentID, "error", err)
	}
	// Same replace-on-every-beat rule and best-effort handling as the storage
	// reading: a beat that carries no status clears the stored one.
	if err := s.store.SetAgentVolumeStatus(r.Context(), agentID, volumeStatus); err != nil {
		slog.Warn("heartbeat: failed to record agent volume status", "agentId", agentID, "error", err)
	}

	resp, err := s.desiredVolumes(r.Context(), principal.AuthorizedLabels)
	if err != nil {
		slog.Warn("heartbeat: failed to list agent volumes", "agentId", agentID, "error", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// desiredVolumes computes the AgentVolume set an agent with the given
// authorized labels should offer. The set is sorted by name and never nil; the
// revision is the hex SHA-256 of its JSON encoding.
func (s *Server) desiredVolumes(ctx context.Context, agentLabels []string) (api.HeartbeatResponse, error) {
	recs, err := s.store.ListAgentVolumes(ctx)
	if err != nil {
		return api.HeartbeatResponse{}, err
	}
	vols := []api.DesiredVolume{}
	for _, rec := range recs {
		var spec dsl.AgentVolumeSpec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			// Never skip: a set missing a volume would look complete to the agent
			// and could make it reclaim that volume's data. Fail the beat instead
			// so the agent keeps its last set.
			slog.Warn("heartbeat: AgentVolume has an unreadable stored spec", "name", rec.Name, "error", err)
			return api.HeartbeatResponse{}, fmt.Errorf("agent volume %q: unreadable stored spec: %w", rec.Name, err)
		}
		if !dsl.AgentVolumeMatches(spec.AgentSelector, agentLabels) {
			continue
		}
		reclaim := spec.ReclaimPolicy
		if reclaim == "" {
			reclaim = dsl.ReclaimRetain
		}
		vols = append(vols, api.DesiredVolume{
			Name: rec.Name, Mode: spec.Mode, Size: spec.Size,
			StorageClassName: spec.StorageClassName, ReclaimPolicy: reclaim,
		})
	}
	sort.Slice(vols, func(i, j int) bool { return vols[i].Name < vols[j].Name })
	canonical, err := json.Marshal(vols)
	if err != nil {
		return api.HeartbeatResponse{}, err
	}
	sum := sha256.Sum256(canonical)
	return api.HeartbeatResponse{Volumes: vols, Revision: hex.EncodeToString(sum[:])}, nil
}

// handleAgentClaim is the endpoint for agents to pick up a Queued Run.
// Long-polls until a Run is available or the timeout is reached.
func (s *Server) handleAgentClaim(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	// kind=detached claims from the detached pool (spec.detached); anything else
	// (including absent) claims normal runs, preserving legacy agent behavior.
	detached := r.URL.Query().Get("kind") == "detached"
	const maxClaimTimeout = 60 * time.Second
	const claimPollInterval = 1 * time.Second
	timeout, err := time.ParseDuration(r.URL.Query().Get("timeout"))
	if err != nil || timeout <= 0 || timeout > maxClaimTimeout {
		timeout = maxClaimTimeout
	}
	principal, ok := agentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	agentLabels := append([]string(nil), principal.AuthorizedLabels...)

	// The body is optional: an agent that predates busy-volume reporting, and
	// a detached claim, send none. Read it once, before the long poll, rather
	// than on every iteration of it.
	claimReq, ok := readClaimRequest(w, r)
	if !ok {
		return
	}
	// The capability set is stored when supplied, so hold it to the same
	// vocabulary registration does: a string outside it would never match any
	// run's required_caps and would hide the agent's real set behind a bogus one.
	for _, c := range claimReq.Capabilities {
		if !dsl.ValidCapability(c) {
			http.Error(w, "unknown capability: "+c, http.StatusBadRequest)
			return
		}
	}

	// Upsert the agent's registration record on every claim so an agent that is
	// actively claiming/running jobs always (re)appears in inventory (agent list /
	// UI Agents page), even if it was never explicitly registered or the controller
	// DB was reset out from under a still-running agent. This is best-effort: a
	// failure here must not fail the claim itself.
	if err := s.store.UpsertAgentOnClaim(r.Context(), agentID, "", "", "", agentLabels, dsl.NormalizeCapabilities(claimReq.Capabilities), claimReq.Volumes, claimReq.VolumesKnown, nil); err != nil {
		slog.Warn("agent claim: failed to upsert agent registration", "agentId", agentID, "error", err)
	}

	// Restore the takeover group like the capabilities above: a heartbeat can
	// recreate the row without it, and a durable claim needs it.
	if claimReq.AgentName != "" {
		group, _ := takeoverGroup(agentID, claimReq.AgentName)
		if err := s.store.SetAgentTakeoverGroup(r.Context(), agentID, group); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	// Routing follows what the agent reports ready, never the stored list. A
	// claim that has not received its controller-declared set (VolumesKnown
	// false) and lists no volumes — a new agent before its first applied
	// heartbeat, a restart while the controller was down, an older agent with
	// no config volumes — offers none. The stored agents.volumes list is kept
	// above for display, so mask every name in it as busy for this claim.
	busyVolumes := claimReq.BusyVolumes
	if !detached && !claimReq.VolumesKnown && len(claimReq.Volumes) == 0 {
		stored, err := s.store.GetAgent(r.Context(), agentID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if stored != nil && len(stored.Volumes) > 0 {
			busyVolumes = append(append([]string(nil), busyVolumes...), stored.Volumes...)
		}
	}

	deadline := time.Now().Add(timeout)
	for {
		// Return an empty response immediately during shutdown (prevents errors before the DB connection closes).
		select {
		case <-s.shutdownCh:
			writeJSON(w, http.StatusOK, api.ClaimResponse{})
			return
		default:
		}

		var claimed *store.ClaimedRun
		if detached {
			claimed, err = s.store.ClaimNextRunDetached(r.Context(), agentID, agentLabels)
		} else {
			claimed, err = s.store.ClaimNextRun(r.Context(), agentID, agentLabels, busyVolumes)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if claimed != nil {
			// Merge the global Vars manifests here, after the claim succeeded
			// (so an idle long-poll does not query them every second) and once
			// per claimed run — a manifest applied before this point affects
			// this run, one applied after it does not. The job's own spec.vars
			// is overlaid inside buildClaimResponse, which already has the
			// parsed spec, so nothing re-parses it here.
			globalVars, verr := mergedGlobalVars(r.Context(), s.store)
			var corrupt *corruptVarsError
			if verr != nil && !errors.As(verr, &corrupt) {
				// A TRANSIENT failure: the store call itself errored, e.g. a
				// database blip in the milliseconds since the claim.
				//
				// ClaimNextRun already flipped this run to Running in the same SQL
				// statement, so a 500 here would strand it Running forever: the
				// claiming agent is alive and heartbeating, so ListStuckRuns'
				// last_seen_at predicate would never select it for reaping. But
				// failing a user's run outright over a blip is too harsh, and
				// unlike the two deterministic errors below, retrying CAN succeed.
				// Requeueing preserves both properties: nothing is stranded, and
				// the run gets claimed again (it loses nothing by going back; see
				// RequeueClaimedRun). Only if the requeue ITSELF fails is failing
				// the run the lesser evil, because then nothing else will move it.
				s.requeueAfterClaimFailure(r.Context(), claimed.ID, agentID, "load global vars", verr)
				writeJSON(w, http.StatusOK, api.ClaimResponse{})
				return
			}
			// A corrupt stored manifest falls through to the fail path below
			// instead: it is deterministic, and requeueing it would stall every
			// claim in the fleet rather than one run (see corruptVarsError).
			resp, cerr := api.ClaimResponse{}, verr
			if cerr == nil {
				resp, cerr = buildClaimResponse(claimed, globalVars)
				if cerr == nil {
					resp.Run = s.claimRunMeta(r.Context(), claimed.Run)
				}
			}
			if cerr != nil {
				// ClaimNextRun already flipped this run to Running in the same SQL
				// statement, so leaving it as-is here would strand it Running forever:
				// the claiming agent is alive and heartbeating, so ListStuckRuns'
				// last_seen_at predicate would never select it for reaping. Both
				// errors that reach here are deterministic — buildClaimResponse is
				// pure computation over the already-stored spec bytes (e.g. the
				// pre-migration runsIn guard, or a container image whose
				// {{ .Vars.X }} names an undefined key), and a corrupt vars manifest decodes
				// the same way on every claim — so retrying can never succeed
				// either; fail fast, with the reason on the run, rather than treat
				// it as transient.
				if _, logErr := s.store.AppendLog(r.Context(), claimed.ID, -1, "stderr", time.Now().UTC(), cerr.Error()); logErr != nil {
					slog.Error("agent claim: append claim-build failure reason", "runId", claimed.ID, "error", logErr)
				}
				if failErr := failOrphanedRun(r.Context(), s.store, claimed.ID); failErr != nil {
					slog.Error("agent claim: mark failed after claim build error", "runId", claimed.ID, "error", failErr)
				}
				writeJSON(w, http.StatusOK, api.ClaimResponse{})
				return
			}
			resp.MatrixMaxCombinations = s.cfg.MatrixMaxCombinations
			if claimed.Durable {
				// claimed.Durable shadows the embedded Run.Durable; only the
				// outer field is set by the store.
				resp.Durable = true
				resp.ClaimEpoch = claimed.ClaimEpoch
				if err := s.writeClaimSnapshot(r.Context(), claimed.ID, resp); err != nil {
					s.requeueAfterClaimFailure(r.Context(), claimed.ID, agentID, "write claim snapshot", err)
					writeJSON(w, http.StatusOK, api.ClaimResponse{})
					return
				}
			}
			s.customRunClaimed(r.Context(), claimed)
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if time.Now().After(deadline) || r.Context().Err() != nil {
			writeJSON(w, http.StatusOK, api.ClaimResponse{})
			return
		}
		select {
		case <-s.shutdownCh:
			// Return an empty response immediately on shutdown to release the agent.
			writeJSON(w, http.StatusOK, api.ClaimResponse{})
			return
		case <-r.Context().Done():
			writeJSON(w, http.StatusOK, api.ClaimResponse{})
			return
		case <-time.After(claimPollInterval):
		}
	}
}

// requeueAfterClaimFailure undoes a claim whose follow-up work failed
// transiently (what names that work, cause is its error): ClaimNextRun already
// flipped the run to Running, so it is requeued rather than stranded, and
// failed outright only when even the requeue fails. See the vars-load case in
// handleAgentClaim for the reasoning behind each branch.
func (s *Server) requeueAfterClaimFailure(ctx context.Context, runID, agentID, what string, cause error) {
	slog.Error("agent claim: "+what+" failed; requeueing run", "runId", runID, "error", cause)
	requeued, rqErr := s.store.RequeueClaimedRun(ctx, runID, agentID)
	if rqErr != nil {
		slog.Error("agent claim: requeue after "+what+" failure", "runId", runID, "error", rqErr)
		if _, logErr := s.store.AppendLog(ctx, runID, -1, "stderr", time.Now().UTC(), cause.Error()); logErr != nil {
			slog.Error("agent claim: append "+what+" failure reason", "runId", runID, "error", logErr)
		}
		if failErr := failOrphanedRun(ctx, s.store, runID); failErr != nil {
			slog.Error("agent claim: mark failed after failed requeue", "runId", runID, "error", failErr)
		}
	} else if !requeued {
		// The CAS matched no row. The BENIGN reading is that the
		// run left Running in the interim — a cancel is the only
		// writer that does that here — and then there is nothing
		// to requeue and nothing to fix.
		//
		// Any other reading leaves the run sitting Running with
		// this agent's id on it and nobody coming back for it:
		// the agent has been handed an empty claim and will not
		// execute it, and ListStuckRuns' last_seen_at predicate
		// never selects a run whose claiming agent is alive and
		// heartbeating. Discarding this bool made those two cases
		// indistinguishable AND invisible. Failing the run here
		// would terminalize the benign case, so this logs rather
		// than acts — but it logs, so a stranded run has a record
		// naming it.
		slog.Warn("agent claim: requeue after "+what+" failure matched no row; "+
			"the run either left Running in the interim (e.g. cancelled) or is now stranded Running with no agent executing it",
			"runId", runID, "agentId", agentID)
	}
}

// maxClaimBodyBytes bounds the claim request body. The only field is a list of
// volume names and absolute paths an agent holds, which is a few hundred bytes
// at most; the cap just keeps a hostile or broken agent from streaming
// something large at an endpoint that is polled continuously.
const maxClaimBodyBytes = 1 << 20

// readClaimRequest decodes the optional claim body. An absent or empty body is
// the zero request. A malformed one is rejected with 400 and ok=false, having
// already written the response.
func readClaimRequest(w http.ResponseWriter, r *http.Request) (req api.ClaimRequest, ok bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return req, true
	}
	body := http.MaxBytesReader(w, r.Body, maxClaimBodyBytes)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return api.ClaimRequest{}, true
		}
		http.Error(w, "invalid claim body: "+err.Error(), http.StatusBadRequest)
		return api.ClaimRequest{}, false
	}
	// Read to the end. The server only notices a client that disconnects while
	// the handler long-polls (r.Context() is cancelled) once the body has been
	// consumed; a decoder can stop just short of EOF, and a drained claim
	// would then hold its connection for the full timeout.
	_, _ = io.Copy(io.Discard, body)
	return req, true
}

// corruptVarsError marks a stored Vars manifest whose spec will not decode.
// It exists to separate the two failure kinds mergedGlobalVars can hit, which
// need opposite handling at the claim site.
//
// This one is DETERMINISTIC: every later claim reads the same bytes and fails
// the same way. And mergedGlobalVars reads EVERY manifest on EVERY claim,
// whichever run is being claimed — so requeueing it would put every claim in
// the fleet into a silent retry loop where no run ever fails, nothing looks
// broken, and the whole system stalls. Failing the claiming run instead costs
// one run and puts the offending manifest's name in that run's own log, where
// an operator can find it.
//
// Reaching this state means bypassing the write paths — handleApplyVars and the
// AppSource sync both marshal an already-validated dsl.VarsSpec — so it takes a
// migration, a manual database edit, or a future writer. The classification is
// explicit rather than assumed because the blast radius is the whole fleet.
type corruptVarsError struct {
	name string
	err  error
}

func (e *corruptVarsError) Error() string {
	return fmt.Sprintf("vars manifest %q is stored corrupt and cannot be decoded "+
		"(fix or delete it — every claim reads it): %v", e.name, e.err)
}

func (e *corruptVarsError) Unwrap() error { return e.err }

// mergedGlobalVars loads every global Vars manifest and flattens them into one
// map. ListVars is sorted by name, so two globals that somehow both define a
// key (the apply-time collision check should have prevented it) resolve
// deterministically rather than by database order.
//
// The two error kinds are distinguishable by design: a store error comes back
// as-is (transient — the caller requeues), a decode error comes back wrapped in
// *corruptVarsError (deterministic — the caller fails the run). A corrupt
// manifest is never skipped: continuing without it would run jobs missing the
// variables they expect, silently, which is the one outcome this feature avoids
// everywhere else.
func mergedGlobalVars(ctx context.Context, st store.Store) (map[string]string, error) {
	recs, err := st.ListVars(ctx)
	if err != nil {
		return nil, err
	}
	merged := make(map[string]string)
	for _, rec := range recs {
		var spec dsl.VarsSpec
		if err := json.Unmarshal(rec.Spec, &spec); err != nil {
			return nil, &corruptVarsError{name: rec.Name, err: err}
		}
		for k, v := range spec.Vars {
			merged[k] = v
		}
	}
	return merged, nil
}

// claimRunMeta builds the run-level metadata sent with a claim. A failed
// parent lookup is logged and leaves Parent nil: metadata must not fail a claim.
func (s *Server) claimRunMeta(ctx context.Context, run api.Run) *api.ClaimRunMeta {
	meta := &api.ClaimRunMeta{
		CreatedAt:      run.CreatedAt,
		TriggeredBy:    run.TriggeredBy,
		Trigger:        run.Trigger,
		ScheduledAt:    run.ScheduledAt,
		DisplayName:    run.DisplayName,
		JobLabels:      run.JobLabels,
		JobAnnotations: run.JobAnnotations,
	}
	if run.Trigger == api.TriggerReplay {
		meta.ReplayOf = strings.TrimPrefix(run.TriggeredBy, "replay:")
	}
	if base := strings.TrimRight(s.cfg.ExternalURL, "/"); base != "" {
		meta.URL = base + "/ui/#/runs/" + run.ID
	}
	parent, err := s.store.GetRunParent(ctx, run.ID)
	if err != nil {
		slog.Warn("claim: get run parent failed", "runId", run.ID, "error", err)
	} else {
		meta.Parent = parent
	}
	return meta
}

// buildClaimResponse constructs a ClaimResponse from a ClaimedRun.
// Includes each step's Outputs/Call information and the Job-level output declarations.
//
// globalVars is the already-merged map of every global Vars manifest, built by
// the caller (mergedGlobalVars) — buildClaimResponse stays a pure function of
// its inputs, with no store access of its own. The job's own spec.vars is
// overlaid here, on the spec this function already parses, so that nearest
// scope wins: a job overriding a global is normal and silent. globalVars is
// never mutated.
func buildClaimResponse(c *store.ClaimedRun, globalVars map[string]string) (api.ClaimResponse, error) {
	var spec dsl.Spec
	if err := json.Unmarshal(c.Spec, &spec); err != nil {
		return api.ClaimResponse{}, err
	}

	if err := rejectPreMigrationRunsIn(c.JobName, spec.Steps); err != nil {
		return api.ClaimResponse{}, err
	}
	if err := rejectPreMigrationRunsIn(c.JobName, spec.Finally); err != nil {
		return api.ClaimResponse{}, err
	}

	// A job stored before the rule existed may still read {{ .Secrets.* }} in a
	// cache key or matrix source: that secret is never fetched, so the field
	// would render empty and the run would succeed on a wrong key. Fail the
	// claim instead (apply and the git resolver reject the same text).
	if err := dsl.ValidateNoSecretExpansions(spec); err != nil {
		return api.ClaimResponse{}, err
	}

	// Merge the globals, then the job's own spec.vars over them: nearest scope
	// wins. Always a non-nil map, so the agent never has to special-case a
	// missing one.
	vars := make(map[string]string, len(globalVars)+len(spec.Vars))
	for k, v := range globalVars {
		vars[k] = v
	}
	for k, v := range spec.Vars {
		vars[k] = v
	}

	// Container images may carry {{ .Params.X }} / {{ .Vars.X }}. Expand them
	// here, once, so both agents receive final image names. The expansion
	// copies what it rewrites; the parsed spec is left as written. Strict: an
	// undefined key or an invalid result fails the run (see the claim handler).
	// The expansion also covers podTemplate.resolved (the named-template
	// snapshot), which travels to the agent inside podTemplate.
	podTemplate, err := dsl.ExpandPodTemplateImages(spec.PodTemplate, c.Params, vars)
	if err != nil {
		return api.ClaimResponse{}, err
	}

	resp := api.ClaimResponse{
		RunID:          c.ID,
		JobName:        c.JobName,
		Params:         c.Params,
		Vars:           vars,
		TimeoutMinutes: spec.TimeoutMinutes,
		PodTemplate:    podTemplate,
		Native:         spec.Native,
		CleanWorkspace: spec.CleanWorkspace,
	}

	// The stored spec still holds the volume names as the job wrote them; the
	// run was routed on their expansion (see tryQueueRun), so hand the agent
	// that same expansion. Expanding against the run's own params is
	// deterministic, so this cannot disagree with what routing saw.
	volumes, err := dsl.ExpandVolumes(spec.Volumes, c.Params)
	if err != nil {
		return api.ClaimResponse{}, fmt.Errorf("expand spec.volumes: %w", err)
	}
	resp.Volumes = volumes

	for _, o := range spec.Params.Outputs {
		resp.JobOutputs = append(resp.JobOutputs, o.Name)
	}

	secretsNeeded := map[string]struct{}{}
	stepIdx := 0 // flat step counter across steps and finally

	resp.Stages, err = buildStages(spec.Steps, &stepIdx, secretsNeeded, spec.Shell)
	if err != nil {
		return api.ClaimResponse{}, err
	}
	resp.Finally, err = buildStages(spec.Finally, &stepIdx, secretsNeeded, spec.Shell)
	if err != nil {
		return api.ClaimResponse{}, err
	}

	if err := expandScopeImages(resp.Stages, c.Params, vars); err != nil {
		return api.ClaimResponse{}, err
	}
	if err := expandScopeImages(resp.Finally, c.Params, vars); err != nil {
		return api.ClaimResponse{}, err
	}

	for name := range secretsNeeded {
		resp.SecretsNeeded = append(resp.SecretsNeeded, name)
	}
	return resp, nil
}

// expandScopeImages expands the runsIn.image a uses: step carried into its
// ScopeImage (see internal/gittemplate/inline.go), in place on the freshly
// built claim steps, including parallel sub-steps.
func expandScopeImages(stages []api.ClaimStage, params, vars map[string]string) error {
	expand := func(cs *api.ClaimStep) error {
		if cs.ScopeImage == "" {
			return nil
		}
		img, err := dsl.ExpandImage(cs.ScopeImage, params, vars)
		if err != nil {
			return fmt.Errorf("step %q runsIn.image %q: %w", cs.Name, cs.ScopeImage, err)
		}
		cs.ScopeImage = img
		return nil
	}
	for i := range stages {
		if stages[i].Step != nil {
			if err := expand(stages[i].Step); err != nil {
				return err
			}
		}
		for j := range stages[i].Parallel {
			if err := expand(&stages[i].Parallel[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

// secretNamesForRun recomputes the set of secret names a run's spec
// references. SecretsNeeded is NOT persisted — the claim handler computes it
// as a side effect of buildStages and returns it only in the claim response
// (see buildClaimResponse above) — so the agent secrets-fetch path
// recomputes it from the run's stored spec rather than trusting the names
// the caller asks for. Mirrors buildClaimResponse's load (GetRunSpec, the
// raw job spec bytes) and unmarshal (dsl.Spec) exactly, so the fetch path
// and the claim path can never disagree about what a run "needs".
//
// It deliberately reuses buildStages, which is what populates secretsNeeded
// on the claim path: any future step shape that can carry a secret reference
// is then covered here automatically.
func (s *Server) secretNamesForRun(ctx context.Context, runID string) (map[string]struct{}, error) {
	specBytes, err := s.store.GetRunSpec(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("load run spec %s: %w", runID, err)
	}
	var spec dsl.Spec
	if err := json.Unmarshal(specBytes, &spec); err != nil {
		return nil, fmt.Errorf("parse run spec %s: %w", runID, err)
	}
	needed := map[string]struct{}{}
	stepIdx := 0 // flat step counter across steps and finally, mirroring buildClaimResponse
	if _, err := buildStages(spec.Steps, &stepIdx, needed, spec.Shell); err != nil {
		return nil, err
	}
	if _, err := buildStages(spec.Finally, &stepIdx, needed, spec.Shell); err != nil {
		return nil, err
	}
	return needed, nil
}

// rejectPreMigrationRunsIn guards against a job that was applied before the
// 2026-07-08 job-isolation release, whose stored spec JSON may still carry a
// step-level runsIn: (image/container) on a non-uses step. Step-level
// runsIn: was removed from the DSL (see dsl.checkStepExecTarget); apply-time
// validation now rejects it on new applies, but a job stored before the
// migration was never re-validated, so its persisted JSON can still contain
// the removed field. buildOneClaimStep has no wire field for it, so without
// this guard the step would silently run on the default runner/container
// instead of the image/container the job author declared — a silent
// semantic drift. A uses: entry's runsIn.image is still legal (validated at
// apply time) and is intentionally not re-checked here.
func rejectPreMigrationRunsIn(jobName string, entries []dsl.StepEntry) error {
	for _, entry := range entries {
		if len(entry.Parallel) > 0 {
			for _, st := range entry.Parallel {
				if st.RunsIn != nil && st.Uses == nil {
					return fmt.Errorf("job %q: step %q uses the removed step-level runsIn: — set step-level container: (referencing a podTemplate container) instead", jobName, st.Name)
				}
			}
			continue
		}
		if entry.RunsIn != nil && entry.Uses == nil {
			return fmt.Errorf("job %q: step %q uses the removed step-level runsIn: — set step-level container: (referencing a podTemplate container) instead", jobName, entry.Name)
		}
	}
	return nil
}

// buildStages compiles a list of StepEntry into ClaimStages, advancing the
// shared flat step index and collecting referenced secret names. jobShell is
// the job-level spec.shell default (may be nil); it applies identically to
// top-level steps, parallel: sub-steps, and finally: steps — buildStages is
// used for all three (see buildClaimResponse).
func buildStages(entries []dsl.StepEntry, stepIdx *int, secretsNeeded map[string]struct{}, jobShell []string) ([]api.ClaimStage, error) {
	stages := make([]api.ClaimStage, 0, len(entries))
	for stageIdx, entry := range entries {
		if len(entry.Parallel) > 0 {
			stage := api.ClaimStage{Parallel: make([]api.ClaimStep, 0, len(entry.Parallel))}
			for _, st := range entry.Parallel {
				cs := buildOneClaimStep(*stepIdx, stageIdx, stepToStepEntry(st), jobShell)
				stage.Parallel = append(stage.Parallel, cs)
				if err := collectSecretNames(st.Run, secretsNeeded); err != nil {
					return stages, fmt.Errorf("step %q run: %w", st.Name, err)
				}
				for key, value := range st.Env {
					if err := collectSecretNames(value, secretsNeeded); err != nil {
						return stages, fmt.Errorf("step %q env %q: %w", st.Name, key, err)
					}
				}
				*stepIdx++
			}
			stages = append(stages, stage)
		} else {
			cs := buildOneClaimStep(*stepIdx, stageIdx, entry, jobShell)
			if err := collectSecretNames(entry.Run, secretsNeeded); err != nil {
				return stages, fmt.Errorf("step %q run: %w", entry.Name, err)
			}
			for key, value := range entry.Env {
				if err := collectSecretNames(value, secretsNeeded); err != nil {
					return stages, fmt.Errorf("step %q env %q: %w", entry.Name, key, err)
				}
			}
			stages = append(stages, api.ClaimStage{Step: &cs})
			*stepIdx++
		}
	}
	return stages, nil
}

// stepToStepEntry converts a dsl.Step (used inside parallel: blocks) into the
// equivalent dsl.StepEntry so it can go through buildOneClaimStep and receive
// the same foreach/matrix normalization as top-level steps.
func stepToStepEntry(st dsl.Step) dsl.StepEntry {
	return dsl.StepEntry{
		Name: st.Name, If: st.If, Env: st.Env, Run: st.Run,
		Outputs: st.Outputs, Call: st.Call, Uses: st.Uses, Cache: st.Cache,
		UploadArtifact: st.UploadArtifact, DownloadArtifact: st.DownloadArtifact,
		Post: st.Post, ContinueOnError: st.ContinueOnError, Container: st.Container,
		ScopeID:             st.ScopeID,
		ScopeImage:          st.ScopeImage,
		ScopeResourceLimits: st.ScopeResourceLimits,
		TimeoutMinutes:      st.TimeoutMinutes, Retry: st.Retry, Foreach: st.Foreach, Matrix: st.Matrix,
		Approval: st.Approval,
		Shell:    st.Shell,
	}
}

func buildOneClaimStep(stepIdx, stageIdx int, entry dsl.StepEntry, jobShell []string) api.ClaimStep {
	cs := api.ClaimStep{
		Index:               stepIdx,
		StageIndex:          stageIdx,
		Name:                entry.Name,
		If:                  entry.If,
		Env:                 entry.Env,
		Run:                 entry.Run,
		Outputs:             entry.Outputs,
		Cache:               entry.Cache,
		ContinueOnError:     entry.ContinueOnError,
		Container:           entry.Container,
		ScopeID:             entry.ScopeID,
		ScopeImage:          entry.ScopeImage,
		ScopeResourceLimits: entry.ScopeResourceLimits,
		TimeoutMinutes:      entry.TimeoutMinutes,
		Retry:               entry.Retry,
		Shell:               resolveShell(entry.Shell, jobShell),
	}
	if entry.Call != nil {
		cs.Call = &api.ClaimCallStep{Job: entry.Call.Job, Params: entry.Call.WithAsStrings()}
	}
	if entry.Uses != nil {
		// Uses is resolved by the agent; pass job URI and params directly.
		// Reuse ClaimCallStep — agent distinguishes by the git:// URI prefix.
		cs.Call = &api.ClaimCallStep{Job: entry.Uses.Job, Params: entry.Uses.WithAsStrings()}
	}
	if entry.Post != nil {
		// post.Shell is carried through as-is: present only when the dsl
		// post: hook declares its own shell:. Nil (post declares none) means
		// the agent inherits the owning step's effective cs.Shell above —
		// no resolution against jobShell happens here.
		cs.Post = &api.PostStep{Run: entry.Post.Run, Env: entry.Post.Env, Shell: entry.Post.Shell}
	}
	if entry.UploadArtifact != nil {
		cs.UploadArtifact = &api.UploadArtifactStep{Name: entry.UploadArtifact.Name, Path: entry.UploadArtifact.Path}
	}
	if entry.DownloadArtifact != nil {
		cs.DownloadArtifact = &api.DownloadArtifactStep{Name: entry.DownloadArtifact.Name, DestDir: entry.DownloadArtifact.DestDir, RunID: entry.DownloadArtifact.RunID}
	}
	if entry.Foreach != nil {
		cs.Matrix = &api.ClaimMatrixDef{Dimensions: []api.ClaimMatrixDimension{{
			Name:   entry.Foreach.Key,
			Source: api.ClaimForeachSource{Literal: entry.Foreach.Source.Literal, Expr: entry.Foreach.Source.Expr},
		}}}
	}
	if entry.Matrix != nil {
		dims := make([]api.ClaimMatrixDimension, len(entry.Matrix.Dimensions))
		for i, d := range entry.Matrix.Dimensions {
			dims[i] = api.ClaimMatrixDimension{
				Name:   d.Name,
				Source: api.ClaimForeachSource{Literal: d.Source.Literal, Expr: d.Source.Expr},
			}
		}
		cs.Matrix = &api.ClaimMatrixDef{Dimensions: dims, Exclude: entry.Matrix.Exclude}
	}
	if entry.Approval != nil {
		timeout := entry.Approval.TimeoutMinutes
		if timeout == 0 {
			timeout = 60
		}
		cs.Approval = &api.ClaimApproval{Message: entry.Approval.Message, TimeoutMinutes: timeout}
	}
	return cs
}

// resolveShell computes the effective interpreter argv for a step: the
// step's own shell: if declared, else the job-level spec.shell, else nil.
// Nil means "the agent applies the shim default" — the controller never
// resolves in a hardcoded default of its own. A uses: template's own
// declared shell (step-level or template-level spec.shell) has already been
// stamped onto stepShell by expandUsesStep before this ever runs (see
// internal/gittemplate/inline.go), so it naturally takes priority here too:
// stepShell is non-empty and jobShell (the caller's spec.shell) is skipped.
func resolveShell(stepShell, jobShell []string) []string {
	if len(stepShell) > 0 {
		return stepShell
	}
	if len(jobShell) > 0 {
		return jobShell
	}
	return nil
}

// collectSecretNames adds each statically named secret reference in tpl to
// seen and rejects references whose names cannot be known before execution.
func collectSecretNames(tpl string, seen map[string]struct{}) error {
	names, err := dsl.ReferencedSecretNames(tpl)
	if err != nil {
		return err
	}
	for _, name := range names {
		seen[name] = struct{}{}
	}
	return nil
}

// handleAgentStepReport records step execution status reported by an agent.
func (s *Server) handleAgentStepReport(w http.ResponseWriter, r *http.Request) {
	var req api.StepReportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var startedAt, endedAt *time.Time
	if !req.StartedAt.IsZero() {
		t := req.StartedAt
		startedAt = &t
	}
	if !req.EndedAt.IsZero() {
		t := req.EndedAt
		endedAt = &t
	}
	var exit *int
	if req.Status == "Succeeded" || req.Status == "Failed" {
		ec := req.ExitCode
		exit = &ec
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, req.RunID, false)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, req.RunID) {
		return
	}
	// Guard against writing stale step state under an already-terminal run. If the
	// parent run was finalized (e.g. the reaper Failed it) before this late report
	// arrived, upserting would leave a step in a status inconsistent with the run's
	// terminal outcome. Report the no-op distinctly (200-with-body, mirroring
	// handleAgentFinishRun) so the agent's client — which treats >=400 as an error —
	// does not spuriously fail. GetRun's not-found/transient errors are handled
	// separately so a transient DB blip does not masquerade as "already finalized".
	var curRun *api.Run
	if run, err := s.store.GetRun(r.Context(), req.RunID); err == nil {
		curRun = run
		switch run.Status {
		case api.RunSucceeded, api.RunFailed, api.RunCancelled:
			writeJSON(w, http.StatusOK, map[string]any{
				"runId":            req.RunID,
				"stepIndex":        req.StepIndex,
				"alreadyFinalized": true,
			})
			return
		}
	} else if !errors.Is(err, store.ErrRunNotFound) {
		// Transient DB error: fail loudly rather than silently dropping the report.
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// StepName and CallJobName are job-DSL identifiers today, but this
	// endpoint sits behind the same agent authentication as the log/output
	// handlers above -- the same trust boundary, not a weaker one -- so they
	// are sanitized here on that structural basis rather than on the
	// convention that the reference agent happens to echo DSL values
	// verbatim. Variant carries step.MatrixKey, built from matrix dimension
	// values that are only checked for a literal "/" (see EvalMatrix in
	// internal/dsl/matrix.go); unlike StepName, which is constrained to
	// stepNameRe (a Go-identifier pattern that structurally excludes NUL and
	// invalid UTF-8), a matrix dimension sourced from a run param or a prior
	// step's captured output can carry either. Left unsanitized, a NUL here
	// doesn't just fail one write: ReportStep is wrapped in
	// retryUntilSuccess on both the if:-skip and call:-completion paths
	// (internal/agent/orchestrator.go), which treats a permanent 500 the
	// same as a transient one and retries forever -- the same wedge shape
	// this file's log sanitization exists to remove, relocated to step
	// status. See sanitizeAgentText's doc comment for the full reasoning.
	stepName, _ := sanitizeAgentText(req.StepName)
	variant, _ := sanitizeAgentText(req.Variant)
	callJobName, _ := sanitizeAgentText(req.CallJobName)
	firstTerminal, err := s.store.UpsertStepReport(r.Context(), req.RunID, req.StepIndex, req.StageIndex, stepName, variant, req.Status, exit, startedAt, endedAt, req.ChildRunID, callJobName)
	if err != nil {
		if errors.Is(err, store.ErrRunFinalized) {
			// Run was finalized between the pre-check above and the write; the
			// store refused the report atomically. Same response as the pre-check.
			writeJSON(w, http.StatusOK, map[string]any{
				"runId":            req.RunID,
				"stepIndex":        req.StepIndex,
				"alreadyFinalized": true,
			})
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Transition the Run to Running as soon as any step becomes Running.
	// In parallel execution, step 0 is not necessarily the first to become Running.
	if req.Status == "Running" {
		_ = s.store.MarkRunRunning(r.Context(), req.RunID)
	}
	// Job-defined custom metrics: realtime rows on Running, samples on the first
	// terminal report. Never fails the request.
	customReq := req
	customReq.StepName, customReq.Variant = stepName, variant
	s.customStepReported(r.Context(), curRun, customReq, firstTerminal)
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentLogAppend appends a log line sent by an agent.
func (s *Server) handleAgentLogAppend(w http.ResponseWriter, r *http.Request) {
	var req api.LogAppendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Timestamp.IsZero() {
		req.Timestamp = time.Now().UTC()
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, req.RunID, false)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, req.RunID) {
		return
	}
	// Sanitize before the line ever reaches the store: a NUL byte or other
	// invalid UTF-8 in agent-submitted output makes PostgreSQL reject the
	// INSERT outright (SQLSTATE 22021), which for the bulk sibling of this
	// endpoint wedges the agent's log delivery until its retry queue evicts
	// the batch. See sanitizeAgentText's doc comment for the full reasoning.
	line, sanitized := sanitizeAgentText(req.Line)
	if sanitized {
		slog.Warn("sanitized invalid bytes in agent log line", "run", req.RunID)
	}
	seq, err := s.store.AppendLog(r.Context(), req.RunID, req.StepIndex, req.Stream, req.Timestamp, line)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if seq == 0 {
		// Sealed (logs already archived): dropped. 204 keeps unmodified
		// agents from retry-storming — same philosophy as FinishRun's
		// alreadyFinalized response.
		slog.Warn("dropping log line for sealed run", "run", req.RunID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentFinishRun records the final status of a Run.
//
// When the run was already terminal (e.g. the orphaned-run reaper Failed it
// before this late report arrived), the CAS in the store matches no rows. Rather
// than returning a plain 204 — which would falsely tell the agent its report
// won the race — we respond 200 with a body flagging the run as already
// finalized. 200-with-body (not 409) is deliberate: the agent HTTP client treats
// any status >= 400 as an error, and FinishRun ignores the response body, so
// 200 keeps the agent from spuriously erroring while still letting other clients
// observe that the report was a no-op.
func (s *Server) handleAgentFinishRun(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "runId")
	var body struct {
		Status string `json:"status"`
		// ClaimEpoch is sent by a durable run's driver: the finish lands only
		// while the caller still owns the run at that epoch, so a driver that
		// a takeover or a requeue superseded cannot finalize the run.
		ClaimEpoch *int `json:"claimEpoch,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st := api.RunStatus(body.Status)
	switch st {
	case api.RunSucceeded, api.RunFailed, api.RunCancelled:
	default:
		http.Error(w, "invalid status", http.StatusBadRequest)
		return
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, id, false)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, id) {
		return
	}
	var updated bool
	var err error
	if body.ClaimEpoch != nil {
		updated, err = s.store.FinishRunFenced(r.Context(), id, agentID, *body.ClaimEpoch, st)
	} else {
		updated, err = s.store.FinishRun(r.Context(), id, st)
	}
	if errors.Is(err, store.ErrJournalEpoch) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !updated {
		// Late/CAS-miss report: the run was already terminal (cancelled, or
		// reaped). Cancel and the reaper leave the bindings in place, so the
		// claiming agent's finish report is what unbinds the Pods; the guard
		// above already established that the caller is that agent.
		if err := s.store.DeleteRunPodBindings(r.Context(), id); err != nil {
			slog.Warn("finish run: failed to delete pod bindings", "runId", id, "error", err)
		}
		// Report the no-op distinctly instead of a false-success 204.
		writeJSON(w, http.StatusOK, map[string]any{
			"runId":            id,
			"status":           string(st),
			"alreadyFinalized": true,
		})
		return
	}
	// A parent run that Failed/Cancelled should not leave its call: children
	// (possibly still Queued) running or waiting.
	if st == api.RunFailed || st == api.RunCancelled {
		cancelDescendantRuns(r.Context(), s.store, id)
	}
	// Unbind the run's Pods so a pooled Pod's sidecar can no longer presign
	// for it. Best-effort: the heartbeat ownership check stops a finished
	// run from being re-bound.
	if err := s.store.DeleteRunPodBindings(r.Context(), id); err != nil {
		slog.Warn("finish run: failed to delete pod bindings", "runId", id, "error", err)
	}
	// Abort multipart uploads the run left in progress (in the background;
	// the periodic sweep catches anything missed).
	if s.presigner != nil {
		if job, found, err := s.store.RunJobName(r.Context(), id); err == nil && found {
			s.abortRunUploads(r.Context(), id, job)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentSetStepOutputs records step outputs reported by an agent.
func (s *Server) handleAgentSetStepOutputs(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "runId")
	stepIndexStr := chi.URLParam(r, "stepIndex")
	var stepIndex int
	if _, err := fmt.Sscanf(stepIndexStr, "%d", &stepIndex); err != nil {
		http.Error(w, "invalid stepIndex", http.StatusBadRequest)
		return
	}
	variant := r.URL.Query().Get("variant")
	var req api.SetOutputsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, runID, true)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, runID) {
		return
	}
	for k, v := range req.Outputs {
		// An output value can carry arbitrary captured command output, so it
		// is exposed to the same NUL/invalid-UTF8 rejection as a log line
		// (see sanitizeAgentText). The key comes from the job's own
		// outputs: declaration, not raw output, so it is left untouched.
		v, _ := sanitizeAgentText(v)
		if err := s.store.SetStepOutput(r.Context(), runID, stepIndex, variant, k, v); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentSetRunOutputs records Run outputs reported by an agent.
func (s *Server) handleAgentSetRunOutputs(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "runId")
	var req api.SetOutputsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, runID, true)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, runID) {
		return
	}
	for k, v := range req.Outputs {
		// Same reasoning as handleAgentSetStepOutputs: sanitize the
		// agent-supplied value, not the job-declared key.
		v, _ := sanitizeAgentText(v)
		if err := s.store.SetRunOutput(r.Context(), runID, k, v); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentLogBulk appends multiple log lines sent by an agent in a single request.
//
// Guarding runs first, in its own pass over the distinct RunIDs, so a mixed-
// ownership batch (e.g. one owned run's lines followed by another agent's
// run) is rejected before any line from the batch is appended — otherwise a
// batch straddling an owned and a not-owned run would partially land before
// the rejection is discovered mid-loop.
func (s *Server) handleAgentLogBulk(w http.ResponseWriter, r *http.Request) {
	var lines []api.LogAppendRequest
	if err := json.NewDecoder(r.Body).Decode(&lines); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agentID := chi.URLParam(r, "agentId")
	guarded := map[string]bool{}
	for _, req := range lines {
		if guarded[req.RunID] {
			continue
		}
		v, gerr := s.agentRunGuard(r.Context(), agentID, req.RunID, false)
		if gerr != nil {
			http.Error(w, gerr.Error(), http.StatusInternalServerError)
			return
		}
		if respondRunWriteVerdict(w, v, req.RunID) {
			return
		}
		guarded[req.RunID] = true
	}
	batch := make([]store.LogAppend, len(lines))
	sanitizedCount := 0
	for i, req := range lines {
		if req.Timestamp.IsZero() {
			req.Timestamp = time.Now().UTC()
		}
		// Sanitize each line before it reaches the per-run INSERT in
		// AppendLogs: because that INSERT is one statement per run, a single
		// NUL byte or invalid UTF-8 sequence anywhere in the batch would fail
		// the WHOLE run's share of it (not just the offending line), and the
		// agent's retry queue would then wedge on the same batch forever. A
		// per-line fallback here would reintroduce the N-round-trips cost the
		// bulk endpoint exists to remove, so fix the bytes up front instead.
		// See sanitizeAgentText's doc comment for the full reasoning.
		line, changed := sanitizeAgentText(req.Line)
		if changed {
			sanitizedCount++
		}
		batch[i] = store.LogAppend{
			RunID:     req.RunID,
			StepIndex: req.StepIndex,
			Stream:    req.Stream,
			Timestamp: req.Timestamp,
			Line:      line,
			StreamKey: req.StreamKey,
			EndOffset: req.EndOffset,
		}
	}
	if sanitizedCount > 0 {
		slog.Warn("sanitized invalid bytes in agent log lines", "agent", agentID, "count", sanitizedCount)
	}
	seqs, err := s.store.AppendLogs(r.Context(), batch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// A zero seq means the line was dropped because its run is sealed. Count
	// them and warn once, as the per-line loop this replaced did. A
	// LogSeqDuplicate seq is a resend below the accepted offset: it is neither
	// ingested nor a sealed drop, so it is counted separately.
	dropped, duplicates := 0, 0
	var droppedRun string
	for i, seq := range seqs {
		switch seq {
		case 0:
			dropped++
			droppedRun = batch[i].RunID
		case store.LogSeqDuplicate:
			duplicates++
		}
	}
	if duplicates > 0 {
		slog.Debug("dropping duplicate log lines below accepted offset", "agent", agentID, "duplicates", duplicates)
	}
	if dropped > 0 {
		slog.Warn("dropping log lines for sealed run", "run", droppedRun, "dropped", dropped)
	}
	// Log ingestion is the highest-frequency write path in the system and had
	// no volume signal at all, so there was no way to size the DB against it,
	// see the effect of batching, or notice a run whose lines are all being
	// dropped. Bytes are counted for every line received, accepted or not: a
	// sealed run still costs the ingress it is spending.
	if s.metrics != nil {
		bytes := 0
		for i := range batch {
			bytes += len(batch[i].Line)
		}
		s.metrics.LogsIngested(len(seqs)-dropped-duplicates, dropped, bytes)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentSidecarStatus records a user sidecar container's phase/exit-code
// report sent by an agent (host or k8s pump), for UI display.
//
// Ownership-only guard (rejectTerminal=false), unlike the other F2 endpoints:
// both agents stop their sidecar pumps via a deferred CloseScopes that runs
// AFTER FinishRun, so the final reportStatus(..., "exited", exitCode) call is
// *expected* to arrive once the run is already terminal. Rejecting it (as
// rejectTerminal=true would) permanently strands the sidecar's displayed
// status at its last pre-exit phase (e.g. "running") for every completed
// run. UpsertSidecarStatus is a display-only upsert keyed by (run, index),
// so a late/duplicate write here is harmless — it can only bring the shown
// status closer to the truth, never corrupt run state.
func (s *Server) handleAgentSidecarStatus(w http.ResponseWriter, r *http.Request) {
	var req api.SidecarStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agentID := chi.URLParam(r, "agentId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, req.RunID, false)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, req.RunID) {
		return
	}
	if err := s.store.UpsertSidecarStatus(r.Context(), req.RunID, req.Index, req.Name, req.Phase, req.ExitCode); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAgentCreateChildRun lets an agent executing a call: step create the
// child run. Authorized purely by parent-run ownership: the agent may spawn a
// child only for a run it currently holds (claimed_by == agentID, non-terminal).
// This is the agent-authenticated counterpart to the human-only
// POST /api/v1/runs — an enrolled uca_ credential is never accepted there.
func (s *Server) handleAgentCreateChildRun(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	parentRunID := chi.URLParam(r, "runId")
	v, gerr := s.agentRunGuard(r.Context(), agentID, parentRunID, true)
	if gerr != nil {
		http.Error(w, gerr.Error(), http.StatusInternalServerError)
		return
	}
	if respondRunWriteVerdict(w, v, parentRunID) {
		return
	}
	var req api.CreateChildRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.JobName == "" {
		http.Error(w, "jobName is required", http.StatusBadRequest)
		return
	}
	run, status, msg := s.createRunFromJobOrigin(r.Context(), req.JobName, req.Params, "agent:"+agentID, api.TriggerCall,
		store.CallIdempotency{ParentRunID: parentRunID, Key: req.IdempotencyKey})
	if status != 0 {
		http.Error(w, msg, status)
		return
	}
	// Record the parent link before replying: the child is already claimable,
	// and an agent that claims it must find its parent (UNIFIED_RUN_PARENT_*).
	// The agent's later Running step report re-sends the same link (the upsert
	// is idempotent). Old agents omit the step identity and keep the old path.
	if req.StepName != "" {
		stepName, _ := sanitizeAgentText(req.StepName)
		variant, _ := sanitizeAgentText(req.Variant)
		callJobName, _ := sanitizeAgentText(req.JobName)
		if _, err := s.store.UpsertStepReport(r.Context(), parentRunID, req.StepIndex, req.StageIndex, stepName, variant, "Running", nil, nil, nil, run.ID, callJobName); err != nil && !errors.Is(err, store.ErrRunFinalized) {
			// The child exists already; do not fail the request. The agent's
			// step report retries the link.
			slog.Warn("create child run: record parent link", "parentRunId", parentRunID, "childRunId", run.ID, "error", err)
		}
	}
	writeJSON(w, http.StatusOK, run)
}

// handleAgentReconcileRuns fails Running runs still claimed by the calling
// agent. An agent calls this BEFORE it starts claiming (startup reconcile: a
// restarted process no longer executes runs its previous incarnation claimed
// — the stuck-run reaper cannot catch this case because the same agent ID
// immediately resumes heartbeating) and best-effort on force shutdown.
// Semantics match the stuck-run reaper via orphanRun: Failed (never
// re-queued; a durable run instead awaits takeover), locks released,
// call: descendants cascade-cancelled.
func (s *Server) handleAgentReconcileRuns(w http.ResponseWriter, r *http.Request) {
	agentID := chi.URLParam(r, "agentId")
	ids, err := s.store.ListRunningRunIDsByAgent(r.Context(), agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	failed := 0
	for _, id := range ids {
		awaiting, err := orphanRun(r.Context(), s.store, id)
		if err != nil {
			slog.Error("agent reconcile: mark failed", "runId", id, "agentId", agentID, "error", err)
			continue
		}
		if awaiting {
			slog.Warn("agent reconcile: durable run awaits takeover (agent process replaced)", "runId", id, "agentId", agentID)
			continue
		}
		slog.Warn("agent reconcile: failed orphaned run (agent process replaced)", "runId", id, "agentId", agentID)
		failed++
	}
	writeJSON(w, http.StatusOK, map[string]int{"failedRuns": failed})
}
