package api

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/dsl"
)

type ApplyJobRequest struct {
	YAML string `json:"yaml"`
}

// InputDef represents an input parameter definition for a job.
type InputDef struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // "string" | "bool" | "int"
	Required    bool     `json:"required,omitempty"`
	Default     any      `json:"default,omitempty"`
	Description string   `json:"description,omitempty"`
	Choices     []string `json:"choices,omitempty"`
}

type Job struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Path        string     `json:"path"`
	Leaf        string     `json:"leaf"`
	APIVersion  string     `json:"apiVersion"`
	Spec        []byte     `json:"spec"`
	Inputs      []InputDef `json:"inputs,omitempty"`
	Description string     `json:"description,omitempty"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	// Labels and Annotations are the job's metadata.labels and
	// metadata.annotations as last applied.
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	// LastRun is the job's most recently created run. It is set only by the
	// job list and omitted for jobs that have never run.
	LastRun *JobLastRun `json:"lastRun,omitempty"`
}

// JobLastRun summarizes the most recently created run of a job.
// StartedAt is the time the run was claimed by an agent; FinishedAt is the
// time of its last update and is set only once the run is terminal.
type JobLastRun struct {
	ID         string     `json:"id"`
	Status     RunStatus  `json:"status"`
	CreatedAt  time.Time  `json:"createdAt"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// Run trigger kinds recorded in Run.Trigger.
const (
	TriggerAPI      = "api"
	TriggerWebhook  = "webhook"
	TriggerSchedule = "schedule"
	TriggerCall     = "call"
	TriggerReplay   = "replay"
)

type RunStatus string

const (
	RunPending   RunStatus = "Pending"
	RunQueued    RunStatus = "Queued"
	RunRunning   RunStatus = "Running"
	RunSucceeded RunStatus = "Succeeded"
	RunFailed    RunStatus = "Failed"
	RunCancelled RunStatus = "Cancelled"
)

type TriggerRunRequest struct {
	JobName string            `json:"jobName"`
	Params  map[string]string `json:"params,omitempty"`
}

