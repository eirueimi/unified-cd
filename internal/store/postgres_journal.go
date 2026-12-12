package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eirueimi/unified-cd/internal/api"
	"github.com/eirueimi/unified-cd/internal/dsl"
	"github.com/jackc/pgx/v5"
)

// JournalEntry is one row of a durable run's journal (run_journal).
type JournalEntry struct {
	Seq     int64
	Key     string
	Kind    string
	Payload []byte
}

var (
	// ErrJournalSeq is returned when an appended entry's seq is not last+1.
	ErrJournalSeq = errors.New("journal seq is not last+1")
	// ErrJournalConflict is returned when an entry's key already exists with a
	// different payload.
	ErrJournalConflict = errors.New("journal key exists with a different payload")
	// ErrJournalEpoch is returned when the caller's claim epoch is not the run's.
	ErrJournalEpoch = errors.New("claim epoch mismatch")
	// ErrRequeueAfterPodReady is returned by RequeueClaimedRun when the run's
	// journal records its pod as ready: steps may have run, so a requeue
	// would run them again (Ruling T4c).
	ErrRequeueAfterPodReady = errors.New("the run's pod was journaled as ready; it can no longer be requeued")
)

// AppendRunJournal appends entries to the run's journal in one transaction
// (all or nothing). The run row is locked FOR UPDATE, which serializes
// concurrent writers and finalization. A non-Running run returns
// ErrRunFinalized; a stale epoch returns ErrJournalEpoch. An entry whose key
// already exists with an identical payload is skipped (idempotent retry); with
// a different payload it is ErrJournalConflict. Any other entry must have
// seq == last+1 (last is -1 for an empty journal) or ErrJournalSeq.
func (p *Postgres) AppendRunJournal(ctx context.Context, runID string, epoch int, entries []JournalEntry) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("append run journal: %w", err)
	}
	defer tx.Rollback(ctx)

	var curEpoch int
	var status string
	err = tx.QueryRow(ctx, `SELECT claim_epoch, status FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&curEpoch, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunNotFoundError(runID)
	}
	if err != nil {
		return fmt.Errorf("append run journal: %w", err)
	}
	if status != "Running" {
		return ErrRunFinalized
	}
	if curEpoch != epoch {
		return ErrJournalEpoch
	}

	var last int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), -1) FROM run_journal WHERE run_id = $1`, runID).Scan(&last); err != nil {
		return fmt.Errorf("append run journal: %w", err)
	}
	for _, e := range entries {
		var same bool
		err := tx.QueryRow(ctx,
			`SELECT payload = $3::jsonb FROM run_journal WHERE run_id = $1 AND key = $2`,
			runID, e.Key, string(e.Payload)).Scan(&same)
		switch {
		case err == nil:
			if !same {
				return ErrJournalConflict
			}
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("append run journal: %w", err)
		}
		if e.Seq != last+1 {
			return ErrJournalSeq
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO run_journal (run_id, seq, key, kind, payload) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			runID, e.Seq, e.Key, e.Kind, string(e.Payload)); err != nil {
			return fmt.Errorf("append run journal: %w", err)
		}
		last = e.Seq
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("append run journal: %w", err)
	}
	return nil
}

// GetRunJournal returns the run's claim epoch and its journal ordered by seq.
// A missing run is ErrRunNotFound; a run whose journal was deleted at
// finalization yields no entries.
func (p *Postgres) GetRunJournal(ctx context.Context, runID string) (int, []JournalEntry, error) {
	var epoch int
	err := p.pool.QueryRow(ctx, `SELECT claim_epoch FROM runs WHERE id = $1`, runID).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, RunNotFoundError(runID)
	}
	if err != nil {
		return 0, nil, fmt.Errorf("get run journal: %w", err)
	}
	rows, err := p.pool.Query(ctx,
		`SELECT seq, key, kind, payload FROM run_journal WHERE run_id = $1 ORDER BY seq`, runID)
	if err != nil {
		return 0, nil, fmt.Errorf("get run journal: %w", err)
	}
	defer rows.Close()
	var out []JournalEntry
	for rows.Next() {
		var e JournalEntry
		if err := rows.Scan(&e.Seq, &e.Key, &e.Kind, &e.Payload); err != nil {
			return 0, nil, fmt.Errorf("get run journal: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("get run journal: %w", err)
	}
	return epoch, out, nil
}

// SetAgentTakeoverGroup stores the agent's takeover group (cluster, namespace
// and agentName; see the durable-runs design, section 9). An empty group
// stores NULL, which makes the agent's claims non-durable. An unknown agent is
// a no-op.
func (p *Postgres) SetAgentTakeoverGroup(ctx context.Context, agentID, group string) error {
	var g *string
	if group != "" {
		g = &group
	}
	if _, err := p.pool.Exec(ctx, `UPDATE agents SET takeover_group = $2 WHERE id = $1`, agentID, g); err != nil {
		return fmt.Errorf("set agent takeover group: %w", err)
	}
	return nil
}

// GetAgentTakeoverGroup returns the agent's stored takeover group, or "" when
// the agent has none or does not exist.
func (p *Postgres) GetAgentTakeoverGroup(ctx context.Context, agentID string) (string, error) {
	var g *string
	err := p.pool.QueryRow(ctx, `SELECT takeover_group FROM agents WHERE id = $1`, agentID).Scan(&g)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && g == nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get agent takeover group: %w", err)
	}
	return *g, nil
}

