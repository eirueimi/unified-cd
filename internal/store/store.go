package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
)

var (
	ErrAgentCredentialNotFound = errors.New("agent credential not found")
	ErrAgentIdentityDisabled   = errors.New("agent identity disabled")
	ErrAgentEnrollmentInvalid  = errors.New("agent enrollment invalid")
	ErrAgentRefreshReplay      = errors.New("agent refresh replay")

	// ErrCLIStateNotFound is returned by SetCLIOIDCStateCallbackHash when the
	// state is unknown, expired or not a CLI state.
	ErrCLIStateNotFound = errors.New("cli oidc state not found")
)

type AgentIdentity struct {
	ID, AgentID, Status, EnrollmentMethod, ExternalSubject string
	AuthorizedLabels, AuthorizedCapabilities               []string
	CreatedAt                                              time.Time
	DisabledAt, LastAuthenticatedAt                        *time.Time
}

type AgentCredentialAuth struct {
	CredentialID, IdentityID, AgentID, Kind, TokenHash, Status string
	AuthorizedLabels, AuthorizedCapabilities                   []string
	ExpiresAt, CreatedAt                                       time.Time
	RevokedAt                                                  *time.Time
}

type NewAgentCredential struct {
	ID, Kind, FamilyID, TokenHash string
	Generation                    int
	ExpiresAt                     time.Time
}

type AgentCredentialIssue struct {
	AgentID, EnrollmentMethod, ExternalSubject string
	AuthorizedLabels, AuthorizedCapabilities   []string
	Access                                     NewAgentCredential
	Refresh                                    *NewAgentCredential
}

type AgentEnrollmentToken struct {
	ID, AgentID, CreatedBy                   string
	AuthorizedLabels, AuthorizedCapabilities []string
	ExpiresAt, CreatedAt                     time.Time
	UsedAt, RevokedAt                        *time.Time
}

