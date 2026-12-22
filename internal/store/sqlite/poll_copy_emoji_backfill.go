package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type pollCopyEmojiIDsBackfillSource struct {
	kind        int64
	table       string
	scopeColumn string
}

var pollCopyEmojiIDsBackfillSources = []pollCopyEmojiIDsBackfillSource{
	{kind: 2, table: "poll_message_copies", scopeColumn: "owner_id"},
	{kind: 3, table: "channel_poll_messages", scopeColumn: "channel_id"},
}

// backfillCustomEmojiPollCopyIDs fills baseline arrays once. Its progress keeps
// empty copy IDs written after the upgrade from being repopulated on reopen.
func backfillCustomEmojiPollCopyIDs(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'table' AND name = '_sqlite_poll_copy_emoji_ids_backfill'
		)
	`).Scan(&exists); err != nil {
		return fmt.Errorf("sqlite: detect poll-copy emoji ID backfill: %w", err)
	}
	if !exists {
		return nil
	}

	for _, source := range pollCopyEmojiIDsBackfillSources {
		if err := backfillCustomEmojiPollCopyIDsSource(ctx, db, source); err != nil {
			return fmt.Errorf("sqlite: backfill poll-copy emoji IDs for source %d: %w", source.kind, err)
		}
	}
	return nil
}

func backfillCustomEmojiPollCopyIDsSource(ctx context.Context, db *sql.DB, source pollCopyEmojiIDsBackfillSource) error {
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin batch: %w", err)
		}

		var lastScopeID, lastLocalID, highScopeID, highLocalID sql.NullInt64
		var complete int
		if err := tx.QueryRowContext(ctx, `
			SELECT last_scope_id, last_local_id, high_scope_id, high_local_id, complete
			FROM _sqlite_poll_copy_emoji_ids_backfill WHERE copy_kind = ?
		`, source.kind).Scan(&lastScopeID, &lastLocalID, &highScopeID, &highLocalID, &complete); err != nil {
			return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("read progress: %w", err))
		}
		if complete != 0 {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit completed batch state: %w", err)
			}
			return nil
		}

		if !highScopeID.Valid || !highLocalID.Valid {
			// #nosec G201 -- identifiers are selected only from the fixed source definitions above.
			query := fmt.Sprintf(`SELECT %s, local_id FROM %s ORDER BY %s DESC, local_id DESC LIMIT 1`,
				source.scopeColumn, source.table, source.scopeColumn)
			err := tx.QueryRowContext(ctx, query).Scan(&highScopeID, &highLocalID)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE _sqlite_poll_copy_emoji_ids_backfill SET complete = 1 WHERE copy_kind = ?
				`, source.kind); err != nil {
					return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("mark empty source complete: %w", err))
				}
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("commit empty source: %w", err)
				}
				return nil
			}
			if err != nil {
				return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("read high-water mark: %w", err))
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE _sqlite_poll_copy_emoji_ids_backfill
				SET high_scope_id = ?, high_local_id = ? WHERE copy_kind = ?
			`, highScopeID.Int64, highLocalID.Int64, source.kind); err != nil {
				return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("save high-water mark: %w", err))
			}
		}

		endScopeID, endLocalID := highScopeID.Int64, highLocalID.Int64
		var completeBatch bool
		// #nosec G201 -- identifiers are selected only from the fixed source definitions above.
		keyQuery := fmt.Sprintf(`
			SELECT source.%s, source.local_id FROM %s AS source
			WHERE %s ORDER BY source.%s, source.local_id LIMIT 1 OFFSET ?
		`, source.scopeColumn, source.table,
			pollCopyEmojiIDsRangePredicate(source, "source", lastScopeID.Valid),
			source.scopeColumn)
		keyArgs := pollCopyEmojiIDsRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID)
		keyArgs = append(keyArgs, customEmojiBackfillBatchSize-1)
		err = tx.QueryRowContext(ctx, keyQuery, keyArgs...).Scan(&endScopeID, &endLocalID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			completeBatch = true
		case err != nil:
			return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("read batch boundary: %w", err))
		default:
			completeBatch = endScopeID == highScopeID.Int64 && endLocalID == highLocalID.Int64
		}

		// #nosec G201 -- identifiers are selected only from the fixed source definitions above.
		updateQuery := fmt.Sprintf(`
			UPDATE %s AS copy
			SET custom_emoji_document_ids = (
				SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = copy.poll_id
			)
			WHERE (copy.%s, copy.local_id) IN (
				SELECT source.%s, source.local_id FROM %s AS source
				WHERE %s ORDER BY source.%s, source.local_id LIMIT ?
			)
			AND CASE WHEN json_valid(copy.custom_emoji_document_ids) THEN
				CASE WHEN json_type(copy.custom_emoji_document_ids) = 'array'
					THEN json_array_length(copy.custom_emoji_document_ids) = 0 ELSE 0 END
			ELSE 0 END
		`, source.table, source.scopeColumn, source.scopeColumn, source.table,
			pollCopyEmojiIDsRangePredicate(source, "source", lastScopeID.Valid), source.scopeColumn)
		updateArgs := pollCopyEmojiIDsRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID)
		updateArgs = append(updateArgs, customEmojiBackfillBatchSize)
		if _, err := tx.ExecContext(ctx, updateQuery, updateArgs...); err != nil {
			return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("update %s: %w", source.table, err))
		}

		completeFlag := 0
		if completeBatch {
			completeFlag = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _sqlite_poll_copy_emoji_ids_backfill
			SET last_scope_id = ?, last_local_id = ?, complete = ? WHERE copy_kind = ?
		`, endScopeID, endLocalID, completeFlag, source.kind); err != nil {
			return rollbackSQLiteBackfillBatch(tx, fmt.Errorf("save batch progress: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit batch: %w", err)
		}
		if completeBatch {
			return nil
		}
	}
}

func pollCopyEmojiIDsRangePredicate(source pollCopyEmojiIDsBackfillSource, alias string, hasCursor bool) string {
	if hasCursor {
		return fmt.Sprintf("(%s.%s, %s.local_id) > (?, ?) AND (%s.%s, %s.local_id) <= (?, ?)",
			alias, source.scopeColumn, alias, alias, source.scopeColumn, alias)
	}
	return fmt.Sprintf("(%s.%s, %s.local_id) <= (?, ?)", alias, source.scopeColumn, alias)
}

func pollCopyEmojiIDsRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID sql.NullInt64) []any {
	args := make([]any, 0, 4)
	if lastScopeID.Valid {
		args = append(args, lastScopeID.Int64, lastLocalID.Int64)
	}
	return append(args, highScopeID.Int64, highLocalID.Int64)
}
