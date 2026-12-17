package store

import (
	"context"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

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
	ceilingReader, ok := base.(sqliteFileIDCeilingReader)
	if !ok {
		return base
	}
	return &messageWriteValidationSQLiteQuerier{
		Querier:                   base,
		sqliteFileIDCeilingReader: ceilingReader,
	}
}

func padMessageWriteEntities(entities []string, rowCount int) []string {
	if len(entities) >= rowCount {
		return entities
	}
	padded := make([]string, rowCount)
	copy(padded, entities)
	return padded
}
