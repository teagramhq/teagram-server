package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// AccountErasure is one account erasure as the node-local journal holds it. It
// names no one: only the id, the time and the order.
type AccountErasure struct {
	// Seq is the database sequence number, the record's identity.
	Seq    int64
	UserID int64
	// DeletedAt is the original deletion time, at microsecond precision.
	DeletedAt time.Time
}

// AccountErasureRow is an erasure in the database outbox.
type AccountErasureRow struct {
	AccountErasure

	// Flushed reports that the journal holds the record.
	Flushed bool
}

// AccountErasures returns every outbox record in sequence order.
func (s *Store) AccountErasures(ctx context.Context) ([]AccountErasureRow, error) {
	rows, err := s.q.AccountErasures(ctx)
	if err != nil {
		return nil, fmt.Errorf("list account erasures: %w", err)
	}
	erasures := make([]AccountErasureRow, len(rows))
	for i, row := range rows {
		erasures[i] = AccountErasureRow{
			Seq:       row.Seq,
			UserID:    row.UserID,
			DeletedAt: row.DeletedAt.Time.UTC(),
			Flushed:   row.Flushed,
		}
	}
	return erasures, nil
}

// PendingAccountErasures returns the records not yet marked flushed, in
// sequence order.
func (s *Store) PendingAccountErasures(ctx context.Context) ([]AccountErasure, error) {
	rows, err := s.q.PendingAccountErasures(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending account erasures: %w", err)
	}
	erasures := make([]AccountErasure, len(rows))
	for i, row := range rows {
		erasures[i] = AccountErasure{Seq: row.Seq, UserID: row.UserID, DeletedAt: row.DeletedAt.Time.UTC()}
	}
	return erasures, nil
}

// MarkAccountErasureFlushed records that the journal holds seq.
func (s *Store) MarkAccountErasureFlushed(ctx context.Context, seq int64) error {
	if err := s.q.MarkAccountErasureFlushed(ctx, seq); err != nil {
		return fmt.Errorf("mark account erasure %d flushed: %w", seq, err)
	}
	return nil
}

// AdvanceAccountErasureSequences moves the outbox and user id sequences past
// what the journal has already used. Neither moves backwards.
func (s *Store) AdvanceAccountErasureSequences(ctx context.Context, seq, userID int64) error {
	if err := s.q.AdvanceAccountErasureSequence(ctx, seq); err != nil {
		return fmt.Errorf("advance erasure sequence past %d: %w", seq, err)
	}
	if err := s.q.AdvanceUserIDSequence(ctx, userID); err != nil {
		return fmt.Errorf("advance user id sequence past %d: %w", userID, err)
	}
	return nil
}

// AccountErasureState returns the database heartbeat and when a restore was
// last detected. Both are zero on a database that never recorded them.
func (s *Store) AccountErasureState(ctx context.Context) (beat int64, lastRestoreAt time.Time, err error) {
	row, err := s.q.AccountErasureState(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("read erasure state: %w", err)
	}
	if row.LastRestoreAt.Valid {
		lastRestoreAt = row.LastRestoreAt.Time
	}
	return row.Beat, lastRestoreAt, nil
}

// RaiseAccountErasureBeat lifts the database heartbeat to beat.
func (s *Store) RaiseAccountErasureBeat(ctx context.Context, beat int64) error {
	if err := s.q.RaiseAccountErasureBeat(ctx, beat); err != nil {
		return fmt.Errorf("raise erasure heartbeat: %w", err)
	}
	return nil
}

// AdvanceAccountErasureBeat adds one to the database heartbeat and returns it.
func (s *Store) AdvanceAccountErasureBeat(ctx context.Context) (int64, error) {
	beat, err := s.q.AdvanceAccountErasureBeat(ctx)
	if err != nil {
		return 0, fmt.Errorf("advance erasure heartbeat: %w", err)
	}
	return beat, nil
}

// RecordAccountErasureRestore stamps a detected restore with database time.
func (s *Store) RecordAccountErasureRestore(ctx context.Context) error {
	if err := s.q.RecordAccountErasureRestore(ctx); err != nil {
		return fmt.Errorf("record restore time: %w", err)
	}
	return nil
}

// SQLiteFile is the database file of a SQLite store, and empty for Postgres.
func (s *Store) SQLiteFile() string { return s.sqliteFile }
