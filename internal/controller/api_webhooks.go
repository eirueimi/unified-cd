package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/eirueimi/unified-cd/internal/secrets"
	"github.com/eirueimi/unified-cd/internal/store"
	"github.com/go-chi/chi/v5"
)

// defaultWebhookMaxBodyBytes is the fallback webhook body-size limit applied
// when Config.WebhookMaxBodyBytes is unset (0) or invalid (negative).
const defaultWebhookMaxBodyBytes int64 = 1 << 20

// handleApplyWebhook accepts a WebhookReceiver YAML and creates or updates it.
func (s *Server) handleApplyWebhook(w http.ResponseWriter, r *http.Request) {
	var req api.ApplyWebhookRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reqYAML, ok := requireSingleDocument(w, req.YAML)
	if !ok {
		return
	}
	wr, err := dsl.ParseWebhookReceiver(strings.NewReader(reqYAML))
	if err != nil {
		http.Error(w, "invalid yaml: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.guardManagedResource(r.Context(), "WebhookReceiver", wr.Metadata.Name); err != nil {
		writeGuardError(w, err)
		return
	}
	specJSON, err := json.Marshal(wr.Spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	stored, err := s.store.UpsertWebhookReceiver(r.Context(), wr.Metadata.Name, specJSON)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, api.WebhookReceiverMeta{
		ID: stored.ID, Name: stored.Name, UpdatedAt: stored.UpdatedAt, Spec: stored.Spec,
	})
}

// handleListWebhooks returns the list of registered WebhookReceivers.
func (s *Server) handleListWebhooks(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListWebhookReceivers(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	result := make([]api.WebhookReceiverMeta, 0, len(list))
	for _, wr := range list {
		result = append(result, api.WebhookReceiverMeta{ID: wr.ID, Name: wr.Name, UpdatedAt: wr.UpdatedAt, Spec: wr.Spec})
	}
	writeJSON(w, http.StatusOK, result)
}

// handleDeleteWebhook deletes the WebhookReceiver with the given name.
func (s *Server) handleDeleteWebhook(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if err := s.guardManagedResource(r.Context(), "WebhookReceiver", name); err != nil {
		writeGuardError(w, err)
		return
	}
	if err := s.store.DeleteWebhookReceiver(r.Context(), name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// countWebhookEvent records a webhook ingress outcome when metrics are enabled.
func (s *Server) countWebhookEvent(name, outcome string) {
	if s.metrics != nil {
		s.metrics.WebhookEvent(name, outcome)
	}
}

// Failed-verification budget of one client address on one receiver: one
// token refills every 6s (10 per minute) up to a burst of 20. The client
// address is r.RemoteAddr, which trustedProxyRealIP already replaced with the
// forwarded address when the peer is a configured trusted proxy.
const (
	webhookFailEvery = 6 * time.Second
	webhookFailBurst = 20
)

// webhookVerifyFailedBody is the fixed 401 body of a failed signature or token
// check; the reason is logged, not returned.
const webhookVerifyFailedBody = "signature verification failed"

func newWebhookFailLimiter() *enrollmentLimiter {
	return newRateLimiter(nil, webhookFailEvery, webhookFailBurst)
}

func webhookFailKey(receiver string, r *http.Request) string {
	return "webhook:" + receiver + ":" + normalizedRemoteIP(r.RemoteAddr)
}

// handleWebhookIngress receives a webhook payload, performs signature verification, filter evaluation, and parameter mapping, then creates a Run.
func (s *Server) handleWebhookIngress(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")

	wr, err := s.store.GetWebhookReceiver(r.Context(), name)
	if err != nil {
		s.countWebhookEvent("unknown", "rejected")
		http.Error(w, "webhook receiver not found", http.StatusNotFound)
		return
	}

	var spec dsl.WebhookReceiverSpec
	if err := json.Unmarshal(wr.Spec, &spec); err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "invalid receiver spec", http.StatusInternalServerError)
		return
	}

	// Read the body, rejecting (not truncating) anything over the configured
	// limit. The body is used for auth verification below (HMAC/token), so a
	// silently truncated body — io.LimitReader's behavior — would either fail
	// verification confusingly or drop DSL-mapped payload fields past the cut
	// point instead of failing loudly.
	maxBodyBytes := s.cfg.WebhookMaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = defaultWebhookMaxBodyBytes
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.countWebhookEvent(name, "rejected")
			http.Error(w, fmt.Sprintf("request body exceeds the %d byte limit", maxBodyBytes), http.StatusRequestEntityTooLarge)
			return
		}
		s.countWebhookEvent(name, "error")
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Verify authentication when configured. Only an explicit "none" skips
	// verification; an empty type (only possible from a legacy stored row —
	// parse-time now rejects an omitted auth block) fails closed and runs
	// verification, which will fail for a type the switch below doesn't know.
	//
	// "none" itself is not a free pass: parse-time (dsl.Validate) requires
	// allowUnauthenticated: true alongside it, but the store read path here
	// never re-parses, so a row written before that rule existed — or written
	// directly through the store, bypassing Validate() — would otherwise carry
	// type: none with the flag unset (its Go zero value is false) and sail
	// through unauthenticated forever. Enforce the same rule live so the
	// ingress handler cannot be reached by a legacy or hand-crafted row without
	// the explicit opt-in.
	if spec.Auth.Type == "none" && !spec.Auth.AllowUnauthenticated {
		s.countWebhookEvent(name, "rejected")
		slog.Warn("webhook ingress: rejecting unauthenticated receiver — auth.type \"none\" requires allowUnauthenticated: true; declare allowUnauthenticated: true to accept unauthenticated requests, or adopt a real auth type (hmac-sha256, github, token)",
			"receiver", name)
		http.Error(w, webhookVerifyFailedBody, http.StatusUnauthorized)
		return
	}
	if spec.Auth.Type != "none" {
		var verr error
		switch spec.Auth.Type {
		case "token":
			verr = s.verifyWebhookToken(r, spec.Auth)
		default: // "github", "hmac-sha256"
			verr = s.verifyWebhookSignature(r, body, spec.Auth)
		}
		if verr != nil {
			s.countWebhookEvent(name, "rejected")
			// One line per receiver and reason per webhookLogInterval, with the
			// number of failures dropped in between, so a flood of failed
			// deliveries cannot flood the log. The metric above still counts
			// every one.
			if ok, suppressed := s.webhookFailLog.allow(name, verr.Error(), s.now()); ok {
				attrs := []any{"receiver", name, "remoteAddr", r.RemoteAddr, "reason", verr.Error()}
				if suppressed > 0 {
					attrs = append(attrs, "suppressed", suppressed)
				}
				slog.Warn("webhook ingress: verification failed", attrs...)
			}
			// The delivery is verified first: a correct signature or token is
			// always accepted. Only the answer to a failure changes once this
			// address has failed too often on this receiver: 429 instead of 401.
			if s.webhookFailLimiter != nil && !s.webhookFailLimiter.allowKey(webhookFailKey(name, r)) {
				w.Header().Set("Retry-After", "6")
				http.Error(w, "too many failed attempts", http.StatusTooManyRequests)
				return
			}
			http.Error(w, webhookVerifyFailedBody, http.StatusUnauthorized)
			return
		}
	}

	// Parse the JSON payload.
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}

	tplData := dsl.WebhookTemplateData{Payload: payload}

	// Evaluate filters (any result other than "true" is treated as filtered out).
	for i, filter := range spec.Filters {
		result, err := dsl.ExpandWebhookTemplate(filter, tplData)
		if err != nil {
			s.countWebhookEvent(name, "error")
			http.Error(w, fmt.Sprintf("filter[%d] error: %s", i, err), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(result) != "true" {
			// Filtered out — return 204, not an error.
			s.countWebhookEvent(name, "filtered")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	// AppSource trigger: force a GitOps re-sync instead of creating a Run.
	// paramsMapping does not apply here (there are no job inputs to fill).
	if spec.Trigger.AppSource != "" {
		if _, err := s.store.GetAppSource(r.Context(), spec.Trigger.AppSource); err != nil {
			s.countWebhookEvent(name, "error")
			http.Error(w, "appSource not found: "+spec.Trigger.AppSource, http.StatusBadRequest)
			return
		}
		if err := s.store.ResetAppSourceCommit(r.Context(), spec.Trigger.AppSource); err != nil {
			s.countWebhookEvent(name, "error")
			http.Error(w, "trigger appSource sync: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.countWebhookEvent(name, "accepted")
		writeJSON(w, http.StatusAccepted, map[string]string{
			"appSource": spec.Trigger.AppSource,
			"status":    "sync scheduled",
		})
		return
	}

	// Map parameters from the payload.
	params := map[string]string{}
	for k, tpl := range spec.ParamsMapping {
		val, err := dsl.ExpandWebhookTemplate(tpl, tplData)
		if err != nil {
			s.countWebhookEvent(name, "error")
			http.Error(w, fmt.Sprintf("paramsMapping[%s] error: %s", k, err), http.StatusBadRequest)
			return
		}
		params[k] = val
	}

	// Fetch the Job.
	job, err := s.store.GetJob(r.Context(), spec.Trigger.Job)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "job not found: "+spec.Trigger.Job, http.StatusBadRequest)
		return
	}

	// Extract the agentSelector from the job spec.
	var jobSpec dsl.Spec
	if err := json.Unmarshal(job.Spec, &jobSpec); err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "invalid stored job spec: "+err.Error(), http.StatusInternalServerError)
		return
	}
	agentSelector := jobSpec.AgentSelector
	// A valid signature proves the request's origin, not that its content is
	// benign: an outside contributor who can open a PR or push a branch
	// controls payload fields like .Payload.pull_request.head.ref. Reject any
	// payload-derived paramsMapping entry the target job hasn't opted into
	// validating, before those values ever reach resolveParams or a step's
	// shell text. See validateWebhookPayloadMappedParams for why this lives
	// here rather than at receiver-parse time.
	if err := validateWebhookPayloadMappedParams(name, spec.ParamsMapping, jobSpec.Params.Inputs, spec.Trigger.Job); err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	params, err = resolveParams(jobSpec.Params.Inputs, params)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agentSelector, err = dsl.ExpandAgentSelector(agentSelector, params)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "agentSelector: "+err.Error(), http.StatusBadRequest)
		return
	}
	displayName, err := expandRunDisplayName(jobSpec.DisplayName, params)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "displayName: "+err.Error(), http.StatusBadRequest)
		return
	}
	runSpec, err := prepareRunSpec(job.Spec, params)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Snapshot the named PodTemplate into the run spec, mirroring
	// createRunFromJob, so capability inference sees the merged pod.
	runSpec, err = s.resolveRunPodTemplate(r.Context(), runSpec, &jobSpec)
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, err.Error(), podTemplateErrStatus(err))
		return
	}
	// Infer the capability a run of this spec needs from an agent (native /
	// container / pod / podtemplate), mirroring createRunFromJob: a merged
	// pod with a Kubernetes-only field yields "pod", which restricts the run
	// to a pod-capable agent.
	requiredCaps := dsl.RequiredCaps(jobSpec)

	// Create the Run.
	run, err := s.store.CreateRun(r.Context(), job.Name, params, runSpec, agentSelector, requiredCaps, "webhook:"+name, displayName, store.RunOrigin{Trigger: api.TriggerWebhook, JobLabels: job.Labels, JobAnnotations: job.Annotations})
	if err != nil {
		s.countWebhookEvent(name, "error")
		http.Error(w, "create run: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.countWebhookEvent(name, "accepted")
	writeJSON(w, http.StatusOK, run)
}

// verifyWebhookSignature verifies an HMAC-SHA256 signature.
// Supports the X-Signature header (generic) or the X-Hub-Signature-256 header (GitHub-compatible).
func (s *Server) verifyWebhookSignature(r *http.Request, body []byte, auth dsl.WebhookAuth) error {
	if s.km == nil {
		return fmt.Errorf("key manager not configured — cannot verify signature")
	}
	stored, err := s.store.GetSecret(r.Context(), auth.SecretRef)
	if err != nil {
		return fmt.Errorf("secret %q not found — create it with `unified-cli secret set %s <value>` using the same value configured on the sender", auth.SecretRef, auth.SecretRef)
	}
	secretBytes, err := secrets.Decrypt(r.Context(), s.km, stored.EncryptedDEK, stored.Ciphertext,
		secrets.SecretBinding(stored.Name))
	if err != nil {
		logSecretDecryptFailure("webhook-hmac", auth.SecretRef, err)
		return fmt.Errorf("decrypt secret %q: %w", auth.SecretRef, err)
	}
	if len(secretBytes) == 0 {
		return fmt.Errorf("secret %q is empty — set a non-empty value that matches the sender (an empty value can happen when piping with a trailing newline; prefer `unified-cli secret set %s '<value>'`)", auth.SecretRef, auth.SecretRef)
	}

	// Locate the signature header: X-Hub-Signature-256 for GitHub, or
	// X-Signature (falling back to X-Hub-Signature-256) for generic HMAC.
	var sigHeader, gotSig string
	switch auth.Type {
	case "github":
		sigHeader = "X-Hub-Signature-256"
		gotSig = r.Header.Get(sigHeader)
	default:
		sigHeader = "X-Signature"
		gotSig = r.Header.Get(sigHeader)
		if gotSig == "" {
			sigHeader = "X-Hub-Signature-256"
			gotSig = r.Header.Get(sigHeader)
		}
	}
	if gotSig == "" {
		if auth.Type == "github" {
			return fmt.Errorf("missing %s header — GitHub sends it only when the webhook has a Secret set; configure the same secret as %q on the GitHub webhook", sigHeader, auth.SecretRef)
		}
		return fmt.Errorf("missing signature header — expected X-Signature or X-Hub-Signature-256 carrying an HMAC-SHA256 of the request body")
	}

	mac := hmac.New(sha256.New, secretBytes)
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(gotSig), []byte(expected)) {
		return fmt.Errorf("%s does not match — the %q secret differs from the value configured on the sender, or the request body was modified in transit (for GitHub, set the webhook Content type to application/json)", sigHeader, auth.SecretRef)
	}
	return nil
}