// AgentEnrollmentPolicy constrains a non-interactive workload identity provider.
// ProviderConfig and SubjectConstraints are provider-owned JSON shapes; credential
// material must never be stored in either field.
type AgentEnrollmentPolicy struct {
	ID                     string
	Name                   string
	Provider               string
	ProviderConfig         json.RawMessage
	SubjectConstraints     json.RawMessage
	AgentIDTemplate        string
	AllowedLabels          []string
	RequiredLabels         []string
	AuthorizedCapabilities []string
	AccessTokenTTL         time.Duration
	Enabled                bool
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// LogArchive holds log metadata for a Run that has been archived to object storage.
type LogArchive struct {
	RunID      string
	ObjectKey  string
	SizeBytes  int64
	ArchivedAt time.Time
	// LineCount and MaxSeq record how many logs rows (and up to what seq)
	// the archive object covers, as observed at archive time. TrimRunLogs
	// compares these against the live logs table to detect a
	// coverage gap (see ErrArchiveIncomplete) before deleting anything.
	LineCount int64
	MaxSeq    int64
	// TrimmedAt is set when the run's logs rows were deleted from the DB
	// after archival; nil means the rows are still present.
	TrimmedAt *time.Time
}

// LogSearchMatch locates one search hit: Row is the 0-based row number
// within the same view ListLogsRange addresses.
type LogSearchMatch struct {
	Row       int64 `json:"row"`
	Seq       int64 `json:"seq"`
	StepIndex int   `json:"stepIndex"`
}

// PAT holds Personal Access Token metadata (does not include the token_hash).
type PAT struct {
	ID         string
	Name       string
	Role       string
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	LastUsedAt *time.Time
	// Permissions is the PAT's permission ceiling list; nil means NULL (the
	// role column is the ceiling).
	Permissions []string
	// EnrollLabels bounds the labels an enrollment-only PAT (agent.enroll) may
	// put on the enrollment tokens it creates; nil means no bound.
	EnrollLabels []string
	// CreatedBy is the audit actor id ("pat:<id>", "oidc:<sub>", "bootstrap", "recovery")
	// of the caller that created the PAT through the API; empty when unknown
	// (NULL: rows that predate migration 030).
	CreatedBy string
	// AccountID is the owning account (accounts.id).
	AccountID string
}

// AuditEntry is one audit_logs row. Permission, Scope and GrantedBy describe
// the authorization decision and are stored as NULL when empty. Actor is a
// display name only (PAT names are not unique); ActorID is the stable identity
// ("pat:<id>", "oidc:<sub>", "bootstrap", "recovery", "agent:<id>"; old rows may carry "break-glass") and ActorSub the OIDC
// subject behind it. ActorID and ActorSub are stored as NULL when empty.
type AuditEntry struct {
	Actor, Method, Path, Action, Resource string
	Status                                int
	Permission, Scope, GrantedBy          string
	ActorID, ActorSub                     string
	// Details is optional structured context stored as JSONB; nil or empty is
	// stored as SQL NULL.
	Details map[string]any
}

// IssuerAccountCount is the number of human accounts bound to Issuer.
type IssuerAccountCount struct {
	Issuer string
	Count  int
}

// WebhookReceiver holds the configuration of a webhook receiver.
type WebhookReceiver struct {
	ID        string
	Name      string
	Spec      []byte
	UpdatedAt time.Time
}

// AgentVolumeRecord is one stored AgentVolume manifest. Spec is the raw JSON of
// the AgentVolume spec.
type AgentVolumeRecord struct {
	Name      string
	Spec      []byte
	UpdatedAt time.Time
}

// PodTemplateRecord is one stored PodTemplate manifest. Spec is the raw JSON of
// the PodTemplate spec.
type PodTemplateRecord struct {
	Name      string
	Spec      []byte
	UpdatedAt time.Time
}

// VarsRecord is one stored Vars manifest. Spec is the raw JSON of dsl.VarsSpec.
type VarsRecord struct {
	Name string
	Spec []byte
}

// Schedule represents a cron schedule trigger.
type Schedule struct {
	Name        string
	Cron        string
	JobName     string
	Params      map[string]string
	LastFiredAt *time.Time
	UpdatedAt   time.Time
}

// StoredSecret holds an encrypted secret stored in the database.
type StoredSecret struct {
	ID           string
	Name         string
	EncryptedDEK []byte
	Ciphertext   []byte
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// SecretMeta holds secret metadata without the secret value.
type SecretMeta struct {
	ID        string
	Name      string
	CreatedAt time.Time
}

// ResourceRef identifies a resource managed by an AppSource.
type ResourceRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// AppSource holds a GitOps source definition.
type AppSource struct {
	Name             string
	Spec             []byte
	LastSyncedAt     *time.Time
	LastCommit       string
	ManagedResources []ResourceRef
	UpdatedAt        time.Time
	SyncStatus       string
	LastError        string
}

// GitCredential holds per-host Git credentials.
type GitCredential struct {
	ID         string
	Name       string
	Host       string
	CredType   string // "token" | "sshKey" | "githubApp"
	SecretRef  string // name of an existing StoredSecret
	KnownHosts string // optional pinned OpenSSH known_hosts lines (sshKey type only)
	// ControllerUse reports whether the controller may use this credential for its
	// own git fetches (GetGitCredentialByHost only returns such rows).
	ControllerUse bool
	GitHubApp     *api.GitHubAppConfig // githubApp type only
	JobAccess     *api.GitJobAccess    // optional job-side access policy
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// PendingRun holds the minimum information about a Run needed for git:// URI resolution.
type PendingRun struct {
	ID        string
	JobName   string
	Spec      []byte
	CreatedAt time.Time
}

// LogAppend is one line for the batch append path. The fields mirror
// AppendLog's parameters exactly.
type LogAppend struct {
	RunID     string
	StepIndex int
	Stream    string
	Timestamp time.Time
	Line      string
	// StreamKey and EndOffset make a line idempotent across resends. When
	// StreamKey is non-empty, AppendLogs drops the line if EndOffset is not
	// above the offset already stored for (run, StreamKey) and returns
	// LogSeqDuplicate for it. EndOffset is the byte offset just past the line
	// in its source stream. Lines without a StreamKey are always appended.
	StreamKey string
	EndOffset int64
}

// LogSeqDuplicate is the seq AppendLogs returns for a line dropped because its
// EndOffset was already covered. It is negative so it cannot be confused with
// a real seq (> 0) or with 0, which means the run's logs are sealed. Consumers
// that fan out per-line results (NOTIFY/SSE publishers and the like) must skip
// lines carrying this value.
const LogSeqDuplicate int64 = -1

// CallIdempotency identifies a child run created by a call step so a retried
// call (after a takeover) does not create a second child. The zero value
// (empty Key) disables the check.
type CallIdempotency struct {
	ParentRunID string
	Key         string
}

// RunOrigin is the origin metadata CreateRun records on a run. The zero value
// is an API-triggered run with no job metadata.
type RunOrigin struct {
	Trigger        string
	JobLabels      map[string]string
	JobAnnotations map[string]string
	ScheduledAt    *time.Time
	// Call, when Key is set, makes CreateRun idempotent per (parent, key): a
	// second create returns ErrDuplicateChildRun.
	Call CallIdempotency
}

// JobMeta is the job metadata UpsertJob records. Nil maps clear the stored value.
type JobMeta struct {
	Labels      map[string]string
	Annotations map[string]string
}

type Store interface {
	UpsertJob(ctx context.Context, name, apiVersion string, spec []byte, meta JobMeta) (*api.Job, error)
	GetJob(ctx context.Context, name string) (*api.Job, error)
	ListJobs(ctx context.Context) ([]api.Job, error)
	// LastRunsByJob returns the most recently created run of every job name
	// that has at least one run, keyed by job name.
	LastRunsByJob(ctx context.Context) (map[string]api.JobLastRun, error)
	DeleteJob(ctx context.Context, name string) error
	// RenameJob re-keys a job from oldName to newName and repoints run history,
	// in a single transaction. If newName already exists, the oldName row is
	// treated as an orphan: run history is repointed to newName and the orphan is
	// deleted. Idempotent: a missing oldName is a no-op.
	RenameJob(ctx context.Context, oldName, newName string) error
	CreateRun(ctx context.Context, jobName string, params map[string]string, spec []byte, agentSelector []string, requiredCaps []string, triggeredBy string, displayName string, origin RunOrigin) (*api.Run, error)
	// ListChildRunIDs returns the IDs of runs directly spawned by parentRunID via
	// call: steps (recorded as child_run_id on the parent's step reports), so a
	// cancellation of the parent can cascade to its children.
	ListChildRunIDs(ctx context.Context, parentRunID string) ([]string, error)
	// ListRunningRunIDsByAgent returns IDs of Running runs claimed by agentID,
	// so an agent can fail runs its previous process incarnation left behind.
	ListRunningRunIDsByAgent(ctx context.Context, agentID string) ([]string, error)
	// ListReconcilableRunIDsByAgent returns IDs of Running runs claimed by
	// agentID whose claimed_at is older than grace, so a heartbeat reconcile
	// can fail runs the agent no longer reports as active without racing a
	// run it only just claimed (whose first heartbeat reporting it hasn't
	// landed yet).
	ListReconcilableRunIDsByAgent(ctx context.Context, agentID string, grace time.Duration) ([]string, error)
	GetRun(ctx context.Context, id string) (*api.Run, error)
	// RunJobName returns the job a run belongs to without requiring the job row; a malformed run ID is found=false, not an error.
	RunJobName(ctx context.Context, runID string) (job string, found bool, err error)
	GetRunSpec(ctx context.Context, id string) ([]byte, error)
	// GetRunClaimedAt returns when an agent claimed the run; nil when it was never claimed.
	GetRunClaimedAt(ctx context.Context, id string) (*time.Time, error)
	ListRunsByJob(ctx context.Context, jobName string, limit int) ([]api.Run, error)
	ListActiveRuns(ctx context.Context) ([]api.Run, error)
	TransitionPendingToQueued(ctx context.Context, limit int) (int, error)
	// TransitionPendingToQueuedFrom is TransitionPendingToQueued over a MOVING
	// window: it examines up to limit Pending runs after the cursor and returns the
	// cursor to resume from (nil when the end of the Pending set was reached, i.e.
	// wrap to the head). Runs blocked on concurrency stay Pending and would
	// otherwise re-fill a fixed head window forever, starving every run behind it.
	TransitionPendingToQueuedFrom(ctx context.Context, limit int, after *PendingCursor) (queued int, next *PendingCursor, err error)
	ClaimNextRun(ctx context.Context, agentID string, agentLabels []string, busyVolumes []string) (*ClaimedRun, error)
	// ClaimNextRunDetached claims the next queued detached run (see spec.detached);
	// detached runs are claimed from a budget separate from ClaimNextRun.
	ClaimNextRunDetached(ctx context.Context, agentID string, agentLabels []string) (*ClaimedRun, error)
	// RequeueClaimedRun undoes a claim: it puts a run the given agent has just
	// claimed back on the queue, for a caller that claimed successfully but
	// then hit a transient failure while assembling the response. Without it
	// such a caller has only two exits, and both are wrong: return an error and
	// the run stays Running with nobody executing it (a live, heartbeating
	// agent means ListStuckRuns never reaps it), or fail the run outright over
	// a blip. requeued is false when the run is no longer Running under this
	// agent — e.g. it was cancelled in the interim — in which case there is
	// nothing to requeue and nothing stranded.
	RequeueClaimedRun(ctx context.Context, runID, agentID string) (requeued bool, err error)
	// RequeueClaimedDurableRun is RequeueClaimedRun restricted, inside its CAS,
	// to a durable run (requeued is false for a non-durable one).
	RequeueClaimedDurableRun(ctx context.Context, runID, agentID string) (requeued bool, err error)
	// AppendRunJournal appends entries to a durable run's journal atomically.
	// Errors: ErrRunFinalized (run not Running), ErrJournalEpoch, ErrJournalSeq,
	// ErrJournalConflict. A repeated key with an identical payload is skipped.
	AppendRunJournal(ctx context.Context, runID string, epoch int, entries []JournalEntry) error
	// GetRunJournal returns the run's claim epoch and its journal ordered by seq.
	GetRunJournal(ctx context.Context, runID string) (epoch int, entries []JournalEntry, err error)
	// SetAgentTakeoverGroup stores the agent's takeover group; "" stores NULL.
	SetAgentTakeoverGroup(ctx context.Context, agentID, group string) error
	// GetAgentTakeoverGroup returns the agent's stored takeover group, or ""
	// when it has none or is unknown.
	GetAgentTakeoverGroup(ctx context.Context, agentID string) (string, error)
	// MarkRunAwaitingTakeover flags a Running durable run as orphaned
	// (takeover_after = NOW(), kept if already set). durable is false when the
	// run is not a Running durable run.
	MarkRunAwaitingTakeover(ctx context.Context, runID string) (durable bool, err error)
	// ListOrphanedRuns lists the Running durable runs awaiting takeover that
	// agentID may take over (its takeover group, the claim's label and
	// capability predicate against agentLabels, not its own runs), of the
	// given detached kind, oldest first.
	ListOrphanedRuns(ctx context.Context, agentID string, agentLabels []string, detached bool, limit int) ([]OrphanedRunRef, error)
	// TakeoverRun hands an awaiting run to agentID if it is in the run's
	// takeover group, could have claimed the run with agentLabels and is not
	// its owner already, bumping claim_epoch. ok is false when it lost the
	// race or the agent may not take the run over.
	TakeoverRun(ctx context.Context, runID, agentID string, agentLabels []string) (epoch int, ok bool, err error)
	// ListExpiredTakeovers lists Running runs that have awaited takeover
	// longer than timeout.
	ListExpiredTakeovers(ctx context.Context, timeout time.Duration) ([]string, error)
	// GetLogOffsets returns the stored end offset per stream key of the run.
	GetLogOffsets(ctx context.Context, runID string) (map[string]int64, error)
	// GetSidecarLogSince returns, per sidecar log step index, the timestamp of
	// the newest stored line.
	GetSidecarLogSince(ctx context.Context, runID string) (map[int]time.Time, error)
	// GetChildRunByIdempotencyKey returns the child run created with the
	// (parent, key) idempotency key, or nil, nil when none exists.
	GetChildRunByIdempotencyKey(ctx context.Context, parentRunID, key string) (*api.Run, error)
	MarkRunRunning(ctx context.Context, runID string) error
	MarkRunFinished(ctx context.Context, runID string, status api.RunStatus) error
	// FinishRun is like MarkRunFinished but reports whether the run actually
	// transitioned (false when it was already terminal).
	FinishRun(ctx context.Context, runID string, status api.RunStatus) (updated bool, err error)
	// FinishRunFenced is FinishRun for a durable run's driver: it lands only
	// while agentID owns the run at claim epoch epoch; a superseded driver of a
	// non-terminal run gets ErrJournalEpoch.
	FinishRunFenced(ctx context.Context, runID, agentID string, epoch int, status api.RunStatus) (updated bool, err error)
	// ClearTakeoverForOwner un-orphans the Running runs among runIDs that
	// agentID still owns (clears takeover_after) and returns the IDs it
	// cleared: a live owner that reports a run active keeps driving it.
	ClearTakeoverForOwner(ctx context.Context, agentID string, runIDs []string) ([]string, error)
	// FinishRunIfStatus is FinishRun with an extra CAS on the run's current status:
	// the write lands only if the run is still in expected. For callers acting on a
	// snapshot taken earlier (the queued-run reaper), where a run that has since been
	// claimed must not be terminalized. updated=false with a nil error means the run
	// moved on. The run's concurrency locks are released only when updated is true.
	FinishRunIfStatus(ctx context.Context, runID string, expected api.RunStatus, status api.RunStatus) (updated bool, err error)
	// CountRunsByStatus returns the number of non-terminal runs per status.
	CountRunsByStatus(ctx context.Context) (map[api.RunStatus]int, error)
	// CountAgentsByLiveness partitions registered agents by heartbeat freshness.
	CountAgentsByLiveness(ctx context.Context, staleAfter time.Duration) (alive, stale int, err error)
	DeleteRun(ctx context.Context, id string) error
	UpsertStepReport(ctx context.Context, runID string, stepIndex int, stageIndex int, stepName, variant, status string, exitCode *int, startedAt, endedAt *time.Time, childRunID, callJobName string) (firstTerminal bool, err error)
	GetRunSteps(ctx context.Context, runID string) ([]api.StepReport, error)
	// MarkRunStepsInterrupted terminalizes a reaped run's Running step reports so
	// a run failed by the stuck-run reaper / agent-reconcile (agent lost) does
	// not leave a step stuck showing Running forever. The step that was executing
	// when the agent died becomes Failed; already-terminal steps are untouched.
	// Returns the number of step rows updated.
	MarkRunStepsInterrupted(ctx context.Context, runID string) (int64, error)
	// GetRunParent returns the call step (and parent run) that launched childRunID,
	// or nil if the run was not created by a call step.
	GetRunParent(ctx context.Context, childRunID string) (*api.CalledBy, error)
	// AppendLog stores one log line. Returns (0, nil) when the line was
	// DROPPED because the run's logs are already archived (sealed) — see
	// the Postgres implementation for rationale.
	AppendLog(ctx context.Context, runID string, stepIndex int, stream string, ts time.Time, line string) (int64, error)
	// AppendLogs stores multiple log lines and notifies SSE listeners once
	// per run that had at least one line written. The returned slice is
	// parallel to lines: element i is the seq assigned to lines[i], or 0 if
	// that line was DROPPED because its run is sealed — the same convention
	// AppendLog uses. Lines for different runs may be mixed freely in the
	// input and in a successful return.
	//
	// Atomicity is per run, not per call: each run's lines are written and
	// notified independently, so a batch spanning runs A and B can commit A
	// in full, durably, with A's notify already fired, and then fail on B.
	// On error the return is (nil, err) with no partial seqs — there is no
	// way to tell from the error alone which runs, if any, committed before
	// the failure. A caller that reacts to an error by retrying the whole
	// batch (e.g. resending it unchanged) will duplicate every run that had
	// already committed. Today's only caller sends one run per call, so this
	// is not reachable in practice, but nothing in this signature prevents a
	// multi-run batch, and a future multi-run caller must plan for partial,
	// silent success on error rather than assume all-or-nothing across runs.
	AppendLogs(ctx context.Context, lines []LogAppend) ([]int64, error)
	TailLogs(ctx context.Context, runID string, afterSeq int64, limit int) ([]api.LogLine, error)
	// TailLogsRecent returns up to the last `limit` log lines for the run, in
	// ascending seq order (the tail of the log), so a bounded backfill can keep
	// the end of a huge log rather than its beginning.
	TailLogsRecent(ctx context.Context, runID string, limit int) ([]api.LogLine, error)
	// CountLogs returns the number of log lines (and the min/max seq) for the
	// run, optionally restricted to the given step indexes (nil/empty = all).
	CountLogs(ctx context.Context, runID string, steps []int) (count, minSeq, maxSeq int64, err error)
	// ListLogsRange returns `limit` lines starting at 0-based row `offset` in
	// seq order, optionally restricted to steps. Row numbering is per-view:
	// with steps set, offset 0 is the view's first line.
	ListLogsRange(ctx context.Context, runID string, steps []int, offset, limit int) ([]api.LogLine, error)
	// SearchLogs returns up to `capN` case-insensitive substring matches plus the
	// TOTAL match count (which may exceed capN). q is a raw substring; ILIKE
	// metacharacters are escaped internally.
	SearchLogs(ctx context.Context, runID string, steps []int, q string, capN int) (total int64, matches []LogSearchMatch, err error)
	// UpsertSidecarStatus records a user sidecar container's phase (running/
	// exited) and exit code (set only on exit) for display, keyed by
	// (runID, idx). Idempotent: a later report for the same key overwrites
	// the earlier one.
	UpsertSidecarStatus(ctx context.Context, runID string, idx int, name, phase string, exitCode *int) error
	// GetSidecarStatuses returns every reported sidecar status for a run,
	// ordered by idx.
	GetSidecarStatuses(ctx context.Context, runID string) ([]api.SidecarStatusRequest, error)
	// UpsertRunPodBinding records that podName/podUID is the Kubernetes Pod
	// executing runID (replacing any others), as reported by a Kubernetes agent's
	// heartbeat (api.HeartbeatRequest.PodBindings). This is what the
	// presign endpoint (internal/controller/object_requester.go) checks a
	// requesting sidecar's verified Pod identity against before issuing object
	// URLs for a run. ON CONFLICT overwrites both
	// columns, so a run reclaimed by a different Pod (after an agent
	// restart, or a stuck-run reconcile) simply replaces the stale binding —
	// there is no history to keep, and keeping one would only let a
	// long-dead Pod's identity linger as "the" binding for a run it no
	// longer executes.
	UpsertRunPodBinding(ctx context.Context, runID, podName, podUID string) error
	// GetRunPodBinding returns the Pod currently bound to runID, and ok=false
	// when no Kubernetes agent has ever reported one for it — a host-agent
	// run (which has no Kubernetes Pod at all), a run claimed before this
	// field existed, or simply a run whose first heartbeat has not landed
	// yet. The presign endpoint treats an empty binding set as 409
	// binding-pending (the sidecar retries), never as permission.
	GetRunPodBinding(ctx context.Context, runID string) (binding RunPodBinding, ok bool, err error)
	// ReplaceRunPodBindings makes pods the complete set of Pods bound to runID:
	// a run may hold its claim Pod plus the isolated scope Pods the same agent
	// created for it. Pods not listed are unbound. An empty set is a no-op.
	ReplaceRunPodBindings(ctx context.Context, runID string, pods []RunPodBinding) error
	// ListRunPodBindings returns every Pod bound to runID; the presign
	// endpoint accepts a caller whose Pod UID is any of them.
	ListRunPodBindings(ctx context.Context, runID string) ([]RunPodBinding, error)
	// DeleteRunPodBindings removes every Pod binding of runID. Called when the
	// run finishes so a pooled Pod's sidecar can no longer presign for it.
	DeleteRunPodBindings(ctx context.Context, runID string) error
	// UpsertAgent is the REGISTRATION path: it replaces the agent's labels/hostname/
	// os/version/env wholesale (a registration is the authoritative identity).
	UpsertAgent(ctx context.Context, agentID, hostname, os, version string, labels []string, capabilities []string, volumes []string, env map[string]string) error
	// UpsertAgentOnClaim is the CLAIM path: a lightweight, non-destructive upsert that
	// merges labels and only overwrites scalar fields when non-empty, so a claim never
	// clobbers richer data recorded at registration time. A non-empty volumes list is
	// written (so a row a claim recreates keeps routing volume jobs); an empty one
	// leaves the recorded volumes untouched. Capabilities follow the same rule, so
	// a row a heartbeat recreated with none gets them back on the next claim poll.
	UpsertAgentOnClaim(ctx context.Context, agentID, hostname, os, version string, labels []string, capabilities []string, volumes []string, volumesKnown bool, env map[string]string) error
	// TouchAgent refreshes an agent's last_seen_at from its heartbeat. It UPSERTs:
	// a heartbeat must be able to recreate a row something else deleted (the row is
	// not owned by the process that heartbeats it), otherwise a live agent's runs
	// are reaped as "agent lost". recreated reports that this heartbeat re-inserted
	// an absent row.
	TouchAgent(ctx context.Context, agentID string) (recreated bool, err error)
	// SetAgentStorage replaces the agent's whole storage reading (snapshot
	// semantics: a volume the agent stopped reporting loses its row). A nil s
	// clears the reading, so a heartbeat that carried none leaves no series. An
	// unknown agent is a silent no-op, not an error.
	SetAgentStorage(ctx context.Context, agentID string, s *api.AgentStorage) error
	// SetAgentVolumeStatus replaces the agent's whole controller-declared volume
	// status list; nil clears it. Same contract as SetAgentStorage.
	SetAgentVolumeStatus(ctx context.Context, agentID string, st []api.AgentVolumeStatus) error
	// ListAgentStorage returns the storage reading of every live agent (heartbeat
	// within staleAfter) that has reported one, keyed by agent ID.
	ListAgentStorage(ctx context.Context, staleAfter time.Duration) (map[string]api.AgentStorage, error)
	DeleteAgent(ctx context.Context, agentID string) error
	// ListAgents returns all agents ordered by last access descending.
	ListAgents(ctx context.Context) ([]api.AgentInfo, error)
	// GetAgent returns the agent with the given ID. Returns nil, nil if not found.
	GetAgent(ctx context.Context, id string) (*api.AgentInfo, error)
	// ListRunsByAgent returns Runs executed by the given agent, newest first.
	ListRunsByAgent(ctx context.Context, agentID string, limit int) ([]api.Run, error)
	// DeleteStaleAgents deletes agents whose last_seen_at is older than olderThan and returns the count deleted.
	DeleteStaleAgents(ctx context.Context, olderThan time.Duration) (int64, error)

	// Agent identity and credential repository.
	CreateAgentEnrollmentToken(context.Context, AgentEnrollmentToken, string) (*AgentEnrollmentToken, error)
	ListAgentEnrollmentTokens(context.Context) ([]AgentEnrollmentToken, error)
	RevokeAgentEnrollmentToken(context.Context, string) error
	UpsertAgentEnrollmentPolicy(context.Context, AgentEnrollmentPolicy) (*AgentEnrollmentPolicy, error)
	GetAgentEnrollmentPolicy(context.Context, string) (*AgentEnrollmentPolicy, error)
	ListAgentEnrollmentPolicies(context.Context) ([]AgentEnrollmentPolicy, error)
	DeleteAgentEnrollmentPolicy(context.Context, string) error
	ConsumeAgentEnrollment(ctx context.Context, enrollmentID, presentedHash string, issue AgentCredentialIssue) (*AgentIdentity, error)
	IssueExternalAgentAccess(ctx context.Context, issue AgentCredentialIssue) (*AgentIdentity, error)
	GetAgentCredentialForAuth(context.Context, string) (*AgentCredentialAuth, error)
	TouchAgentCredential(context.Context, string) error
	RotateAgentRefresh(ctx context.Context, currentID, presentedHash string, now time.Time, access, refresh NewAgentCredential, overlap time.Duration) (*AgentIdentity, error)
	SetAgentIdentityEnabled(context.Context, string, bool) error
	RevokeAgentIdentityCredentials(context.Context, string) error
	GetAgentIdentity(context.Context, string) (*AgentIdentity, error)
	// ListStuckRuns returns Running runs whose claiming agent is gone or has not
	// sent a heartbeat within staleAfter, excluding runs claimed within the grace
	// window (to avoid reaping a just-claimed run before its first heartbeat).
	// StuckRunRef.AgentMissing distinguishes "the row is absent" (no evidence of
	// death — the predicate has no time component for it) from "the heartbeat went
	// stale" (measured silence); callers must not treat them alike.
	ListStuckRuns(ctx context.Context, staleAfter, grace time.Duration) ([]StuckRunRef, error)
	// ListUnclaimableQueuedRuns returns Queued runs older than minAge for which no
	// live agent (last_seen within staleAfter) has labels satisfying the run's
	// agentSelector — i.e. runs that can never be claimed because the agent they
	// need is gone. Used by the queued-run reaper to fail them instead of leaving
	// them "in progress" forever. limit bounds the batch (<= 0 means unbounded):
	// the liveness answer goes stale while the caller works through the batch.
	ListUnclaimableQueuedRuns(ctx context.Context, minAge, staleAfter time.Duration, limit int) ([]QueuedRunRef, error)

	// Concurrency — mutex
	AcquireMutex(ctx context.Context, mutexName, runID string) (bool, error)
	ReleaseMutex(ctx context.Context, mutexName string) error

	// Concurrency — semaphore pool
	UpsertSemaphorePool(ctx context.Context, poolName string, capacity int) error
	AcquireSemaphore(ctx context.Context, poolName, runID string) (bool, error)
	ReleaseSemaphore(ctx context.Context, poolName, runID string) error

	// Outputs — step level
	SetStepOutput(ctx context.Context, runID string, stepIndex int, variant, key, value string) error
	GetStepOutputs(ctx context.Context, runID string, stepIndex int) (map[string]string, error)
	// GetStepVariantOutputs returns only one variant's outputs (variant "" is a non-matrix step).
	GetStepVariantOutputs(ctx context.Context, runID string, stepIndex int, variant string) (map[string]string, error)

	// Custom metrics
	ApplyMetricGauge(ctx context.Context, g MetricGauge, labelsHash, op string, maxSeries int) error
	ListMetricGauges(ctx context.Context, since time.Time) ([]MetricGauge, error)
	DeleteMetricGaugesBefore(ctx context.Context, before time.Time) (int64, error)
	PutMetricRealtime(ctx context.Context, r MetricRealtime) error
	// DeleteMetricRealtime removes one step's rows; stepKey "" deletes the run-level rows only.
	DeleteMetricRealtime(ctx context.Context, runID, stepKey string) error
	// DeleteMetricRealtimeForRun removes every realtime row of a run, run-level and step-level.
	DeleteMetricRealtimeForRun(ctx context.Context, runID string) error
	ListMetricRealtime(ctx context.Context) ([]MetricRealtime, error)
	DeleteMetricRealtimeForTerminalRuns(ctx context.Context) (int64, error)

	// Outputs — run level
	SetRunOutput(ctx context.Context, runID, key, value string) error
	GetRunOutputs(ctx context.Context, runID string) (map[string]string, error)

	// Scheduler — advisory lock
	// AcquireSchedulerLock tries to acquire a session-level advisory lock on a dedicated connection.
	// Returns (release, nil) if acquired — caller MUST call release() to unlock and return the connection.
	// Returns (nil, nil) if another replica holds the lock.
	AcquireSchedulerLock(ctx context.Context) (release func(), err error)
	// AcquireAdvisoryLock non-blockingly acquires a session-level advisory lock for the given key.
	// Acquired: (release, nil) — caller MUST call release() to unlock and return the connection.
	// Held by another replica: (nil, nil)
	// Error: (nil, err)
	AcquireAdvisoryLock(ctx context.Context, key int64) (release func(), err error)

	// Log Archives
	// ListRunsNeedingArchival returns terminal runs not yet archived,
	// oldest first, up to limit. excluded ids are skipped (an empty slice
	// excludes nothing) — used to skip runs currently in a failure-backoff
	// window so a poison candidate doesn't starve the rest of the batch.
	ListRunsNeedingArchival(ctx context.Context, limit int, excluded []string) ([]api.Run, error)
	// CreateLogArchive records an archive object for runID. lineCount and
	// maxSeq are the number of logs rows (and highest seq) the archive
	// object actually covers — TrimRunLogs uses them to detect incomplete
	// coverage before ever deleting rows.
	CreateLogArchive(ctx context.Context, runID, objectKey string, sizeBytes, lineCount, maxSeq int64) error
	GetLogArchive(ctx context.Context, runID string) (*LogArchive, error)

	// Log trim (tiered log storage)
	// ListTrimCandidates returns run IDs whose logs are archived but not yet
	// trimmed, with archived_at older than cutoff, oldest first, up to limit.
	ListTrimCandidates(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
	// TrimRunLogs marks the run's archive record trimmed and deletes its logs
	// rows in one transaction. Returns rows deleted. A run with no untrimmed
	// archive record is a (0, nil) no-op — logs are never deleted unarchived.
	// Returns ErrArchiveIncomplete (and leaves everything untouched) if the
	// live logs table has more rows or a higher seq than the archive record
	// claims to cover.
	TrimRunLogs(ctx context.Context, runID string) (int64, error)
	// DeleteLogArchive removes the archive record (e.g. when its object is
	// missing) so the archiver re-archives the run on its next tick.
	DeleteLogArchive(ctx context.Context, runID string) error

	// Run retention
	// ListExpiredRuns returns IDs of terminal (Succeeded/Failed/Cancelled)
	// runs whose updated_at is older than cutoff, oldest first, up to limit.
	// excluded ids are skipped (an empty slice excludes nothing) — used to
	// skip runs currently in a failure-backoff window so a poison candidate
	// doesn't starve the rest of the batch.
	ListExpiredRuns(ctx context.Context, cutoff time.Time, limit int, excluded []string) ([]string, error)

	// ListenForNotify subscribes to a Postgres channel and calls the callback for each notification.
	// Blocks until ctx is cancelled, or returns ErrListenPoolExhausted if no listen-pool connection
	// becomes available within the internal acquire timeout.
	ListenForNotify(ctx context.Context, channel string, callback func(payload string)) error

	// PAT
	GetPATByHash(ctx context.Context, tokenHash string) (*PAT, error)
	ListPATs(ctx context.Context) ([]PAT, error)
	DeletePAT(ctx context.Context, id string) error
	TouchPAT(ctx context.Context, id string) error

	// WebhookReceivers
	UpsertWebhookReceiver(ctx context.Context, name string, spec []byte) (*WebhookReceiver, error)
	GetWebhookReceiver(ctx context.Context, name string) (*WebhookReceiver, error)
	ListWebhookReceivers(ctx context.Context) ([]WebhookReceiver, error)
	DeleteWebhookReceiver(ctx context.Context, name string) error

	// Vars
	// UpsertVars stores a Vars manifest by name, replacing any previous
	// version, and returns the name.
	UpsertVars(ctx context.Context, name string, specJSON []byte) (string, error)
	// ListVars returns every Vars manifest, sorted by name so the merge order
	// in buildClaimResponse is deterministic.
	ListVars(ctx context.Context) ([]VarsRecord, error)
	// DeleteVars removes a Vars manifest. Deleting one that does not exist is
	// not an error - AppSource's delete path must be idempotent.
	DeleteVars(ctx context.Context, name string) error

	// AgentVolume definitions
	// UpsertAgentVolume stores an AgentVolume spec by name, replacing any previous one.
	UpsertAgentVolume(ctx context.Context, name string, specJSON []byte) error
	// ListAgentVolumes returns every AgentVolume, sorted by name.
	ListAgentVolumes(ctx context.Context) ([]AgentVolumeRecord, error)
	// GetAgentVolume returns one AgentVolume, or (nil, nil) when absent.
	GetAgentVolume(ctx context.Context, name string) (*AgentVolumeRecord, error)
	// DeleteAgentVolume removes an AgentVolume. Deleting an absent one is not an error.
	DeleteAgentVolume(ctx context.Context, name string) error

	// PodTemplate definitions
	// UpsertPodTemplate stores a PodTemplate spec by name, replacing any previous one.
	UpsertPodTemplate(ctx context.Context, name string, specJSON []byte) error
	// ListPodTemplates returns every PodTemplate, sorted by name.
	ListPodTemplates(ctx context.Context) ([]PodTemplateRecord, error)
	// GetPodTemplate returns one PodTemplate, or (nil, nil) when absent.
	GetPodTemplate(ctx context.Context, name string) (*PodTemplateRecord, error)
	// DeletePodTemplate removes a PodTemplate. Deleting an absent one is not an error.
	DeletePodTemplate(ctx context.Context, name string) error
	// CountJobsUsingPodTemplate returns how many stored jobs reference the named PodTemplate.
	CountJobsUsingPodTemplate(ctx context.Context, name string) (int, error)

	// Secrets
	UpsertSecret(ctx context.Context, name string, encryptedDEK, ciphertext []byte) (*StoredSecret, error)
	GetSecret(ctx context.Context, name string) (*StoredSecret, error)
	ListSecrets(ctx context.Context) ([]SecretMeta, error)
	DeleteSecret(ctx context.Context, name string) error

	// OIDCState
	// CreateOIDCState saves the state of a web login with the SHA-256 (hex) of
	// the browser-binding nonce and the PKCE verifier of the login.
	CreateOIDCState(ctx context.Context, state, redirectTo, bindingHash, pkceVerifier string, expiresAt time.Time) (*OIDCState, error)
	// CreateCLIOIDCState saves the state of a CLI browser login: the loopback
	// redirect and PKCE challenge travel with it to the callback, and
	// confirmHash (SHA-256 of the browser-bound nonce) gates the continue step.
	CreateCLIOIDCState(ctx context.Context, state, cliRedirect, cliChallenge, confirmHash, pkceVerifier string, expiresAt time.Time) (*OIDCState, error)
	// GetCLIOIDCState reads a CLI state by value without consuming it. It
	// returns nil, nil when the state is unknown, expired or not a CLI state.
	GetCLIOIDCState(ctx context.Context, state string) (*OIDCState, error)
	// SetCLIOIDCStateCallbackHash records the SHA-256 (hex) of the nonce the
	// confirmation step set as a cookie; the IdP callback must present it. It
	// fails with ErrCLIStateNotFound when the state is unknown, expired or not a
	// CLI state.
	SetCLIOIDCStateCallbackHash(ctx context.Context, state, hash string) error
	GetAndDeleteOIDCState(ctx context.Context, state string) (*OIDCState, error)
	DeleteExpiredOIDCStates(ctx context.Context) error
	// CreateCLILoginCode stores a one-time CLI login code (by hash) and drops
	// expired rows. SetCLILoginCodePayload fills the encrypted tokens once the
	// row id is known (the ciphertext is bound to it). ConsumeCLILoginCode
	// deletes and returns the row, or nil when missing or expired.
	CreateCLILoginCode(ctx context.Context, codeHash, challenge string, dek, ct []byte, expiresAt time.Time) (id string, err error)
	SetCLILoginCodePayload(ctx context.Context, id string, dek, ct []byte) error
	ConsumeCLILoginCode(ctx context.Context, codeHash string) (*CLILoginCode, error)

	// Accounts (migration 036). Get methods return nil, nil when missing.
	// UpsertHumanAccount never clears disabled_at. SyncServiceAccounts ensures
	// a row per name plus "admin", re-enables listed names and disables the
	// other service rows except "admin".
	// An existing account is updated only while its stored issuer is empty,
	// equal to issuer or listed in adopt; otherwise *ErrAccountIssuerMismatch.
	UpsertHumanAccount(ctx context.Context, sub, issuer string, adopt []string, email string, emailVerified bool, claims []string) (*Account, error)
	// RefreshHumanAccountClaims updates only the email and claims snapshot of
	// the existing human account for sub (no insert, no last_seen_at change,
	// disabled_at untouched). It returns nil, nil when there is no such account
	// or it is bound to a foreign issuer (same rule as UpsertHumanAccount).
	RefreshHumanAccountClaims(ctx context.Context, sub, issuer string, adopt []string, email string, emailVerified bool, claims []string) (*Account, error)
	GetAccount(ctx context.Context, id string) (*Account, error)
	GetHumanAccountBySub(ctx context.Context, sub string) (*Account, error)
	// GetHumanAccountByEmail prefers an enabled account, then the most recently seen.
	GetHumanAccountByEmail(ctx context.Context, email string) (*Account, error)
	SyncServiceAccounts(ctx context.Context, names []string) error
	ListAccounts(ctx context.Context) ([]Account, error)
	SetAccountDisabled(ctx context.Context, id string, disabled bool) error
	// BindLegacyHumanAccounts sets the issuer of human accounts that have none
	// and returns how many it bound. DeleteHumanAccount removes a human account
	// with its sessions and PATs (cascade); false when there is none.
	BindLegacyHumanAccounts(ctx context.Context, issuer string) (int64, error)
	DeleteHumanAccount(ctx context.Context, id string) (bool, error)
	// CountAccountSessions returns how many sessions the account holds.
	CountAccountSessions(ctx context.Context, accountID string) (int, error)
	// ForeignIssuerHumanAccounts groups the human accounts bound to an issuer
	// that is non-empty, differs from issuer and is not in adopt: the accounts
	// a login at issuer refuses. Largest group first.
	ForeignIssuerHumanAccounts(ctx context.Context, issuer string, adopt []string) ([]IssuerAccountCount, error)
	CreatePAT(ctx context.Context, in NewPAT) (*PAT, error)
	ListPATsByAccount(ctx context.Context, accountID string) ([]PAT, error)
	// CountPATsByAccount returns the PAT count per account id (absent = 0).
	CountPATsByAccount(ctx context.Context) (map[string]int, error)
	DeleteAccountPAT(ctx context.Context, id, accountID string) (bool, error)
	// Bootstrap state on the controller_settings singleton row.
	// ClaimInitialToken stores hash only if none is stored and bootstrap is not
	// done. ConsumeInitialToken atomically matches hash, marks bootstrap done
	// and clears the stored hash.
	GetBootstrapState(ctx context.Context) (BootstrapState, error)
	ClaimInitialToken(ctx context.Context, hash string) (stored bool, err error)
	ConsumeInitialToken(ctx context.Context, hash string) (ok bool, err error)
	SetAdminEnabledUntil(ctx context.Context, t time.Time) error

	// Sessions
	CreateSession(ctx context.Context, accountID, tokenHash, sub, email, role string, claims []string, refreshDEK, refreshCT []byte, expiresAt, absoluteExpiresAt, lastVerifiedAt time.Time, hostCookie bool) (*Session, error)
	GetSessionByHash(ctx context.Context, tokenHash string) (*Session, error)
	UpdateSessionExpiry(ctx context.Context, id string, refreshDEK, refreshCT []byte, expiresAt time.Time) error
	// ClaimSessionRefresh, CompleteSessionRefresh and DeleteExpiredSessions implement the
	// single-flight IdP refresh and the session sweep; see their Postgres docs.
	ClaimSessionRefresh(ctx context.Context, id string, now time.Time, recheckAfter, window, retryAfter time.Duration) (*Session, bool, error)
	CompleteSessionRefresh(ctx context.Context, id string, refreshDEK, refreshCT []byte, now time.Time, window time.Duration) error
	DeleteExpiredSessions(ctx context.Context, now time.Time, window time.Duration) (int64, error)
	UpdateSessionClaims(ctx context.Context, id string, claims []string) error
	// LatestSessionClaims returns the claim snapshot of the newest session of user (matched as sub or
	// email) that has one; found is false when there is none.
	LatestSessionClaims(ctx context.Context, user string) (claims []string, found bool, err error)
	DeleteSession(ctx context.Context, id string) error
	TouchSession(ctx context.Context, id string, now time.Time, window time.Duration) error

	// GitCredentials
	// UpsertGitCredential creates or replaces the credential named gc.Name.
	// ID, CreatedAt and UpdatedAt are ignored.
	UpsertGitCredential(ctx context.Context, gc GitCredential) error
	// GetGitCredential returns the named credential, or (nil, nil) when absent.
	GetGitCredential(ctx context.Context, name string) (*GitCredential, error)
	GetGitCredentialByHost(ctx context.Context, host string) (*GitCredential, error)
	ListGitCredentials(ctx context.Context) ([]GitCredential, error)
	DeleteGitCredential(ctx context.Context, name string) error

	// AppSources
	UpsertAppSource(ctx context.Context, name string, spec []byte) (*AppSource, error)
	GetAppSource(ctx context.Context, name string) (*AppSource, error)
	ListAppSources(ctx context.Context) ([]AppSource, error)
	DeleteAppSource(ctx context.Context, name string) error
	UpdateAppSourceSyncState(ctx context.Context, name, lastCommit string, syncedAt time.Time, managed []ResourceRef) error
	ResetAppSourceCommit(ctx context.Context, name string) error
	SetAppSourceSyncStatus(ctx context.Context, name, status, lastError string) error
	// FindManagingAppSource returns the AppSource whose managed_resources
	// contains {kind,name}, or nil when the resource is not managed by any
	// AppSource. Exact match only (Job names are qualified).
	FindManagingAppSource(ctx context.Context, kind, name string) (*AppSource, error)
	// ResetStuckSyncingAppSources resets AppSources stuck in sync_status='Syncing'
	// whose updated_at is older than olderThan to a retryable state (clears
	// last_commit so the next reconcile tick re-syncs), returning the count reset.
	ResetStuckSyncingAppSources(ctx context.Context, olderThan time.Duration) (int, error)

	// Git resolver helpers
	ListPendingRuns(ctx context.Context, limit int, excluded []string) ([]PendingRun, error)
	// UpdateRunSpec replaces a Pending run's spec and recomputes its required_caps
	// from the new spec in the same write (the resolver can change what it needs).
	UpdateRunSpec(ctx context.Context, runID string, specJSON []byte) error

	// Schedules
	UpsertSchedule(ctx context.Context, name, cron, jobName string, params map[string]string) (*Schedule, error)
	GetSchedule(ctx context.Context, name string) (*Schedule, error)
	ListSchedules(ctx context.Context) ([]Schedule, error)
	DeleteSchedule(ctx context.Context, name string) error
	UpdateScheduleLastFiredAt(ctx context.Context, name string, firedAt time.Time) error

	// Approvals
	// CreatePendingApproval inserts a new approval gate in Pending status.
	// Idempotent: if a row with the same (run_id, step_index) already exists, it is left untouched.
	CreatePendingApproval(ctx context.Context, runID string, stepIndex int, stepName, message string, timeoutAt *time.Time) error
	// DecideApproval conditionally updates an approval from Pending to the given status (first-writer-wins).
	// Returns true if a row was changed, false if the gate was already decided.
	DecideApproval(ctx context.Context, runID string, stepIndex int, status, decidedBy, comment string) (bool, error)
	// GetApproval returns the approval gate for the given run and step.
	GetApproval(ctx context.Context, runID string, stepIndex int) (api.RunApproval, error)
	// ListRunApprovals returns all approval gates for the given run, ordered by step_index.
	ListRunApprovals(ctx context.Context, runID string) ([]api.RunApproval, error)
	// MarkExpiredApprovalsTimedOut marks all Pending approvals whose timeout has
	// passed as TimedOut (system-decided). Returns the number of rows updated.
	MarkExpiredApprovalsTimedOut(ctx context.Context) (int, error)

	// Audit
	// InsertAuditLog records a single state-changing API operation.
	InsertAuditLog(ctx context.Context, e AuditEntry) error
	// ListAuditLogs returns audit log entries newest-first, with limit/offset pagination.
	ListAuditLogs(ctx context.Context, limit, offset int) ([]api.AuditLog, error)
	// DeleteAuditLogsOlderThan deletes audit log rows with occurred_at before the given time.
	// Returns the number of rows deleted.
	DeleteAuditLogsOlderThan(ctx context.Context, before time.Time) (int, error)

	// Connectivity
	// Ping checks connectivity to the database.
	Ping(ctx context.Context) error

	Close()
}

// OIDCState holds the CSRF-protection state for an OIDC flow.
type OIDCState struct {
	ID         string
	State      string
	RedirectTo string
	// CLIRedirect and CLIChallenge are set for a CLI browser login (empty for
	// the web login): the loopback URL to hand the code to and the S256 PKCE
	// challenge it is bound to.
	CLIRedirect  string
	CLIChallenge string
	// CLIConfirmHash is the SHA-256 (hex) of the nonce the start page set as a
	// cookie; the continue step must present the matching cookie.
	CLIConfirmHash string
	// CLICallbackHash is the SHA-256 (hex) of the nonce the confirmation step
	// set as a cookie; the IdP callback must present it. Empty until confirmed.
	CLICallbackHash string
	// WebBindingHash is the SHA-256 (hex) of the nonce the web login set as a
	// cookie in the starting browser; the callback must present it. Empty for a
	// CLI login (and for a state written by a controller that predates it).
	WebBindingHash string
	// PKCEVerifier is the PKCE code verifier for the controller-to-IdP leg (web
	// and CLI browser login), sent to the IdP when the code is exchanged. Empty
	// for a state written before PKCE was added.
	PKCEVerifier string
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// CLILoginCode is a redeemed one-time CLI login code: the PKCE challenge it is
// bound to and the envelope-encrypted tokens.
type CLILoginCode struct {
	ID        string
	Challenge string
	DEK, CT   []byte
}

// Session holds a browser session.
type Session struct {
	ID        string
	TokenHash string
	Sub       string
	Email     string
	Role      string
	// AccountID is the owning account (accounts.id); empty for sessions
	// created before migration 036.
	AccountID string
	// Claims is the OIDC claim snapshot taken at login; nil means NULL (a pre-upgrade, role-only session).
	Claims          []string
	RefreshTokenDEK []byte // envelope-encrypted OIDC refresh token
	RefreshTokenCT  []byte
	// ExpiresAt is the idle expiry: it slides forward with activity (TouchSession).
	ExpiresAt time.Time
	// AbsoluteExpiresAt is the deadline no refresh can extend (login time plus
	// oidc.sessionMaxLifetime).
	AbsoluteExpiresAt time.Time
	// LastVerifiedAt is when the IdP last vouched for the session: login, or the
	// last successful refresh. The session is never valid past it plus 24h.
	LastVerifiedAt time.Time
	LastUsedAt     *time.Time
	CreatedAt      time.Time
	// HostCookie is true when the session was issued under the __Host- cookie name; a legacy-named cookie is then not accepted for it.
	HostCookie bool
}

// ClaimedRun holds a Run that has been claimed by an agent.
type ClaimedRun struct {
	api.Run
	Spec []byte
	// Durable is true when the claiming agent advertises the durable
	// capability and has a takeover group; the run is then journaled.
	Durable bool
}

// RunPodBinding is the Kubernetes Pod (by name and UID) a run's row in
// run_pod_bindings currently names as its executor. See
// Store.UpsertRunPodBinding / Store.GetRunPodBinding.
type RunPodBinding struct {
	PodName string
	PodUID  string
}

// QueuedRunRef identifies a Queued run and the agent labels it requires, so the
// queued-run reaper can report why it could not be claimed.
type QueuedRunRef struct {
	ID            string
	AgentSelector []string
}

// StuckRunRef identifies a Running run the stuck-run reaper may fail, and WHY it
// matched. AgentMissing means the claiming agent has no row in agents at all —
// which is not, on its own, evidence that the agent is dead: the row can be removed
// by a duplicate-ID sibling's deregistration or an operator DELETE while the agent
// is healthy and heartbeating, and an absent row carries no timestamp to age. A
// false AgentMissing means the agent's row exists and its last_seen_at is older
// than staleAfter, which IS measured silence.
type StuckRunRef struct {
	ID           string
	AgentMissing bool
}

// PendingCursor is a keyset position in the Pending queue, ordered by
// (created_at, id). Used by TransitionPendingToQueuedFrom to sweep the whole
// Pending set across ticks instead of re-examining a fixed head window.
type PendingCursor struct {
	CreatedAt time.Time
	ID        string
}
