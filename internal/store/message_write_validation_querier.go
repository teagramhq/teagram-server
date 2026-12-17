package store

import (
	"context"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

type messageWriteValidationQuerier struct {
	Querier
}

type sqliteFileIDCeilingReader interface {
	SQLiteFileIDCeiling(context.Context) (int64, error)
}

type messageWriteValidationSQLiteQuerier struct {
	*messageWriteValidationQuerier
	sqliteFileIDCeilingReader
}

func newMessageWriteValidationQuerier(base Querier) Querier {
	validated := &messageWriteValidationQuerier{Querier: base}
	if ceilingReader, ok := base.(sqliteFileIDCeilingReader); ok {
		return &messageWriteValidationSQLiteQuerier{
			messageWriteValidationQuerier: validated,
			sqliteFileIDCeilingReader:     ceilingReader,
		}
	}
	return validated
}

func (q *messageWriteValidationQuerier) UpsertDialogs(ctx context.Context, arg db.UpsertDialogsParams) error {
	if err := validateMessageWriteArrayLengths("UpsertDialogs",
		dbsqlite.MessageWriteArrayLength{Name: "OwnerIds", Length: len(arg.OwnerIds)},
		dbsqlite.MessageWriteArrayLength{Name: "PeerIds", Length: len(arg.PeerIds)},
		dbsqlite.MessageWriteArrayLength{Name: "TopMessages", Length: len(arg.TopMessages)},
		dbsqlite.MessageWriteArrayLength{Name: "UnreadCounts", Length: len(arg.UnreadCounts)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniquePairs("UpsertDialogs", "OwnerIds", arg.OwnerIds, "PeerIds", arg.PeerIds); err != nil {
		return err
	}
	return q.Querier.UpsertDialogs(ctx, arg)
}

func (q *messageWriteValidationQuerier) InsertNewMessageEvents(ctx context.Context, arg db.InsertNewMessageEventsParams) error {
	if err := validateMessageWriteArrayLengths("InsertNewMessageEvents",
		dbsqlite.MessageWriteArrayLength{Name: "OwnerIds", Length: len(arg.OwnerIds)},
		dbsqlite.MessageWriteArrayLength{Name: "Pts", Length: len(arg.Pts)},
		dbsqlite.MessageWriteArrayLength{Name: "LocalIds", Length: len(arg.LocalIds)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniquePairs("InsertNewMessageEvents", "OwnerIds", arg.OwnerIds, "Pts", arg.Pts); err != nil {
		return err
	}
	return q.Querier.InsertNewMessageEvents(ctx, arg)
}

func (q *messageWriteValidationQuerier) InsertAlbumMessages(ctx context.Context, arg db.InsertAlbumMessagesParams) error {
	if err := validateMessageWriteArrayLengths("InsertAlbumMessages",
		dbsqlite.MessageWriteArrayLength{Name: "OwnerIds", Length: len(arg.OwnerIds)},
		dbsqlite.MessageWriteArrayLength{Name: "LocalIds", Length: len(arg.LocalIds)},
		dbsqlite.MessageWriteArrayLength{Name: "PeerIds", Length: len(arg.PeerIds)},
		dbsqlite.MessageWriteArrayLength{Name: "Texts", Length: len(arg.Texts)},
		dbsqlite.MessageWriteArrayLength{Name: "Outs", Length: len(arg.Outs)},
		dbsqlite.MessageWriteArrayLength{Name: "RandomIds", Length: len(arg.RandomIds)},
		dbsqlite.MessageWriteArrayLength{Name: "PeerLocalIds", Length: len(arg.PeerLocalIds)},
		dbsqlite.MessageWriteArrayLength{Name: "FanoutIds", Length: len(arg.FanoutIds)},
		dbsqlite.MessageWriteArrayLength{Name: "FileIds", Length: len(arg.FileIds)},
		dbsqlite.MessageWriteArrayLength{Name: "Entities", Length: len(arg.Entities)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniquePairs("InsertAlbumMessages", "OwnerIds", arg.OwnerIds, "LocalIds", arg.LocalIds); err != nil {
		return err
	}
	return q.Querier.InsertAlbumMessages(ctx, arg)
}

func (q *messageWriteValidationQuerier) InsertChannelAlbumMessages(ctx context.Context, arg db.InsertChannelAlbumMessagesParams) error {
	if err := validateMessageWriteArrayLengths("InsertChannelAlbumMessages",
		dbsqlite.MessageWriteArrayLength{Name: "LocalIds", Length: len(arg.LocalIds)},
		dbsqlite.MessageWriteArrayLength{Name: "Texts", Length: len(arg.Texts)},
		dbsqlite.MessageWriteArrayLength{Name: "RandomIds", Length: len(arg.RandomIds)},
		dbsqlite.MessageWriteArrayLength{Name: "FileIds", Length: len(arg.FileIds)},
		dbsqlite.MessageWriteArrayLength{Name: "Entities", Length: len(arg.Entities)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniqueIDs("InsertChannelAlbumMessages", "LocalIds", arg.LocalIds); err != nil {
		return err
	}
	return q.Querier.InsertChannelAlbumMessages(ctx, arg)
}

func (q *messageWriteValidationQuerier) InsertChannelNewMessageEvents(ctx context.Context, arg db.InsertChannelNewMessageEventsParams) error {
	if err := validateMessageWriteArrayLengths("InsertChannelNewMessageEvents",
		dbsqlite.MessageWriteArrayLength{Name: "Pts", Length: len(arg.Pts)},
		dbsqlite.MessageWriteArrayLength{Name: "LocalIds", Length: len(arg.LocalIds)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniqueIDs("InsertChannelNewMessageEvents", "Pts", arg.Pts); err != nil {
		return err
	}
	return q.Querier.InsertChannelNewMessageEvents(ctx, arg)
}

func validateMessageWriteArrayLengths(query string, arrays ...dbsqlite.MessageWriteArrayLength) error {
	return dbsqlite.ValidateMessageWriteArrayLengths(query, arrays...)
}
