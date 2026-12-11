package store

import (
	"context"
	"errors"
	"fmt"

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
