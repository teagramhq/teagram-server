package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const customEmojiReferenceBackfillBatchSize = 500

type customEmojiReferenceBackfillSource struct {
	kind        int64
	table       string
	scopeColumn string
	localColumn string
	rowsSQL     string
}

var customEmojiReferenceBackfillSources = []customEmojiReferenceBackfillSource{
	{
		kind: 0, table: "messages", scopeColumn: "owner_id", localColumn: "local_id",
		rowsSQL: `SELECT owner_id AS scope_id, local_id, entities FROM messages`,
	},
	{
		kind: 1, table: "channel_messages", scopeColumn: "channel_id", localColumn: "local_id",
		rowsSQL: `SELECT channel_id AS scope_id, local_id, entities FROM channel_messages`,
	},
	{
		kind: 2, table: "poll_message_copies", scopeColumn: "owner_id", localColumn: "local_id",
		rowsSQL: `SELECT copy.owner_id AS scope_id, copy.local_id, poll.description_entities AS entities
			FROM poll_message_copies AS copy JOIN polls AS poll ON poll.id = copy.poll_id`,
	},
	{
		kind: 3, table: "channel_poll_messages", scopeColumn: "channel_id", localColumn: "local_id",
		rowsSQL: `SELECT copy.channel_id AS scope_id, copy.local_id, poll.description_entities AS entities
			FROM channel_poll_messages AS copy JOIN polls AS poll ON poll.id = copy.poll_id`,
	},
}