// CreateChildRunRequest is the agent-authenticated child-run request for a
// call: step. It carries the parent step identity so the controller records
// the parent link (step_reports.child_run_id) in the same request that creates
// the child; otherwise the child could be claimed before the separate step
// report lands and would miss UNIFIED_RUN_PARENT_*. The step fields are
// optional: an old agent omits them and the link is then written only by its
// later step report. StepName "" means the step identity is absent.
type CreateChildRunRequest struct {
	TriggerRunRequest
	StageIndex int    `json:"stageIndex,omitempty"`
	StepIndex  int    `json:"stepIndex,omitempty"`
	Variant    string `json:"variant,omitempty"`
	StepName   string `json:"stepName,omitempty"`
	// IdempotencyKey makes the create idempotent per (parent run, key): a
	// retried call after an agent takeover gets the existing child back
	// instead of a second one. Empty disables the check.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

type Run struct {
	ID          string            `json:"id"`
	JobName     string            `json:"jobName"`
	Status      RunStatus         `json:"status"`
	Params      map[string]string `json:"params"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	TriggeredBy string            `json:"triggeredBy"`
	ClaimedBy   string            `json:"claimedBy,omitempty"` // Claiming agent's ID; empty until claimed.
	// DisplayName is the run's interpolated, sanitized, length-capped
	// display name (see internal/controller/run_display_name.go). Empty
	// for every run whose job has no spec.displayName -- which is every
	// run created before this field existed -- so the WebUI falls back to
	// showing the truncated run ID in that case, unchanged from today.
	DisplayName string    `json:"displayName,omitempty"`
	CalledBy    *CalledBy `json:"calledBy,omitempty"`
	// Trigger is how the run was started (one of the Trigger* constants).
	Trigger string `json:"trigger,omitempty"`
	// ScheduledAt is the schedule fire time; set only for schedule-triggered runs.
	ScheduledAt *time.Time `json:"scheduledAt,omitempty"`
	// JobLabels and JobAnnotations snapshot the job's metadata at run creation.
	JobLabels      map[string]string `json:"jobLabels,omitempty"`
	JobAnnotations map[string]string `json:"jobAnnotations,omitempty"`
	// Durable marks a run journaled for takeover by another agent of the same
	// group; ClaimEpoch grows with every claim, takeover and requeue; TakeoverAfter is set while the run
	// awaits a takeover.
	Durable       bool       `json:"durable,omitempty"`
	ClaimEpoch    int        `json:"claimEpoch,omitempty"`
	TakeoverAfter *time.Time `json:"takeoverAfter,omitempty"`
}

// ClaimRunMeta is the run-level metadata an agent receives with a claim.
type ClaimRunMeta struct {
	CreatedAt      time.Time         `json:"createdAt"`
	TriggeredBy    string            `json:"triggeredBy"`
	Trigger        string            `json:"trigger"`
	ScheduledAt    *time.Time        `json:"scheduledAt,omitempty"`
	ReplayOf       string            `json:"replayOf,omitempty"`
	Parent         *CalledBy         `json:"parent,omitempty"`
	DisplayName    string            `json:"displayName,omitempty"`
	URL            string            `json:"url,omitempty"`
	JobLabels      map[string]string `json:"jobLabels,omitempty"`
	JobAnnotations map[string]string `json:"jobAnnotations,omitempty"`
}

// CalledBy identifies the call step (and its run) that launched this run.
type CalledBy struct {
	ParentRunID   string `json:"parentRunId"`
	ParentJobName string `json:"parentJobName"`
	StepName      string `json:"stepName"`
}

// HeartbeatRequest is the (optional) body of an agent heartbeat. A live agent
// (one built after active-run tracking was added) always sends this body,
// even when ActiveRunIDs is empty. The field intentionally has NO omitempty:
// with omitempty an empty set marshals to `{}` and decodes back to a nil
// slice, indistinguishable at the struct level from a legacy (bodyless)
// agent. Without it, `[]string{}` round-trips as `{"activeRunIds":[]}` and
// decodes to a non-nil empty slice, so the controller can tell "live agent,
// zero active runs" (a reconcile candidate) apart from "legacy agent, no
// body at all" (skip: unknown) via a decode-non-nil check, not just raw
// ContentLength.
type HeartbeatRequest struct {
	ActiveRunIDs []string `json:"activeRunIds"`

	// PodBindings maps a runID (one of the IDs in ActiveRunIDs) to the
	// Kubernetes Pod actually executing it. Only a Kubernetes agent ever
	// populates this — a host agent has no Kubernetes Pod backing a run at
	// all, so it always leaves this nil/omitted, and the controller must
	// treat that absence as "unknown", never as "not this Pod" (see
	// internal/controller/object_requester.go, which answers 409 binding-pending).
	//
	// This is deliberately piggybacked on the heartbeat the k8s agent
	// already sends every DefaultHeartbeatInterval, rather than a new
	// endpoint: the controller needs to learn "which Pod runs which run" to
	// check a sidecar's verified Pod identity against the run in a presign
	// request (see PodBinding's doc comment). The consequence is a bounded
	// startup window (up to one heartbeat interval after Pod creation) during
	// which the controller does not yet know a run's binding; the presign
	// endpoint answers 409 binding-pending and the sidecar retries.
	PodBindings map[string]PodBinding `json:"podBindings,omitempty"`

	// PodBindingSets maps a runID to EVERY Pod bound to it: its claim Pod plus
	// each isolated scope Pod the agent created for it (each runs its own
	// artifact sidecar). A run listed here has its stored bindings replaced by
	// exactly this set. PodBindings carries the same runs' first Pod for a
	// controller that predates this field; a controller that knows both uses
	// PodBindingSets for a run present in both.
	PodBindingSets map[string][]PodBinding `json:"podBindingSets,omitempty"`

	// Storage is the agent's latest disk-headroom reading, replaced wholesale
	// on every beat. nil means the agent reported none (a legacy agent, or one
	// whose measurement gave up): the controller then drops whatever it held,
	// so a silent agent loses its series instead of keeping a stale one alive.
	Storage *AgentStorage `json:"storage,omitempty"`

	// VolumeStatus is the agent's state of each controller-declared volume it
	// was asked to provision. It is replaced wholesale on every beat; nil
	// clears what the controller holds.
	VolumeStatus []AgentVolumeStatus `json:"volumeStatus,omitempty"`
}

// DesiredVolume is one controller-declared volume an agent should provision.
// ReclaimPolicy is always filled by the controller ("Retain" or "Delete").
type DesiredVolume struct {
	Name             string `json:"name"`
	Mode             string `json:"mode"`
	Size             string `json:"size"`
	StorageClassName string `json:"storageClassName,omitempty"`
	ReclaimPolicy    string `json:"reclaimPolicy"`
}

// HeartbeatResponse is the body of a heartbeat answer. Volumes is the
// authoritative set of AgentVolumes the agent should offer (empty, never
// null, when there are none), sorted by name. Revision is the hex SHA-256 of
// the canonical JSON of Volumes, so an agent can tell whether the set changed.
type HeartbeatResponse struct {
	Volumes  []DesiredVolume `json:"volumes"`
	Revision string          `json:"revision"`
}

// PodBinding names the Kubernetes Pod a heartbeating Kubernetes agent
// reports is executing one of its active runs (see
// HeartbeatRequest.PodBindings).
//
// PodUID, not PodName, is what internal/controller/object_requester.go
// compares against a token-verified caller: a Pod name can be reused (a new
// Pod created under the same generated/templated name once the old one is
// deleted), whereas a Pod UID is assigned once by the Kubernetes API server
// and never reused — the same reasoning kubernetes_token.go already applies
// when it binds a projected token to a Pod's UID rather than its name.
// PodName travels alongside it purely so a rejection's audit log/error can
// name the Pod for an operator; it is never itself compared for
// authorization.
type PodBinding struct {
	PodName string `json:"podName"`
	PodUID  string `json:"podUid"`
}

type AgentRegisterRequest struct {
	AgentID      string            `json:"agentId"`
	Hostname     string            `json:"hostname"`
	OS           string            `json:"os"`
	Labels       []string          `json:"labels,omitempty"`
	Version      string            `json:"version,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	// Volumes lists the named volumes the agent declares in its own config.
	Volumes []string `json:"volumes,omitempty"`
	// VolumesKnown says Volumes is authoritative even when empty (the agent has
	// received its controller-declared set). When false, an empty Volumes keeps
	// the stored list.
	VolumesKnown bool `json:"volumesKnown,omitempty"`
	// AgentName is the stable name of a Kubernetes agent Deployment. Together
	// with the agent ID it forms the takeover group durable runs are handed
	// over within. Empty means the agent is not eligible for takeover.
	AgentName string `json:"agentName,omitempty"`
}

// ClaimRequest is the optional JSON body of a normal (non-detached) claim.
// An agent that predates it sends no body, which means the same as the zero
// value.
type ClaimRequest struct {
	// BusyVolumes lists what the agent is holding right now: the exclusive
	// volumes held by its running claims, and the absolute native mount paths
	// they occupy. The controller does not hand the agent a run that needs a
	// volume named here. It is an optimisation that stops an agent claiming a
	// run it would then wait on while holding a concurrency slot; the agent's
	// own reservation is what actually enforces exclusion. A host agent also
	// lists here every volume that is unavailable because its free space is
	// below the agent's minFreeDisk threshold, so the controller does not hand
	// it a run that needs that volume. Absolute paths match
	// no volume name and are ignored by the controller.
	BusyVolumes []string `json:"busyVolumes,omitempty"`
	// Volumes is every volume the agent declares, as it advertised at
	// registration. A claim can recreate an agent row the database lost; this
	// lets the recreated row route volume jobs again. Empty (or absent) means
	// "not supplied" and never clears the recorded volumes.
	Volumes []string `json:"volumes,omitempty"`
	// VolumesKnown says Volumes is authoritative even when empty: the agent has
	// received its controller-declared set, so an empty list means "none".
	// False (an older agent, or a restart while the controller was down) keeps
	// the stored list when Volumes is empty, for display only: such a claim is
	// routed as offering no volumes.
	VolumesKnown bool `json:"volumesKnown,omitempty"`
	// Capabilities is the capability set the agent advertised at registration
	// (native, container, pod). Registration is the only other writer of that
	// column, and a heartbeat can recreate an agent row without it, so a row
	// recreated that way would otherwise stay without capabilities until the
	// agent restarted. Sending it on every claim lets the controller restore it
	// on the next poll. Empty (or absent) means "not supplied", which is what an
	// older agent sends, and never clears the recorded capabilities.
	Capabilities []string `json:"capabilities,omitempty"`
	// AgentName restores the takeover group on a claim, like Capabilities: a
	// heartbeat can recreate an agents row without it.
	AgentName string `json:"agentName,omitempty"`
}

type ClaimResponse struct {
	RunID   string            `json:"runId"`
	JobName string            `json:"jobName"`
	Params  map[string]string `json:"params"`
	// Run is the run-level metadata (trigger, origin, job labels).
	Run *ClaimRunMeta `json:"run,omitempty"`
	// Vars are the merged plain-text variables for this run: global Vars
	// manifests overlaid by the job's spec.vars. Merged once here, at claim
	// assembly, so a manifest change affects runs claimed after it and does
	// not disturb a run already in flight.
	Vars          map[string]string `json:"vars,omitempty"`
	Stages        []ClaimStage      `json:"stages"`
	Finally       []ClaimStage      `json:"finally,omitempty"`
	JobOutputs    []string          `json:"jobOutputs"`
	SecretsNeeded []string          `json:"secretsNeeded"`
	// FailFast removed
	TimeoutMinutes float64 `json:"timeoutMinutes,omitempty"`
	// PodTemplate.Resolved (JSON "resolved") is operator content: the snapshot of
	// the named PodTemplate taken when the run was created. Every other field of
	// it (Name, Override, Workspace, ...) is job content.
	PodTemplate *dsl.JobPodTemplate `json:"podTemplate,omitempty"`
	Native      bool                `json:"native,omitempty"`
	// CleanWorkspace is the job's spec.cleanWorkspace. The agent ORs it with
	// PodTemplate.CleanWorkspace to decide whether to wipe a volume used as
	// the workspace.
	CleanWorkspace        bool `json:"cleanWorkspace,omitempty"`
	MatrixMaxCombinations int  `json:"matrixMaxCombinations,omitempty"`
	// Volumes are the job's spec.volumes with every name expanded against the
	// run's params, exactly as the controller routed the run on them. Each
	// entry may still list several candidate names; the agent picks one it can
	// hold.
	Volumes []dsl.VolumeMount `json:"volumes,omitempty"`
	// Durable is true when the controller journals this run so another agent of
	// the same takeover group can resume it. ClaimEpoch is the claim's epoch
	// (it grows with every claim, takeover and requeue of the run, and is never
	// reset); journal appends and the run's finish must echo it.
	Durable    bool `json:"durable,omitempty"`
	ClaimEpoch int  `json:"claimEpoch,omitempty"`
}

// JournalEntry is one entry of a durable run's journal.
type JournalEntry struct {
	Seq     int64           `json:"seq"`
	Key     string          `json:"key"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// JournalAppendRequest appends entries to a durable run's journal.
type JournalAppendRequest struct {
	ClaimEpoch int            `json:"claimEpoch"`
	Entries    []JournalEntry `json:"entries"`
}

// OrphanedRun is a durable run awaiting takeover by an agent of its group.
type OrphanedRun struct {
	RunID         string    `json:"runId"`
	Detached      bool      `json:"detached"`
	TakeoverAfter time.Time `json:"takeoverAfter"`
}

// TakeoverResponse is the answer to a successful run takeover.
type TakeoverResponse struct {
	RunID      string `json:"runId"`
	ClaimEpoch int    `json:"claimEpoch"`
}

// JournalResponse is the journal read by a durable run's owner.
type JournalResponse struct {
	ClaimEpoch       int               `json:"claimEpoch"`
	Entries          []JournalEntry    `json:"entries"`
	LogOffsets       map[string]int64  `json:"logOffsets,omitempty"`
	SidecarLogSince  map[int]time.Time `json:"sidecarLogSince,omitempty"`
	AlreadyFinalized bool              `json:"alreadyFinalized,omitempty"`
}

// ClaimStage is either a single step (Step set) or an explicit parallel group (Parallel set).
// Foreach/matrix steps arrive as a single ClaimStep with Matrix set (foreach is normalized to a
// 1-dimension matrix); the agent expands them at runtime.
type ClaimStage struct {
	Step     *ClaimStep  `json:"step,omitempty"`
	Parallel []ClaimStep `json:"parallel,omitempty"`
}

type ClaimStep struct {
	Index      int               `json:"index"`
	StageIndex int               `json:"stageIndex"`
	Name       string            `json:"name"`
	If         string            `json:"if,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Run        string            `json:"run"`
	Outputs    map[string]string `json:"outputs,omitempty"`
	Call       *ClaimCallStep    `json:"call,omitempty"`
	Cache      *dsl.CacheStep    `json:"cache,omitempty"`
	Post       *PostStep         `json:"post,omitempty"`
	// Needs removed — use parallel: or foreach:
	ContinueOnError bool   `json:"continueOnError,omitempty"`
	Container       string `json:"container,omitempty"`
	ScopeID         string `json:"scopeID,omitempty"`
	ScopeImage      string `json:"scopeImage,omitempty"`
	// ScopeResourceLimits carries dsl.StepEntry.ScopeResourceLimits (see its
	// doc comment) from the controller to the agent — the same trip
	// ScopeImage makes. Limits only; runsIn.resources.requests is rejected at
	// apply time (internal/dsl/parse.go's validateResources), so it never
	// reaches a claim.
	ScopeResourceLimits *dsl.ResourceList     `json:"scopeResourceLimits,omitempty"`
	TimeoutMinutes      float64               `json:"timeoutMinutes,omitempty"`
	Retry               *dsl.RetrySpec        `json:"retry,omitempty"`
	UploadArtifact      *UploadArtifactStep   `json:"uploadArtifact,omitempty"`
	DownloadArtifact    *DownloadArtifactStep `json:"downloadArtifact,omitempty"`
	Matrix              *ClaimMatrixDef       `json:"matrix,omitempty"`
	MatrixValues        map[string]string     `json:"matrixValues,omitempty"`
	MatrixKey           string                `json:"matrixKey,omitempty"`
	Approval            *ClaimApproval        `json:"approval,omitempty"`
	// Shell is the effective interpreter argv resolved by the controller
	// (step.shell if set, else spec.shell, else nil). Nil means "the agent
	// applies the shim default" — the controller never writes the /.ucd
	// path itself; that is agent territory.
	Shell []string `json:"shell,omitempty"`
}

// DisplayName returns the human-facing step name: matrix copies get the
// combination appended, e.g. `build (linux, amd64)`. Safe because dimension
// values may not contain "/" (enforced at expansion).
func (s ClaimStep) DisplayName() string {
	if s.MatrixKey == "" {
		return s.Name
	}
	return s.Name + " (" + strings.ReplaceAll(s.MatrixKey, "/", ", ") + ")"
}

// ClaimMatrixDef is the wire form of a matrix (or foreach, normalized to one
// dimension) definition. The agent expands it at runtime.
type ClaimMatrixDef struct {
	Dimensions []ClaimMatrixDimension `json:"dimensions"`
	Exclude    []map[string]string    `json:"exclude,omitempty"`
}

type ClaimMatrixDimension struct {
	Name   string             `json:"name"`
	Source ClaimForeachSource `json:"source"`
}

type ClaimForeachSource struct {
	Literal []string `json:"literal,omitempty"`
	Expr    string   `json:"expr,omitempty"`
}

type ClaimCallStep struct {
	Job    string            `json:"job"`
	Params map[string]string `json:"params"` // template strings (expanded by the agent at runtime)
}

type StepReportRequest struct {
	RunID      string    `json:"runId"`
	StepIndex  int       `json:"stepIndex"`
	StageIndex int       `json:"stageIndex"`
	StepName   string    `json:"stepName"`
	Status     string    `json:"status"`
	ExitCode   int       `json:"exitCode,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitempty"`
	EndedAt    time.Time `json:"endedAt,omitempty"`
	Variant    string    `json:"variant,omitempty"`
	// Attempts is the number of tries a step took (the last try's number). Optional:
	// agents that predate it omit it, and the controller then treats it as 1.
	Attempts int `json:"attempts,omitempty"`

	ChildRunID  string `json:"childRunId,omitempty"`
	CallJobName string `json:"callJobName,omitempty"`
}

type StepReport struct {
	Index      int        `json:"index"`
	StageIndex int        `json:"stageIndex"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	ExitCode   *int       `json:"exitCode,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	Variant    string     `json:"variant,omitempty"`

	ChildRunID  string `json:"childRunId,omitempty"`
	CallJobName string `json:"callJobName,omitempty"`

	Kind    string `json:"kind,omitempty"`    // run|cache|call|uses|uploadArtifact|downloadArtifact|approval|sidecar
	Section string `json:"section,omitempty"` // main|finally
	Matrix  bool   `json:"matrix,omitempty"`  // true if the (planned) step is a matrix/foreach step
}

type LogAppendRequest struct {
	RunID     string    `json:"runId"`
	StepIndex int       `json:"stepIndex"`
	Stream    string    `json:"stream"`
	Timestamp time.Time `json:"timestamp"`
	Line      string    `json:"line"`
	// StreamKey and EndOffset make the line idempotent across resends: the
	// controller drops it when EndOffset (the raw byte offset in the source
	// file just past this line) is not above the offset already stored for
	// (run, StreamKey). Empty StreamKey disables the check.
	StreamKey string `json:"streamKey,omitempty"`
	EndOffset int64  `json:"endOffset,omitempty"`
}

// SidecarStatusRequest reports one user sidecar container's phase/exit to the
// controller for display. Phase is "running" or "exited". ExitCode is set only
// when Phase == "exited".
type SidecarStatusRequest struct {
	RunID    string `json:"runId"`
	Name     string `json:"name"`
	Index    int    `json:"index"`
	Phase    string `json:"phase"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

type LogLine struct {
	Seq       int64     `json:"seq"`
	StepIndex int       `json:"stepIndex"`
	Stream    string    `json:"stream"`
	Timestamp time.Time `json:"timestamp"`
	Line      string    `json:"line"`
}

// ---- outputs ----

// SetOutputsRequest is the request body used by the agent to report step or run outputs.
type SetOutputsRequest struct {
	Outputs map[string]string `json:"outputs"`
}

// RunOutputs is the GET response for run-level outputs.
type RunOutputs struct {
	RunID   string            `json:"runId"`
	Outputs map[string]string `json:"outputs"`
}

// ---- secrets ----

// SetSecretRequest is the request for creating or updating a secret.
type SetSecretRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SecretMeta is the metadata for a secret without its value (for API responses).
type SecretMeta struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// AgentFetchSecretsRequest is the request used by the agent to fetch secrets.
type AgentFetchSecretsRequest struct {
	RunID string   `json:"runId"`
	Names []string `json:"names"`
}

// AgentFetchSecretsResponse is the response containing secret values sent to the agent.
type AgentFetchSecretsResponse struct {
	Secrets map[string]string `json:"secrets"`
}

// ---- PAT ----

// CreatePATRequest is the request for creating a PAT.
type CreatePATRequest struct {
	Name      string `json:"name"`
	ExpiresIn string `json:"expiresIn,omitempty"`
	// Account names the service account the PAT is created for. Empty means
	// the caller's own account.
	Account     string   `json:"account,omitempty"`
	Role        string   `json:"role,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
	// EnrollLabels bounds the labels of the enrollment tokens an agent.enroll
	// PAT may create; only valid together with the agent.enroll permission.
	EnrollLabels []string `json:"enrollLabels,omitempty"`
}

// CreatePATResponse is the PAT creation response (the token is shown only once).
type CreatePATResponse struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Role         string   `json:"role"`
	Token        string   `json:"token"` // returned only at creation time
	Permissions  []string `json:"permissions,omitempty"`
	EnrollLabels []string `json:"enrollLabels,omitempty"`
}

