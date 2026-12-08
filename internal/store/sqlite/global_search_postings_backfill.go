package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const globalSearchPostingsBackfillBatchSize = 500

type globalSearchPostingsBackfillSource struct {
	kind             int64
	table            string
	highWaterSQL     string
	batchBoundarySQL string
	deleteSQL        string
	insertSQL        string
}

var globalSearchPostingsBackfillSources = []globalSearchPostingsBackfillSource{
	{
		kind:         0,
		table:        "messages",
		highWaterSQL: `SELECT MAX(rowid) FROM messages`,
		batchBoundarySQL: `
			SELECT rowid FROM messages
			WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT 1 OFFSET ?
		`,
		deleteSQL: `
			DELETE FROM _sqlite_message_search_postings
			WHERE (owner_id, local_id) IN (
				SELECT owner_id, local_id FROM messages
				WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?
			)
		`,
		insertSQL: `
			INSERT OR IGNORE INTO _sqlite_message_search_postings (owner_id, local_id, lexeme)
			SELECT batch.owner_id, batch.local_id, CAST(term.value AS TEXT)
			FROM (
				SELECT rowid, owner_id, local_id, message
				FROM messages WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?
			) AS batch
			JOIN json_each(sqlite_search_terms_json(batch.message)) AS term
		`,
	},
	{
		kind:         1,
		table:        "channel_messages",
		highWaterSQL: `SELECT MAX(rowid) FROM channel_messages`,
		batchBoundarySQL: `
			SELECT rowid FROM channel_messages
			WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT 1 OFFSET ?
		`,
		deleteSQL: `
			DELETE FROM _sqlite_channel_message_search_postings
			WHERE (channel_id, local_id) IN (
				SELECT channel_id, local_id FROM channel_messages
				WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?
			)
		`,
		insertSQL: `
			INSERT OR IGNORE INTO _sqlite_channel_message_search_postings (channel_id, local_id, lexeme)
			SELECT batch.channel_id, batch.local_id, CAST(term.value AS TEXT)
			FROM (
				SELECT rowid, channel_id, local_id, message
				FROM channel_messages WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?
			) AS batch
			JOIN json_each(sqlite_search_terms_json(batch.message)) AS term
		`,
	},
}

func backfillGlobalSearchPostings(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'table' AND name = '_sqlite_global_search_postings_backfill'
		)
	`).Scan(&exists); err != nil {
		return fmt.Errorf("detect global search postings backfill: %w", err)
	}
	if !exists {
		return nil
	}
	for _, source := range globalSearchPostingsBackfillSources {
		if err := backfillGlobalSearchPostingsSource(ctx, db, source); err != nil {
			return fmt.Errorf("backfill global search postings for %s: %w", source.table, err)
		}
	}
	return nil
}

func backfillGlobalSearchPostingsSource(ctx context.Context, db *sql.DB, source globalSearchPostingsBackfillSource) error {
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin batch: %w", err)
		}

		var lastRowID int64
		var highRowID sql.NullInt64
		var complete int
		if err := tx.QueryRowContext(ctx, `
			SELECT last_rowid, high_rowid, complete
			FROM _sqlite_global_search_postings_backfill WHERE source_kind = ?
		`, source.kind).Scan(&lastRowID, &highRowID, &complete); err != nil {
			return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("read progress: %w", err))
		}
		if complete != 0 {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit completed batch state: %w", err)
			}
			return nil
		}

		if !highRowID.Valid {
			if err := tx.QueryRowContext(ctx, source.highWaterSQL).Scan(&highRowID); err != nil {
				return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("read high-water mark: %w", err))
			}
			if !highRowID.Valid {
				if _, err := tx.ExecContext(ctx, `
					UPDATE _sqlite_global_search_postings_backfill SET complete = 1 WHERE source_kind = ?
				`, source.kind); err != nil {
					return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("mark empty source complete: %w", err))
				}
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("commit empty source: %w", err)
				}
				return nil
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE _sqlite_global_search_postings_backfill SET high_rowid = ? WHERE source_kind = ?
			`, highRowID.Int64, source.kind); err != nil {
				return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("save high-water mark: %w", err))
			}
		}

		endRowID := highRowID.Int64
		var completeBatch bool
		err = tx.QueryRowContext(ctx, source.batchBoundarySQL, lastRowID, highRowID.Int64, globalSearchPostingsBackfillBatchSize-1).Scan(&endRowID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			completeBatch = true
		case err != nil:
			return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("read batch boundary: %w", err))
		default:
			completeBatch = endRowID == highRowID.Int64
		}

		if _, err := tx.ExecContext(ctx, source.deleteSQL, lastRowID, endRowID, globalSearchPostingsBackfillBatchSize); err != nil {
			return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("clear batch postings: %w", err))
		}
		if _, err := tx.ExecContext(ctx, source.insertSQL, lastRowID, endRowID, globalSearchPostingsBackfillBatchSize); err != nil {
			return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("insert batch postings: %w", err))
		}
		completeFlag := 0
		if completeBatch {
			completeFlag = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _sqlite_global_search_postings_backfill
			SET last_rowid = ?, complete = ? WHERE source_kind = ?
		`, endRowID, completeFlag, source.kind); err != nil {
			return rollbackGlobalSearchPostingsBatch(tx, fmt.Errorf("save batch progress: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit batch: %w", err)
		}
		if completeBatch {
			return nil
		}
	}
}

func rollbackGlobalSearchPostingsBatch(tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback())
}
