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
	Querier
	sqliteFileIDCeilingReader
}

func (q *messageWriteValidationSQLiteQuerier) InsertAlbumMessages(ctx context.Context, arg db.InsertAlbumMessagesParams) error {
	arg.Entities = padMessageWriteEntities(arg.Entities, len(arg.OwnerIds))
	return q.Querier.InsertAlbumMessages(ctx, arg)
}

func (q *messageWriteValidationSQLiteQuerier) InsertChannelAlbumMessages(ctx context.Context, arg db.InsertChannelAlbumMessagesParams) error {
	arg.Entities = padMessageWriteEntities(arg.Entities, len(arg.LocalIds))
	return q.Querier.InsertChannelAlbumMessages(ctx, arg)
}

func newMessageWriteValidationQuerier(base Querier) Querier {
	if ceilingReader, ok := base.(sqliteFileIDCeilingReader); ok {
		return &messageWriteValidationSQLiteQuerier{
			Querier:                   base,
			sqliteFileIDCeilingReader: ceilingReader,
		}
	}
	return &messageWriteValidationQuerier{Querier: base}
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
	); err != nil {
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
	); err != nil {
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
	return q.Querier.InsertChannelNewMessageEvents(ctx, arg)
}

func validateMessageWriteArrayLengths(query string, arrays ...dbsqlite.MessageWriteArrayLength) error {
	return dbsqlite.ValidateMessageWriteArrayLengths(query, arrays...)
}

func padMessageWriteEntities(entities []string, rowCount int) []string {
	if len(entities) >= rowCount {
		return entities
	}
	padded := make([]string, rowCount)
	copy(padded, entities)
	return padded
}