// Account is an account as listed by GET /api/v1/accounts.
type Account struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"` // "human" or "service"
	Name       string     `json:"name"`
	Email      string     `json:"email,omitempty"`
	Disabled   bool       `json:"disabled"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastSeenAt *time.Time `json:"lastSeenAt,omitempty"`
	PATCount   int        `json:"patCount"`
	// Issuer is the OIDC issuer a human account is bound to; empty for a
	// service account or a legacy row not yet seen since the binding.
	Issuer string `json:"issuer,omitempty"`
}

// PATMeta is the metadata for a PAT (does not include the token hash).
type PATMeta struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	// Owner labels the owning account: a person's email (else sub), or a service
	// account's name.
	Owner string `json:"owner,omitempty"`
	// Account labels the owning account: "sa:<name>" for a service account,
	// a person's email (else sub) for a human.
	Account      string   `json:"account"`
	Permissions  []string `json:"permissions,omitempty"`
	EnrollLabels []string `json:"enrollLabels,omitempty"`
	// CreatedBy is the audit actor id of the creator ("pat:<id>",
	// "oidc:<sub>"); empty for tokens created before it was recorded.
	CreatedBy string `json:"createdBy,omitempty"`
}

// ---- webhook ----

// ApplyWebhookRequest is the request for registering or updating a WebhookReceiver YAML.
type ApplyWebhookRequest struct {
	YAML string `json:"yaml"`
}

// WebhookReceiverMeta is the metadata for a WebhookReceiver (for API responses).
type WebhookReceiverMeta struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	UpdatedAt time.Time `json:"updatedAt"`
	Spec      []byte    `json:"spec,omitempty"`
}

// ---- vars ----

// ApplyVarsRequest is the request for registering or updating a Vars manifest YAML.
type ApplyVarsRequest struct {
	YAML string `json:"yaml"`
}

// VarsMeta is the metadata for a Vars manifest (for API responses).
type VarsMeta struct {
	Name string            `json:"name"`
	Vars map[string]string `json:"vars"`
}

// ---- agent volumes ----

// ApplyAgentVolumeRequest is the request for registering or updating an AgentVolume manifest YAML.
type ApplyAgentVolumeRequest struct {
	YAML string `json:"yaml"`
}

// AgentVolumeMeta is the metadata for an AgentVolume manifest (for API responses).
type AgentVolumeMeta struct {
	Name      string              `json:"name"`
	Spec      dsl.AgentVolumeSpec `json:"spec"`
	UpdatedAt time.Time           `json:"updatedAt"`
}

// ---- pod templates ----

// ApplyPodTemplateRequest is the request for registering or updating a PodTemplate manifest YAML.
type ApplyPodTemplateRequest struct {
	YAML string `json:"yaml"`
}

// PodTemplateMeta is the metadata for a PodTemplate manifest (for API
// responses). Class and Reason are recomputed on every read; UsedByJobs is set
// only when a single template is fetched by name.
type PodTemplateMeta struct {
	Name       string              `json:"name"`
	Spec       dsl.PodTemplateSpec `json:"spec"`
	Class      string              `json:"class"` // "portable" or "kubernetes-only"
	Reason     string              `json:"reason,omitempty"`
	UsedByJobs *int                `json:"usedByJobs,omitempty"`
	UpdatedAt  time.Time           `json:"updatedAt"`
}

// ---- schedules ----

// ApplyScheduleRequest is the request for registering or updating a Schedule YAML.
type ApplyScheduleRequest struct {
	YAML string `json:"yaml"`
}

// ScheduleMeta is the metadata for a Schedule (for API responses).
type ScheduleMeta struct {
	Name        string            `json:"name"`
	Cron        string            `json:"cron"`
	JobName     string            `json:"jobName"`
	LastFiredAt *time.Time        `json:"lastFiredAt,omitempty"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	Params      map[string]string `json:"params,omitempty"`
}