func backfillCustomEmojiMessageReferences(ctx context.Context, db *sql.DB) error {
	var exists, hasPollIDs bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'table' AND name = '_sqlite_custom_emoji_reference_backfill'
		), EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'view' AND name = '_sqlite_poll_emoji_ids'
		)
	`).Scan(&exists, &hasPollIDs); err != nil {
		return fmt.Errorf("sqlite: detect custom-emoji reference backfill: %w", err)
	}
	if !exists {
		return nil
	}

	for _, source := range customEmojiReferenceBackfillSources {
		fillCopyIDs := hasPollIDs && (source.kind == 2 || source.kind == 3)
		if err := backfillCustomEmojiReferenceSource(ctx, db, source, fillCopyIDs); err != nil {
			return fmt.Errorf("sqlite: backfill custom-emoji references for source %d: %w", source.kind, err)
		}
	}
	return nil
}

func backfillCustomEmojiReferenceSource(ctx context.Context, db *sql.DB, source customEmojiReferenceBackfillSource, fillCopyIDs bool) error {
	for {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin batch: %w", err)
		}

		var lastScopeID, lastLocalID, highScopeID, highLocalID sql.NullInt64
		var complete int
		if err := tx.QueryRowContext(ctx, `
			SELECT last_scope_id, last_local_id, high_scope_id, high_local_id, complete
			FROM _sqlite_custom_emoji_reference_backfill
			WHERE source_kind = ?
		`, source.kind).Scan(&lastScopeID, &lastLocalID, &highScopeID, &highLocalID, &complete); err != nil {
			return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("read progress: %w", err))
		}
		if complete != 0 {
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit completed batch state: %w", err)
			}
			return nil
		}

		if !highScopeID.Valid || !highLocalID.Valid {
			// #nosec G201 -- identifiers are selected only from the fixed source definitions above.
			query := fmt.Sprintf(`SELECT %s, %s FROM %s ORDER BY %s DESC, %s DESC LIMIT 1`,
				source.scopeColumn, source.localColumn, source.table, source.scopeColumn, source.localColumn)
			err := tx.QueryRowContext(ctx, query).Scan(&highScopeID, &highLocalID)
			if errors.Is(err, sql.ErrNoRows) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE _sqlite_custom_emoji_reference_backfill SET complete = 1 WHERE source_kind = ?
				`, source.kind); err != nil {
					return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("mark empty source complete: %w", err))
				}
				if err := tx.Commit(); err != nil {
					return fmt.Errorf("commit empty source: %w", err)
				}
				return nil
			}
			if err != nil {
				return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("read high-water mark: %w", err))
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE _sqlite_custom_emoji_reference_backfill
				SET high_scope_id = ?, high_local_id = ? WHERE source_kind = ?
			`, highScopeID.Int64, highLocalID.Int64, source.kind); err != nil {
				return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("save high-water mark: %w", err))
			}
		}

		endScopeID, endLocalID := highScopeID.Int64, highLocalID.Int64
		var completeBatch bool
		// #nosec G201 -- source rows and range predicates are fixed internal SQL fragments.
		keyQuery := fmt.Sprintf(`
			SELECT scope_id, local_id FROM (%s) AS source_rows
			WHERE %s ORDER BY scope_id, local_id LIMIT 1 OFFSET ?
		`, source.rowsSQL, customEmojiReferenceRangePredicate(lastScopeID.Valid))
		keyArgs := customEmojiReferenceRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID)
		keyArgs = append(keyArgs, customEmojiReferenceBackfillBatchSize-1)
		err = tx.QueryRowContext(ctx, keyQuery, keyArgs...).Scan(&endScopeID, &endLocalID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			completeBatch = true
		case err != nil:
			return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("read batch boundary: %w", err))
		default:
			completeBatch = endScopeID == highScopeID.Int64 && endLocalID == highLocalID.Int64
		}

		// #nosec G201 -- source rows and range predicates are fixed internal SQL fragments.
		insertQuery := fmt.Sprintf(`
			INSERT OR IGNORE INTO _sqlite_custom_emoji_message_references
				(source_kind, scope_id, local_id, entity_type, file_id)
			SELECT ?, batch.scope_id, batch.local_id,
			       CAST(json_extract(entity.value, '$.type') AS INTEGER),
			       CAST(json_extract(entity.value, '$.argument') AS INTEGER)
			FROM (
				SELECT scope_id, local_id, entities FROM (%s) AS source_rows
				WHERE %s ORDER BY scope_id, local_id LIMIT ?
			) AS batch
			JOIN json_each(
				CASE
					WHEN json_valid(batch.entities) THEN
						CASE WHEN json_type(batch.entities, '$.entities') = 'array'
						     THEN json_extract(batch.entities, '$.entities') ELSE '[]' END
					ELSE '[]'
				END
			) AS entity
			WHERE CASE WHEN entity.type = 'object' THEN
			    json_type(entity.value, '$.type') = 'integer'
			    AND json_extract(entity.value, '$.type') = 18
			    AND json_type(entity.value, '$.argument') = 'integer'
			    AND CAST(json_extract(entity.value, '$.argument') AS INTEGER) > 0
			END
		`, source.rowsSQL, customEmojiReferenceRangePredicate(lastScopeID.Valid))
		insertArgs := make([]any, 0, 6)
		insertArgs = append(insertArgs, source.kind)
		insertArgs = append(insertArgs, customEmojiReferenceRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID)...)
		insertArgs = append(insertArgs, customEmojiReferenceBackfillBatchSize)
		if _, err := tx.ExecContext(ctx, insertQuery, insertArgs...); err != nil {
			return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("insert batch references: %w", err))
		}
		if fillCopyIDs {
			// Only initialize the legacy default. Commit IDs and cursor together
			// so a restart never replays a completed batch over a later clear.
			// #nosec G201 -- identifiers and range are fixed internal SQL fragments.
			update := fmt.Sprintf(`
				UPDATE %s AS copy
				SET custom_emoji_document_ids = (
					SELECT ids FROM _sqlite_poll_emoji_ids WHERE poll_id = copy.poll_id
				)
				WHERE custom_emoji_document_ids = '[]' AND (%s, local_id) IN (
					SELECT scope_id, local_id FROM (%s) AS source_rows
					WHERE %s ORDER BY scope_id, local_id LIMIT ?
				)
			`, source.table, source.scopeColumn, source.rowsSQL, customEmojiReferenceRangePredicate(lastScopeID.Valid))
			if _, err := tx.ExecContext(ctx, update, insertArgs[1:]...); err != nil {
				return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("fill poll copy IDs: %w", err))
			}
		}
		completeFlag := 0
		if completeBatch {
			completeFlag = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE _sqlite_custom_emoji_reference_backfill
			SET last_scope_id = ?, last_local_id = ?, complete = ?
			WHERE source_kind = ?
		`, endScopeID, endLocalID, completeFlag, source.kind); err != nil {
			return rollbackCustomEmojiReferenceBatch(tx, fmt.Errorf("save batch progress: %w", err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit batch: %w", err)
		}
		if completeBatch {
			return nil
		}
	}
}

func customEmojiReferenceRangePredicate(hasCursor bool) string {
	if hasCursor {
		return `(scope_id, local_id) > (?, ?) AND (scope_id, local_id) <= (?, ?)`
	}
	return `(scope_id, local_id) <= (?, ?)`
}

func customEmojiReferenceRangeArgs(lastScopeID, lastLocalID, highScopeID, highLocalID sql.NullInt64) []any {
	args := make([]any, 0, 4)
	if lastScopeID.Valid {
		args = append(args, lastScopeID.Int64, lastLocalID.Int64)
	}
	return append(args, highScopeID.Int64, highLocalID.Int64)
}

func rollbackCustomEmojiReferenceBatch(tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback())
}
