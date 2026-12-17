package store

import (
	"context"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

type sqliteMessageWritesQuerier struct {
	Querier

	sqliteQueries *dbsqlite.Queries
}

func newSQLiteMessageWritesQuerier(base Querier, sqliteQueries *dbsqlite.Queries) Querier {
	return &sqliteMessageWritesQuerier{Querier: base, sqliteQueries: sqliteQueries}
}

func (q *sqliteMessageWritesQuerier) InsertAlbumMessages(ctx context.Context, arg db.InsertAlbumMessagesParams) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.InsertAlbumMessages(ctx, dbsqlite.InsertAlbumMessagesParams{
		OwnerIds: arg.OwnerIds, LocalIds: arg.LocalIds, PeerType: arg.PeerType, PeerIds: arg.PeerIds,
		FromID: arg.FromID, Texts: arg.Texts, Outs: arg.Outs, RandomIds: arg.RandomIds,
		PeerLocalIds: arg.PeerLocalIds, FanoutIds: arg.FanoutIds, FileIds: arg.FileIds,
		GroupedID: arg.GroupedID, Entities: arg.Entities,
	}))
}

func (q *sqliteMessageWritesQuerier) InsertChannelAlbumMessages(ctx context.Context, arg db.InsertChannelAlbumMessagesParams) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.InsertChannelAlbumMessages(ctx, dbsqlite.InsertChannelAlbumMessagesParams{
		ChannelID: arg.ChannelID, LocalIds: arg.LocalIds, FromID: arg.FromID, Texts: arg.Texts,
		RandomIds: arg.RandomIds, FileIds: arg.FileIds, ReplyToMsgID: arg.ReplyToMsgID,
		GroupedID: arg.GroupedID, PostAuthor: arg.PostAuthor, Entities: arg.Entities,
	}))
}

func (q *sqliteMessageWritesQuerier) InsertNewMessageEvents(ctx context.Context, arg db.InsertNewMessageEventsParams) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.InsertNewMessageEvents(ctx, dbsqlite.InsertNewMessageEventsParams{
		OwnerIds: arg.OwnerIds, Pts: arg.Pts, Type: arg.Type, LocalIds: arg.LocalIds,
	}))
}

func (q *sqliteMessageWritesQuerier) InsertChannelNewMessageEvents(ctx context.Context, arg db.InsertChannelNewMessageEventsParams) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.InsertChannelNewMessageEvents(ctx, dbsqlite.InsertChannelNewMessageEventsParams{
		ChannelID: arg.ChannelID, Pts: arg.Pts, Type: arg.Type, LocalIds: arg.LocalIds,
	}))
}

func (q *sqliteMessageWritesQuerier) MarkChatRemovalEventsDeliveredForAuthKey(
	ctx context.Context,
	arg db.MarkChatRemovalEventsDeliveredForAuthKeyParams,
) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.MarkChatRemovalEventsDeliveredForAuthKey(ctx, dbsqlite.MarkChatRemovalEventsDeliveredForAuthKeyParams{
		OwnerID: arg.OwnerID, AuthKeyID: arg.AuthKeyID, ChatIds: arg.ChatIds,
	}))
}

func (q *sqliteMessageWritesQuerier) MarkChatRemovalEventsIssuedForAuthKey(
	ctx context.Context,
	arg db.MarkChatRemovalEventsIssuedForAuthKeyParams,
) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.MarkChatRemovalEventsIssuedForAuthKey(ctx, dbsqlite.MarkChatRemovalEventsIssuedForAuthKeyParams{
		OwnerID: arg.OwnerID, AuthKeyID: arg.AuthKeyID, DifferenceStatePts: arg.DifferenceStatePts,
		DifferenceStateQts: arg.DifferenceStateQts, DifferenceStateDate: arg.DifferenceStateDate,
		ResumeDate: arg.ResumeDate, ChatIds: arg.ChatIds,
	}))
}

func (q *sqliteMessageWritesQuerier) UpsertChatAdminEventRecipients(
	ctx context.Context,
	arg db.UpsertChatAdminEventRecipientsParams,
) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.UpsertChatAdminEventRecipients(ctx, dbsqlite.UpsertChatAdminEventRecipientsParams{
		ChatID: arg.ChatID, TargetID: arg.TargetID, EventID: arg.EventID, OwnerIds: arg.OwnerIds,
	}))
}

func (q *sqliteMessageWritesQuerier) UpsertChatAdminStateMarkers(
	ctx context.Context,
	arg db.UpsertChatAdminStateMarkersParams,
) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.UpsertChatAdminStateMarkers(ctx, dbsqlite.UpsertChatAdminStateMarkersParams{
		ChatID: arg.ChatID, TargetID: arg.TargetID, EventID: arg.EventID, OwnerIds: arg.OwnerIds,
	}))
}

func (q *sqliteMessageWritesQuerier) UpsertDialogs(ctx context.Context, arg db.UpsertDialogsParams) error {
	return normalizeSQLiteQueryError(q.sqliteQueries.UpsertDialogs(ctx, dbsqlite.UpsertDialogsParams{
		OwnerIds: arg.OwnerIds, PeerType: arg.PeerType, PeerIds: arg.PeerIds,
		TopMessages: arg.TopMessages, UnreadCounts: arg.UnreadCounts,
	}))
}
