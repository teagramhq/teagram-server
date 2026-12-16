package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

type sqliteMessageWritesQuerier struct {
	Querier

	dbtx          DBTX
	sqliteQueries *dbsqlite.Queries
}

func newSQLiteMessageWritesQuerier(base Querier, dbtx DBTX, sqliteQueries *dbsqlite.Queries) Querier {
	return &sqliteMessageWritesQuerier{Querier: base, dbtx: dbtx, sqliteQueries: sqliteQueries}
}

func (q *sqliteMessageWritesQuerier) InsertAlbumMessages(ctx context.Context, arg db.InsertAlbumMessagesParams) error {
	rows := make([][]any, len(arg.OwnerIds))
	for i, ownerID := range arg.OwnerIds {
		rows[i] = []any{
			ownerID, sqliteWriteArrayValue(arg.LocalIds, i), sqliteWriteArrayValue(arg.PeerIds, i),
			sqliteWriteArrayValue(arg.Texts, i), sqliteWriteArrayValue(arg.Outs, i),
			sqliteWriteArrayValue(arg.RandomIds, i), sqliteWriteArrayValue(arg.PeerLocalIds, i),
			sqliteWriteArrayValue(arg.FanoutIds, i), sqliteWriteArrayValue(arg.FileIds, i),
			sqliteWriteArrayValue(arg.Entities, i),
		}
	}
	encodedRows, err := encodeSQLiteWriteRows(rows)
	if err != nil {
		return fmt.Errorf("encode SQLite album message rows: %w", err)
	}
	err = q.sqliteQueries.InsertAlbumMessagesRows(ctx, encodedRows, dbsqlite.InsertAlbumMessagesParams{
		PeerType: arg.PeerType, FromID: arg.FromID, GroupedID: arg.GroupedID,
	})
	return normalizeSQLiteQueryError(err)
}

func (q *sqliteMessageWritesQuerier) InsertChannelAlbumMessages(ctx context.Context, arg db.InsertChannelAlbumMessagesParams) error {
	rows := make([][]any, len(arg.LocalIds))
	for i, localID := range arg.LocalIds {
		rows[i] = []any{
			localID, sqliteWriteArrayValue(arg.Texts, i), sqliteWriteArrayValue(arg.RandomIds, i),
			sqliteWriteArrayValue(arg.FileIds, i), sqliteWriteArrayValue(arg.Entities, i),
		}
	}
	encodedRows, err := encodeSQLiteWriteRows(rows)
	if err != nil {
		return fmt.Errorf("encode SQLite channel album message rows: %w", err)
	}
	err = q.sqliteQueries.InsertChannelAlbumMessagesRows(ctx, encodedRows, dbsqlite.InsertChannelAlbumMessagesParams{
		ChannelID: arg.ChannelID, FromID: arg.FromID, ReplyToMsgID: arg.ReplyToMsgID,
		GroupedID: arg.GroupedID, PostAuthor: arg.PostAuthor,
	})
	return normalizeSQLiteQueryError(err)
}

func (q *sqliteMessageWritesQuerier) InsertNewMessageEvents(ctx context.Context, arg db.InsertNewMessageEventsParams) error {
	rows := make([][]any, len(arg.OwnerIds))
	for i, ownerID := range arg.OwnerIds {
		rows[i] = []any{ownerID, sqliteWriteArrayValue(arg.Pts, i), sqliteWriteArrayValue(arg.LocalIds, i)}
	}
	encodedRows, err := encodeSQLiteWriteRows(rows)
	if err != nil {
		return fmt.Errorf("encode SQLite message event rows: %w", err)
	}
	err = q.sqliteQueries.InsertNewMessageEventsRows(ctx, encodedRows, dbsqlite.InsertNewMessageEventsParams{Type: arg.Type})
	return normalizeSQLiteQueryError(err)
}

func (q *sqliteMessageWritesQuerier) InsertChannelNewMessageEvents(ctx context.Context, arg db.InsertChannelNewMessageEventsParams) error {
	rows := make([][]any, len(arg.Pts))
	for i, pts := range arg.Pts {
		rows[i] = []any{pts, sqliteWriteArrayValue(arg.LocalIds, i)}
	}
	encodedRows, err := encodeSQLiteWriteRows(rows)
	if err != nil {
		return fmt.Errorf("encode SQLite channel message event rows: %w", err)
	}
	err = q.sqliteQueries.InsertChannelNewMessageEventsRows(ctx, encodedRows, dbsqlite.InsertChannelNewMessageEventsParams{
		ChannelID: arg.ChannelID, Type: arg.Type,
	})
	return normalizeSQLiteQueryError(err)
}