// OrphanedRunRef identifies a durable run awaiting takeover.
type OrphanedRunRef struct {
	ID            string
	Detached      bool
	TakeoverAfter time.Time
}

// ErrDuplicateChildRun is returned by CreateRun when a run with the same
// (parent run, call idempotency key) already exists.
var ErrDuplicateChildRun = errors.New("child run with this idempotency key already exists")

// MarkRunAwaitingTakeover flags a Running durable run as orphaned. The first
// mark wins; later calls keep the original timestamp. durable is false when
// the run is not a Running durable run.
func (p *Postgres) MarkRunAwaitingTakeover(ctx context.Context, runID string) (bool, error) {
	var id string
	err := p.pool.QueryRow(ctx,
		`UPDATE runs SET takeover_after = COALESCE(takeover_after, NOW())
		 WHERE id = $1 AND status = 'Running' AND durable RETURNING id`, runID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mark run awaiting takeover: %w", err)
	}
	return true, nil
}

// takeoverEligible is the claim's eligibility predicate (claimNextRun) for a
// run r and the agent row a: the agent's controller-authorized labels ($LABELS)
// must satisfy the run's selector and its capabilities must cover the run's
// required capabilities ($LEGACY is the baseline of an agent that never
// advertised any). A takeover hands the run, its journal and its secrets to
// the agent, so it must never reach further than a claim could.
const takeoverEligible = `(r.agent_selector = '{}' OR r.agent_selector <@ $LABELS::TEXT[])
		   AND r.required_caps <@ COALESCE(a.capabilities, $LEGACY::TEXT[])`