// AgentInfo holds the status information of an agent.
type AgentInfo struct {
	ID           string            `json:"id"`
	Hostname     string            `json:"hostname"`
	OS           string            `json:"os"`
	Labels       []string          `json:"labels"`
	Version      string            `json:"version"`
	Env          map[string]string `json:"env"`
	LastSeenAt   time.Time         `json:"lastSeenAt"`
	Capabilities []string          `json:"capabilities,omitempty"`
	// Volumes lists the named volumes the agent declares in its own config.
	Volumes []string `json:"volumes,omitempty"`
	// VolumeStatus is the agent's last reported state of each controller-declared
	// volume it was asked to provision.
	VolumeStatus []AgentVolumeStatus `json:"volumeStatus,omitempty"`
	// Storage is the agent's last reported disk headroom. nil when the agent has
	// never reported one.
	Storage *AgentStorage `json:"storage,omitempty"`
}

// AgentVolumeStatus is one controller-declared volume's provisioning state on
// an agent. Reason is set when Ready is false.
type AgentVolumeStatus struct {
	Name   string `json:"name"`
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

// FilesystemStats is one filesystem's free and total capacity, in bytes.
type FilesystemStats struct {
	FreeBytes  uint64 `json:"freeBytes"`
	TotalBytes uint64 `json:"totalBytes"`
}

// VolumeStats is the reading for one named volume. MeasuredAt is when the agent
// took it, not when the controller stored it, so a reading that stopped being
// refreshed stays visibly old.
type VolumeStats struct {
	FilesystemStats
	MeasuredAt time.Time `json:"measuredAt"`
	// UsedBytes is the space in use on the volume's own filesystem (total minus
	// free). nil means the agent does not report it: only Kubernetes agents do,
	// since their volumes are PVCs with a filesystem of their own.
	UsedBytes *uint64 `json:"usedBytes,omitempty"`
	// ClaimBlocked is true while the agent keeps this volume out of its claims
	// (BusyVolumes) because its free space is below minFreeDisk. Runs that need
	// the volume stay queued; other runs are unaffected.
	ClaimBlocked bool `json:"claimBlocked,omitempty"`
}

// AgentStorage is one agent's disk headroom, as carried on a heartbeat and
// persisted by the controller.
//
// It is a snapshot: the controller replaces everything it holds for the agent
// with each reading, so a volume dropped from the agent's configuration loses
// its row rather than lingering.
//
// An agent may legitimately omit parts of it, which is why Workspace is a
// pointer and Volumes a map. A Kubernetes agent has no workspace filesystem and
// no minFreeDisk. Absent must stay absent end to end: a zero would read as
// "plenty of space" (or as a disk that is exactly full), and a false
// reassurance is worse than no series at all.
type AgentStorage struct {
	// AgentName is the name the metrics series are labelled with next to the
	// agent ID: the hostname for a host agent, the configured agentName for a
	// Kubernetes agent. Replicas of one Kubernetes agent each enrol under their
	// own agent ID yet share one set of PVCs named <agentName>.<volume>, so the
	// ID alone would report one physical volume N times.
	AgentName string `json:"agentName,omitempty"`
	// Workspace is the workspace filesystem; nil when the agent has none.
	Workspace *FilesystemStats `json:"workspace,omitempty"`
	// Volumes is keyed by volume name; nil or empty when the agent declares none
	// or cannot measure them.
	Volumes map[string]VolumeStats `json:"volumes,omitempty"`
	// MinFreeDiskBytes is the agent's minFreeDisk threshold resolved to bytes
	// for the workspace filesystem (a percentage is resolved against its total).
	// nil means the threshold is not known: the agent has no such setting at all
	// (a Kubernetes agent), or it is a percentage and the workspace has no fresh
	// measurement to resolve it against. A non-nil 0 means the check is
	// disabled. These must stay distinct: the disabled case is itself a warning
	// an operator needs to see, and an unknown threshold must not look like it.
	MinFreeDiskBytes *uint64 `json:"minFreeDiskBytes,omitempty"`
	// ClaimBlockedByDisk reports whether the agent is currently declining to
	// claim work because free space is below the threshold. nil means the agent
	// performs no claim-time disk check; a non-nil false means it checked and is
	// not blocked.
	ClaimBlockedByDisk *bool `json:"claimBlockedByDisk,omitempty"`
}

type UploadArtifactStep struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type DownloadArtifactStep struct {
	Name    string `json:"name"`
	DestDir string `json:"destDir,omitempty"`
	// RunID selects the run to download from; template-expanded and
	// validated agent-side. Empty means the current run.
	RunID string `json:"runId,omitempty"`
}

// ---- post step ----

// PostStep is the post-processing executed after a step completes. Included in ClaimStep.
type PostStep struct {
	Run string            `json:"run,omitempty"`
	Env map[string]string `json:"env,omitempty"`
	// Shell is carried only when the dsl post: hook declares its own
	// shell:. Nil means the agent inherits the owning step's effective
	// ClaimStep.Shell.
	Shell []string `json:"shell,omitempty"`
}

// ---- gitcredential ----

// UpsertGitCredentialRequest is the request for registering or updating a GitCredential.
type UpsertGitCredentialRequest struct {
	Name       string `json:"name"`
	Host       string `json:"host"`
	CredType   string `json:"credType"`             // "token" | "sshKey" | "githubApp"
	SecretRef  string `json:"secretRef"`            // name of an existing secret
	KnownHosts string `json:"knownHosts,omitempty"` // optional pinned OpenSSH known_hosts lines (sshKey only)
	// ControllerUse is optional; nil means true.
	ControllerUse *bool            `json:"controllerUse,omitempty"`
	GitHubApp     *GitHubAppConfig `json:"githubApp,omitempty"`
	JobAccess     *GitJobAccess    `json:"jobAccess,omitempty"`
}

// GitCredentialMeta is the metadata for a GitCredential (for API responses).
type GitCredentialMeta struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Host       string `json:"host"`
	CredType   string `json:"credType"`
	SecretRef  string `json:"secretRef"`
	KnownHosts string `json:"knownHosts,omitempty"`
	// ControllerUse reports whether the controller may use the credential for its own git fetches.
	ControllerUse bool             `json:"controllerUse"`
	GitHubApp     *GitHubAppConfig `json:"githubApp,omitempty"`
	JobAccess     *GitJobAccess    `json:"jobAccess,omitempty"`
	CreatedAt     time.Time        `json:"createdAt"`
}

