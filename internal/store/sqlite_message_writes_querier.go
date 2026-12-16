package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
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
	if err := dbsqlite.ValidateMessageWriteUniquePairs("UpsertDialogs", "OwnerIds", arg.OwnerIds, "PeerIds", arg.PeerIds); err != nil {
		return err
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
