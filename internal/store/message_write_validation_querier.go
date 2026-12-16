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

type parallelArrayLength struct {
	name   string
	length int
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
		parallelArrayLength{name: "OwnerIds", length: len(arg.OwnerIds)},
		parallelArrayLength{name: "PeerIds", length: len(arg.PeerIds)},
		parallelArrayLength{name: "TopMessages", length: len(arg.TopMessages)},
		parallelArrayLength{name: "UnreadCounts", length: len(arg.UnreadCounts)},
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
		parallelArrayLength{name: "OwnerIds", length: len(arg.OwnerIds)},
		parallelArrayLength{name: "Pts", length: len(arg.Pts)},
		parallelArrayLength{name: "LocalIds", length: len(arg.LocalIds)},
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
		parallelArrayLength{name: "OwnerIds", length: len(arg.OwnerIds)},
		parallelArrayLength{name: "LocalIds", length: len(arg.LocalIds)},
		parallelArrayLength{name: "PeerIds", length: len(arg.PeerIds)},
		parallelArrayLength{name: "Texts", length: len(arg.Texts)},
		parallelArrayLength{name: "Outs", length: len(arg.Outs)},
		parallelArrayLength{name: "RandomIds", length: len(arg.RandomIds)},
		parallelArrayLength{name: "PeerLocalIds", length: len(arg.PeerLocalIds)},
		parallelArrayLength{name: "FanoutIds", length: len(arg.FanoutIds)},
		parallelArrayLength{name: "FileIds", length: len(arg.FileIds)},
		parallelArrayLength{name: "Entities", length: len(arg.Entities)},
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
		parallelArrayLength{name: "LocalIds", length: len(arg.LocalIds)},
		parallelArrayLength{name: "Texts", length: len(arg.Texts)},
		parallelArrayLength{name: "RandomIds", length: len(arg.RandomIds)},
		parallelArrayLength{name: "FileIds", length: len(arg.FileIds)},
		parallelArrayLength{name: "Entities", length: len(arg.Entities)},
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
		parallelArrayLength{name: "Pts", length: len(arg.Pts)},
		parallelArrayLength{name: "LocalIds", length: len(arg.LocalIds)},
	); err != nil {
		return err
	}
	if err := dbsqlite.ValidateMessageWriteUniqueIDs("InsertChannelNewMessageEvents", "Pts", arg.Pts); err != nil {
		return err
	}
	return q.Querier.InsertChannelNewMessageEvents(ctx, arg)
}

func validateMessageWriteArrayLengths(query string, arrays ...parallelArrayLength) error {
	shared := make([]dbsqlite.MessageWriteArrayLength, len(arrays))
	for i, array := range arrays {
		shared[i] = dbsqlite.MessageWriteArrayLength{Name: array.name, Length: array.length}
	}
	return dbsqlite.ValidateMessageWriteArrayLengths(query, shared...)
}