// verifyWebhookToken verifies a plaintext shared-secret token sent in a header
// (GitLab-style X-Gitlab-Token). No HMAC: constant-time compare of the header
// value against the stored secret referenced by auth.SecretRef. The header name
// is configurable via auth.Header (default "X-Gitlab-Token").
func (s *Server) verifyWebhookToken(r *http.Request, auth dsl.WebhookAuth) error {
	if s.km == nil {
		return fmt.Errorf("key manager not configured — cannot verify token")
	}
	stored, err := s.store.GetSecret(r.Context(), auth.SecretRef)
	if err != nil {
		return fmt.Errorf("secret %q not found — create it with `unified-cli secret set %s <value>` using the same value configured on the sender", auth.SecretRef, auth.SecretRef)
	}
	secretBytes, err := secrets.Decrypt(r.Context(), s.km, stored.EncryptedDEK, stored.Ciphertext,
		secrets.SecretBinding(stored.Name))
	if err != nil {
		logSecretDecryptFailure("webhook-token", auth.SecretRef, err)
		return fmt.Errorf("decrypt secret %q: %w", auth.SecretRef, err)
	}
	header := auth.Header
	if header == "" {
		header = "X-Gitlab-Token"
	}
	got := r.Header.Get(header)
	if got == "" {
		return fmt.Errorf("missing %s header — the sender must send the shared token in this header", header)
	}
	if !hmac.Equal([]byte(got), secretBytes) {
		return fmt.Errorf("token in %s does not match secret %q — check that the sender's token equals the stored value (watch for a trailing newline)", header, auth.SecretRef)
	}
	return nil
}