// ---- approvals ----

// ClaimApproval is the approval gate definition sent to agents in a ClaimStep.
type ClaimApproval struct {
	Message        string  `json:"message,omitempty"`
	TimeoutMinutes float64 `json:"timeoutMinutes"`
}

// ApprovalDecisionRequest is the request body for approving or rejecting an approval gate.
type ApprovalDecisionRequest struct {
	Decision string `json:"decision"` // "approve" | "reject"
	Comment  string `json:"comment,omitempty"`
}

// CreateApprovalRequest is the request body for creating an approval record.
type CreateApprovalRequest struct {
	StepIndex      int     `json:"stepIndex"`
	StepName       string  `json:"stepName"`
	Message        string  `json:"message,omitempty"`
	TimeoutMinutes float64 `json:"timeoutMinutes"`
}

// RunApproval represents a manual approval gate for a run step.
type RunApproval struct {
	RunID     string     `json:"runId"`
	StepIndex int        `json:"stepIndex"`
	StepName  string     `json:"stepName"`
	Message   string     `json:"message"`
	Status    string     `json:"status"` // Pending | Approved | Rejected | TimedOut
	DecidedBy string     `json:"decidedBy,omitempty"`
	Comment   string     `json:"comment,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	TimeoutAt *time.Time `json:"timeoutAt,omitempty"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
}