// ListOrphanedRuns lists the Running durable runs awaiting takeover that
// agentID may take over, of the given detached kind, oldest first: runs of the
// agent's takeover group that it could have claimed (agentLabels are its
// controller-authorized labels), excluding runs it owns itself.
func (p *Postgres) ListOrphanedRuns(ctx context.Context, agentID string, agentLabels []string, detached bool, limit int) ([]OrphanedRunRef, error) {
	if agentLabels == nil {
		agentLabels = []string{}
	}
	q := `SELECT r.id, r.detached, r.takeover_after FROM runs r JOIN agents a ON a.id = $1
		 WHERE r.status = 'Running' AND r.durable AND r.takeover_after IS NOT NULL
		   AND r.takeover_group = a.takeover_group AND r.detached = $2
		   AND r.claimed_by IS DISTINCT FROM $1
		   AND ` + strings.NewReplacer("$LABELS", "$4", "$LEGACY", "$5").Replace(takeoverEligible) + `
		 ORDER BY r.takeover_after, r.id LIMIT $3`
	rows, err := p.pool.Query(ctx, q, agentID, detached, limit, agentLabels, dsl.LegacyAgentCapabilities())
	if err != nil {
		return nil, fmt.Errorf("list orphaned runs: %w", err)
	}
	defer rows.Close()
	var out []OrphanedRunRef
	for rows.Next() {
		var r OrphanedRunRef
		if err := rows.Scan(&r.ID, &r.Detached, &r.TakeoverAfter); err != nil {
			return nil, fmt.Errorf("list orphaned runs: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TakeoverRun atomically hands an awaiting run to agentID when the agent is in
// the run's takeover group, could have claimed the run (agentLabels are its
// controller-authorized labels; see takeoverEligible) and is not already its
// owner. claimed_at is deliberately left alone. ok is false when another agent
// won, the run is no longer awaiting, or the agent may not take it over.
func (p *Postgres) TakeoverRun(ctx context.Context, runID, agentID string, agentLabels []string) (int, bool, error) {
	if agentLabels == nil {
		agentLabels = []string{}
	}
	var epoch int
	q := `UPDATE runs r SET claimed_by = $2, claim_epoch = r.claim_epoch + 1, takeover_after = NULL, updated_at = NOW()
		 FROM agents a
		 WHERE r.id = $1 AND a.id = $2 AND r.status = 'Running' AND r.durable
		   AND r.takeover_after IS NOT NULL AND r.takeover_group = a.takeover_group
		   AND r.claimed_by IS DISTINCT FROM $2
		   AND ` + strings.NewReplacer("$LABELS", "$3", "$LEGACY", "$4").Replace(takeoverEligible) + `
		 RETURNING r.claim_epoch`
	err := p.pool.QueryRow(ctx, q, runID, agentID, agentLabels, dsl.LegacyAgentCapabilities()).Scan(&epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("takeover run: %w", err)
	}
	return epoch, true, nil
}

// ClearTakeoverForOwner clears takeover_after on the Running runs among runIDs
// that agentID still owns, and returns the IDs it cleared. The heartbeat calls
// it with the runs the agent reports active: an owner whose heartbeat was only
// late (a controller outage, a network partition) keeps driving its runs, so
// they must not wait for a takeover or be failed by the takeover timeout.
func (p *Postgres) ClearTakeoverForOwner(ctx context.Context, agentID string, runIDs []string) ([]string, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	rows, err := p.pool.Query(ctx,
		`UPDATE runs SET takeover_after = NULL, updated_at = NOW()
		 WHERE id::text = ANY($1::TEXT[]) AND claimed_by = $2 AND status = 'Running' AND takeover_after IS NOT NULL
		 RETURNING id`, runIDs, agentID)
	if err != nil {
		return nil, fmt.Errorf("clear takeover for owner: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("clear takeover for owner: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListExpiredTakeovers lists Running runs whose takeover wait exceeded timeout.
func (p *Postgres) ListExpiredTakeovers(ctx context.Context, timeout time.Duration) ([]string, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT id FROM runs WHERE status = 'Running'
		 AND takeover_after < NOW() - make_interval(secs => $1) ORDER BY takeover_after, id`, timeout.Seconds())
	if err != nil {
		return nil, fmt.Errorf("list expired takeovers: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list expired takeovers: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// GetLogOffsets returns the stored end offset per stream key of the run.
func (p *Postgres) GetLogOffsets(ctx context.Context, runID string) (map[string]int64, error) {
	rows, err := p.pool.Query(ctx, `SELECT stream_key, end_offset FROM run_log_offsets WHERE run_id = $1`, runID)
	if err != nil {
		return nil, fmt.Errorf("get log offsets: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var o int64
		if err := rows.Scan(&k, &o); err != nil {
			return nil, fmt.Errorf("get log offsets: %w", err)
		}
		out[k] = o
	}
	return out, rows.Err()
}

// GetSidecarLogSince returns the newest stored log timestamp per sidecar step
// index, so a taking-over agent can resume each sidecar's log stream.
func (p *Postgres) GetSidecarLogSince(ctx context.Context, runID string) (map[int]time.Time, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT step_index, MAX(ts) FROM logs WHERE run_id = $1 AND step_index >= $2 GROUP BY step_index`,
		runID, dsl.SidecarLogIndexBase)
	if err != nil {
		return nil, fmt.Errorf("get sidecar log since: %w", err)
	}
	defer rows.Close()
	out := map[int]time.Time{}
	for rows.Next() {
		var idx int
		var ts time.Time
		if err := rows.Scan(&idx, &ts); err != nil {
			return nil, fmt.Errorf("get sidecar log since: %w", err)
		}
		out[idx] = ts
	}
	return out, rows.Err()
}

// GetChildRunByIdempotencyKey returns the child run created with the
// (parent, key) idempotency key, or nil, nil when there is none.
func (p *Postgres) GetChildRunByIdempotencyKey(ctx context.Context, parentRunID, key string) (*api.Run, error) {
	var id string
	err := p.pool.QueryRow(ctx,
		`SELECT id FROM runs WHERE call_parent_run_id = $1 AND call_idempotency_key = $2`, parentRunID, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get child run by idempotency key: %w", err)
	}
	return p.GetRun(ctx, id)
}