func (q *sqliteMessageWritesQuerier) AcknowledgeChatRemovalEventsForState(
	ctx context.Context,
	arg db.AcknowledgeChatRemovalEventsForStateParams,
) ([]int64, error) {
	var resumeDates []int64
	err := q.withWriteTx(ctx, func(tx DBTX) error {
		rows, err := tx.Query(ctx, `
			SELECT state_rows.chat_id, state_rows.resume_date
			FROM (
			    SELECT history.chat_id, history.resume_date
			    FROM chat_removal_client_state_history AS history
			    WHERE history.owner_id = ?1
			      AND history.auth_key_id = ?2
			      AND history.difference_state_date = ?3
			      AND history.difference_state_pts <= ?4
			      AND history.difference_state_qts <= ?5
			    UNION ALL
			    SELECT client_state.chat_id, client_state.resume_date
			    FROM chat_removal_client_state AS client_state
			    WHERE client_state.owner_id = ?1
			      AND client_state.auth_key_id = ?2
			      AND client_state.difference_state_date = ?3
			      AND client_state.difference_state_pts <= ?4
			      AND client_state.difference_state_qts <= ?5
			) AS state_rows
			ORDER BY state_rows.chat_id`,
			arg.OwnerID, arg.AuthKeyID, arg.DifferenceStateDate, arg.RequestPts, arg.RequestQts,
		)
		if err != nil {
			return normalizeSQLiteQueryError(err)
		}

		var chatIDs []int64
		seenChatIDs := make(map[int64]struct{})
		for rows.Next() {
			var chatID, resumeDate int64
			if err := rows.Scan(&chatID, &resumeDate); err != nil {
				rows.Close()
				return normalizeSQLiteQueryError(err)
			}
			resumeDates = append(resumeDates, resumeDate)
			if _, ok := seenChatIDs[chatID]; !ok {
				seenChatIDs[chatID] = struct{}{}
				chatIDs = append(chatIDs, chatID)
			}
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return normalizeSQLiteQueryError(rowsErr)
		}
		if len(chatIDs) == 0 {
			return nil
		}

		encodedChatIDs, err := json.Marshal(chatIDs)
		if err != nil {
			return fmt.Errorf("encode acknowledged chat ids: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE chat_removal_client_state
			SET acknowledged_at = COALESCE(acknowledged_at, sqlite_now_unix_micros())
			WHERE owner_id = ?1
			  AND auth_key_id = ?2
			  AND chat_id IN (
			      SELECT CAST(value AS INTEGER) FROM json_each(?3)
			  )`, arg.OwnerID, arg.AuthKeyID, string(encodedChatIDs)); err != nil {
			return normalizeSQLiteQueryError(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resumeDates, nil
}

func (q *sqliteMessageWritesQuerier) MarkChatRemovalEventsDeliveredForAuthKey(
	ctx context.Context,
	arg db.MarkChatRemovalEventsDeliveredForAuthKeyParams,
) error {
	if hasDuplicateInt64(arg.ChatIds) {
		var writesTwice int64
		err := q.dbtx.QueryRow(ctx, `
			WITH requested AS MATERIALIZED (
			    SELECT CAST(value AS INTEGER) AS chat_id
			    FROM json_each(?1)
			    GROUP BY value
			    HAVING count(*) > 1
			)
			SELECT EXISTS (
			    SELECT 1
			    FROM requested
			    WHERE NOT EXISTS (
			        SELECT 1
			        FROM chat_removal_client_state AS state
			        WHERE state.owner_id = ?2
			          AND state.auth_key_id = ?3
			          AND state.chat_id = requested.chat_id
			          AND state.acknowledged_at IS NOT NULL
			    )
			)`, arg.ChatIds, arg.OwnerID, arg.AuthKeyID).Scan(&writesTwice)
		if err != nil {
			return normalizeSQLiteQueryError(err)
		}
		if writesTwice != 0 {
			return errors.New("sqlite: duplicate chat id in MarkChatRemovalEventsDeliveredForAuthKey")
		}
	}
	return q.Querier.MarkChatRemovalEventsDeliveredForAuthKey(ctx, arg)
}

func (q *sqliteMessageWritesQuerier) MarkChatRemovalEventsIssuedForAuthKey(
	ctx context.Context,
	arg db.MarkChatRemovalEventsIssuedForAuthKeyParams,
) error {
	if hasDuplicateInt64(arg.ChatIds) {
		return errors.New("sqlite: duplicate chat id in MarkChatRemovalEventsIssuedForAuthKey")
	}
	return q.Querier.MarkChatRemovalEventsIssuedForAuthKey(ctx, arg)
}

func (q *sqliteMessageWritesQuerier) UpsertChatAdminEventRecipients(
	ctx context.Context,
	arg db.UpsertChatAdminEventRecipientsParams,
) error {
	if hasDuplicateInt64(arg.OwnerIds) {
		return errors.New("sqlite: duplicate owner id in UpsertChatAdminEventRecipients")
	}
	return q.Querier.UpsertChatAdminEventRecipients(ctx, arg)
}

func (q *sqliteMessageWritesQuerier) UpsertChatAdminStateMarkers(
	ctx context.Context,
	arg db.UpsertChatAdminStateMarkersParams,
) error {
	if hasDuplicateInt64(arg.OwnerIds) {
		return errors.New("sqlite: duplicate owner id in UpsertChatAdminStateMarkers")
	}
	return q.Querier.UpsertChatAdminStateMarkers(ctx, arg)
}

func (q *sqliteMessageWritesQuerier) UpsertDialogs(ctx context.Context, arg db.UpsertDialogsParams) error {
	if len(arg.OwnerIds) == len(arg.PeerIds) {
		type key struct {
			ownerID int64
			peerID  int64
		}
		seen := make(map[key]struct{}, len(arg.OwnerIds))
		for i, ownerID := range arg.OwnerIds {
			rowKey := key{ownerID: ownerID, peerID: arg.PeerIds[i]}
			if _, ok := seen[rowKey]; ok {
				return errors.New("sqlite: duplicate conflict key in UpsertDialogs")
			}
			seen[rowKey] = struct{}{}
		}
	}
	rows := make([][]any, len(arg.OwnerIds))
	for i, ownerID := range arg.OwnerIds {
		rows[i] = []any{
			ownerID, sqliteWriteArrayValue(arg.PeerIds, i), sqliteWriteArrayValue(arg.TopMessages, i),
			sqliteWriteArrayValue(arg.UnreadCounts, i),
		}
	}
	encodedRows, err := encodeSQLiteWriteRows(rows)
	if err != nil {
		return fmt.Errorf("encode SQLite dialog rows: %w", err)
	}
	return normalizeSQLiteQueryError(q.sqliteQueries.UpsertDialogsRows(ctx, encodedRows, dbsqlite.UpsertDialogsParams{
		PeerType: arg.PeerType,
	}))
}

func (q *sqliteMessageWritesQuerier) NextFanoutID(ctx context.Context) (int64, error) {
	return q.nextSequenceID(ctx, sqlite.SequenceMessageFanout)
}

func (q *sqliteMessageWritesQuerier) NextSecretChatID(ctx context.Context) (int64, error) {
	return q.nextSequenceID(ctx, sqlite.SequenceSecretChatID)
}

func (q *sqliteMessageWritesQuerier) nextSequenceID(ctx context.Context, name sqlite.SequenceName) (int64, error) {
	if id, ok := q.takeReservedSequenceID(name); ok {
		return id, nil
	}
	provider, ok := q.dbtx.(interface {
		nextSQLiteSequenceID(context.Context, sqlite.SequenceName) (int64, error)
	})
	if !ok {
		return 0, errors.New("sqlite: message-write query cannot allocate sequence IDs")
	}
	id, err := provider.nextSQLiteSequenceID(ctx, name)
	if err != nil {
		return 0, err
	}
	if err := q.persistSequenceReservationOnRollback(name, id); err != nil {
		return 0, err
	}
	return id, nil
}

func (q *sqliteMessageWritesQuerier) takeReservedSequenceID(name sqlite.SequenceName) (int64, bool) {
	provider, ok := q.dbtx.(interface {
		takeSQLiteSequenceReservation(sqlite.SequenceName) (int64, bool)
	})
	if !ok {
		return 0, false
	}
	return provider.takeSQLiteSequenceReservation(name)
}

func (q *sqliteMessageWritesQuerier) persistSequenceReservationOnRollback(name sqlite.SequenceName, id int64) error {
	if _, inTransaction := q.dbtx.(Tx); !inTransaction {
		return nil
	}
	registrar, ok := q.dbtx.(interface {
		OnSQLiteRollbackRestoreSequence(sqlite.SequenceName, int64) bool
	})
	if !ok || !registrar.OnSQLiteRollbackRestoreSequence(name, id) {
		return fmt.Errorf("SQLite allocator %s cannot preserve its rollback reservation", name.String())
	}
	return nil
}

func (q *sqliteMessageWritesQuerier) withWriteTx(ctx context.Context, fn func(DBTX) error) error {
	if tx, ok := q.dbtx.(Tx); ok {
		return fn(tx)
	}
	beginner, ok := q.dbtx.(transactionBeginner)
	if !ok {
		return errors.New("sqlite: message-write query has no transaction-capable database")
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin SQLite message-write query: %w", err)
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback(ctx))
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit SQLite message-write query: %w", err)
	}
	return nil
}

func hasDuplicateInt64(values []int64) bool {
	seen := make(map[int64]struct{}, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			return true
		}
		seen[value] = struct{}{}
	}
	return false
}

func encodeSQLiteWriteRows(rows [][]any) (string, error) {
	encoded, err := json.Marshal(rows)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func sqliteWriteArrayValue[T any](values []T, index int) any {
	if index >= len(values) {
		return nil
	}
	return values[index]
}