// ---- audit ----

// AuditLog represents a single recorded state-changing API operation.
type AuditLog struct {
	ID         int64     `json:"id"`
	OccurredAt time.Time `json:"occurredAt"`
	Actor      string    `json:"actor"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Action     string    `json:"action"`
	Resource   string    `json:"resource,omitempty"`
	Status     int       `json:"status"`
	Permission string    `json:"permission,omitempty"`
	Scope      string    `json:"scope,omitempty"`
	GrantedBy  string    `json:"grantedBy,omitempty"`
	// ActorID is the stable identity of the caller ("pat:<id>", "oidc:<sub>",
	// "agent:<id>"; old rows may carry "break-glass"). Actor is only a display name and is not
	// unique; empty for rows written before ActorID was recorded.
	ActorID string `json:"actorId,omitempty"`
	// ActorSub is the OIDC subject behind the actor, when there is one.
	ActorSub string `json:"actorSub,omitempty"`
	// Details is optional structured context for the event (for example the
	// repositories a git token was minted for); absent when none was recorded.
	Details json.RawMessage `json:"details,omitempty"`
}

// GitHubAppConfig identifies a GitHub App registration used by a githubApp
// GitCredential.
type GitHubAppConfig struct {
	AppID          int64  `json:"appId"`
	InstallationID int64  `json:"installationId,omitempty"`
	APIURL         string `json:"apiURL,omitempty"`
}

// GitJobAccess is the policy bounding what a job-side token minted from a
// GitCredential may reach.
type GitJobAccess struct {
	Folders      []string          `json:"folders"`
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

// ---- appsource ----

// ApplyAppSourceRequest is the request for registering or updating an AppSource YAML.
type ApplyAppSourceRequest struct {
	YAML string `json:"yaml"`
}

// ResourceRef identifies a resource managed by an AppSource
// (API mirror of store.ResourceRef).
type ResourceRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// AppSourceSyncPolicy is the API mirror of dsl.AppSyncPolicy.
type AppSourceSyncPolicy struct {
	Interval            string `json:"interval,omitempty"`
	Prune               bool   `json:"prune,omitempty"`
	AllowManualOverride bool   `json:"allowManualOverride,omitempty"`
}

// AppSourceMeta is the metadata for an AppSource (for API responses).
type AppSourceMeta struct {
	Name             string               `json:"name"`
	RepoURL          string               `json:"repoURL"`
	TargetRevision   string               `json:"targetRevision"`
	Path             string               `json:"path"`
	LastSyncedAt     *time.Time           `json:"lastSyncedAt,omitempty"`
	LastCommit       string               `json:"lastCommit,omitempty"`
	SyncStatus       string               `json:"syncStatus,omitempty"`
	LastError        string               `json:"lastError,omitempty"`
	UpdatedAt        time.Time            `json:"updatedAt"`
	SyncPolicy       *AppSourceSyncPolicy `json:"syncPolicy,omitempty"`
	ManagedResources []ResourceRef        `json:"managedResources,omitempty"`
}

// ---- kubernetes sidecar authentication ----

// KubernetesStoreCredentialAudience is the projected ServiceAccount token
// audience a job Pod's sidecar presents to the controller's object endpoints
// (POST /api/v1/runs/{runID}/objects/presign). The name predates the presign
// design: the token no longer buys store credentials, only per-object URLs
// for the run its Pod is bound to.
//
// This lives in internal/api, not internal/controller (where the sibling
// KubernetesEnrollmentAudience lives), because — unlike enrollment, whose
// audience only ever appears on the controller side of a TokenReview — this
// audience is minted at runtime by Go code on BOTH sides: internal/k8sagent's
// podbuilder.go writes it into a projected volume it constructs per job Pod,
// and internal/controller verifies it in a TokenReview.
//
// Deliberately a different literal from KubernetesEnrollmentAudience: if a
// job Pod's token were accepted for enrollment, any job could register
// itself as an agent, and if an agent's enrollment token were accepted here
// it would authenticate as a sidecar. See kubernetes_token_test.go and
// object_requester_test.go for the tests asserting the separation in both
// directions.
const KubernetesStoreCredentialAudience = "unified-cd-store-credentials"

// ---- authz policy view (spec 5.18) ----

// AuthzPolicy is the authorization policy as the controller resolved it at
// startup (GET /api/v1/authz/policy). It carries no secrets.
type AuthzPolicy struct {
	OIDC       bool                `json:"oidc"`
	RolesClaim string              `json:"rolesClaim"`
	Bundles    map[string][]string `json:"bundles"`
	Legacy     AuthzLegacy         `json:"legacy"`
	Global     []AuthzGrantEntry   `json:"global"`
	Folders    []AuthzFolderEntry  `json:"folders"`
}

// AuthzLegacy lists the roleMap, userMap and defaultRole settings with the
// role and global permissions each resolves to.
type AuthzLegacy struct {
	RoleMap     []AuthzLegacyEntry `json:"roleMap"`
	UserMap     []AuthzLegacyEntry `json:"userMap"`
	DefaultRole AuthzLegacyEntry   `json:"defaultRole"`
}

// AuthzLegacyEntry is one legacy mapping. When Role is not a built-in role
// (and is neither empty nor "deny"), a roleMap entry is Ignored (it never
// matches) while a userMap or defaultRole entry is Denies (the runtime denies
// the user, or everyone the default would have covered).
type AuthzLegacyEntry struct {
	Key         string   `json:"key"`
	Role        string   `json:"role"`
	Ignored     bool     `json:"ignored,omitempty"`
	Denies      bool     `json:"denies,omitempty"`
	Permissions []string `json:"permissions"`
}

// AuthzGrantEntry is one oidc.permissions entry. Subject is "group" or "user";
// Grant is the configured list as written, Permissions its expansion at the
// scope of the entry.
type AuthzGrantEntry struct {
	Subject     string   `json:"subject"`
	Name        string   `json:"name"`
	Grant       []string `json:"grant"`
	Permissions []string `json:"permissions"`
}

// AuthzFolderEntry holds the entries of one oidc.permissions folder.
type AuthzFolderEntry struct {
	Folder  string            `json:"folder"`
	Entries []AuthzGrantEntry `json:"entries"`
}

// AuthzExplainRequest is the body of POST /api/v1/authz/explain. Groups is a
// pointer so that an omitted list and an empty list are distinguishable.
type AuthzExplainRequest struct {
	User   string    `json:"user,omitempty"`
	Groups *[]string `json:"groups,omitempty"`
	Job    string    `json:"job,omitempty"`
	Folder string    `json:"folder,omitempty"`
}

// AuthzExplainIdentity is the identity an explanation was computed for.
// GroupsSource is "request", "login" or "none".
type AuthzExplainIdentity struct {
	User         string   `json:"user"`
	Groups       []string `json:"groups"`
	GroupsSource string   `json:"groupsSource"`
}

// AuthzExplainScope is the scope an explanation was computed at. Kind is
// "global", "job" or "folder".
type AuthzExplainScope struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
}

// AuthzExplainedPermission is one held permission with every grant that gave it.
type AuthzExplainedPermission struct {
	Permission string   `json:"permission"`
	GrantedBy  []string `json:"grantedBy"`
}

// AuthzExplainResponse is the answer of POST /api/v1/authz/explain.
type AuthzExplainResponse struct {
	Identity     AuthzExplainIdentity       `json:"identity"`
	Scope        AuthzExplainScope          `json:"scope"`
	GlobalRole   string                     `json:"globalRole"`
	LoginAllowed bool                       `json:"loginAllowed"`
	Permissions  []AuthzExplainedPermission `json:"permissions"`
}

// CLIDeviceStartResponse is returned by POST /api/v1/auth/cli/device/start.
type CLIDeviceStartResponse struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete,omitempty"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// CLIDeviceTokenRequest is the body of POST /api/v1/auth/cli/device/token.
type CLIDeviceTokenRequest struct {
	DeviceCode string `json:"deviceCode"`
}

// CLIRefreshRequest is the body of POST /api/v1/auth/cli/refresh and
// /api/v1/auth/cli/revoke. Client is "device" or "browser".
type CLIRefreshRequest struct {
	RefreshToken string `json:"refreshToken"`
	Client       string `json:"client"`
}

// CLIBrowserExchangeRequest is the body of POST /api/v1/auth/cli/browser/exchange.
type CLIBrowserExchangeRequest struct {
	Code         string `json:"code"`
	CodeVerifier string `json:"codeVerifier"`
}

// CLITokenResponse carries the tokens relayed to the CLI. Expiry is the
// id_token exp claim.
type CLITokenResponse struct {
	IDToken      string    `json:"idToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	Expiry       time.Time `json:"expiry"`
}

// CLIErrDeviceFlowUnsupported is the CLIOAuthError.Error code the device relay
// returns when the identity provider's discovery has no device authorization
// endpoint. It is distinct from a server_error (provider unreachable).
const CLIErrDeviceFlowUnsupported = "device_flow_unsupported"

// CLIOAuthError is an OAuth error relayed from the identity provider: only the
// error code and description, never the raw upstream body.
type CLIOAuthError struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"errorDescription,omitempty"`
}
