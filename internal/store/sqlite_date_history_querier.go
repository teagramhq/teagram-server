package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

type sqliteDateHistoryQuerier struct {
	Querier

	queries *dbsqlite.Queries
}

func newSQLiteDateHistoryQuerier(base Querier, queries *dbsqlite.Queries) Querier {
	return &sqliteDateHistoryQuerier{Querier: base, queries: queries}
}

func (q *sqliteDateHistoryQuerier) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	return (&sqliteQuerier{queries: q.queries}).SQLiteFileIDCeiling(ctx)
}

func (q *sqliteDateHistoryQuerier) ChannelHistoryPageByDate(
	ctx context.Context,
	arg db.ChannelHistoryPageByDateParams,
) ([]db.ChannelHistoryPageByDateRow, error) {
	cursor, err := q.queries.ChannelHistoryPageByDateCursor(ctx, dbsqlite.ChannelHistoryPageByDateCursorParams{
		ChannelID:  arg.ChannelID,
		OwnerID:    arg.OwnerID,
		OffsetDate: arg.OffsetDate,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return []db.ChannelHistoryPageByDateRow{}, nil
	}
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	cursorDate, err := sqliteConvert[int64](cursor.CursorDate)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	cursorNow, err := sqliteConvert[int64](cursor.CursorNow)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	sqliteArg := dbsqlite.ChannelHistoryPageByDateParams{
		MaxID:         arg.MaxID,
		MinID:         arg.MinID,
		CursorLocalID: cursor.CursorLocalID,
		CursorDate:    cursorDate,
		CursorNow:     cursorNow,
		ChannelID:     arg.ChannelID,
		OwnerID:       arg.OwnerID,
		OffsetDate:    arg.OffsetDate,
		AddOffset:     arg.AddOffset,
		Lim:           arg.Lim,
	}

	rows, err := q.queries.ChannelHistoryPageByDate(ctx, sqliteArg)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	result, err := sqliteConvert[[]db.ChannelHistoryPageByDateRow](rows)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	return result, nil
}

func (q *sqliteDateHistoryQuerier) ChannelHistoryPageByDateNegative(
	ctx context.Context,
	arg db.ChannelHistoryPageByDateNegativeParams,
) ([]db.ChannelHistoryPageByDateNegativeRow, error) {
	cursor, err := q.queries.ChannelHistoryPageByDateCursor(ctx, dbsqlite.ChannelHistoryPageByDateCursorParams{
		ChannelID:  arg.ChannelID,
		OwnerID:    arg.OwnerID,
		OffsetDate: arg.OffsetDate,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return []db.ChannelHistoryPageByDateNegativeRow{}, nil
	}
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	cursorDate, err := sqliteConvert[int64](cursor.CursorDate)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	cursorNow, err := sqliteConvert[int64](cursor.CursorNow)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	sqliteArg := dbsqlite.ChannelHistoryPageByDateNegativeParams{
		MaxID:         arg.MaxID,
		MinID:         arg.MinID,
		CursorLocalID: cursor.CursorLocalID,
		CursorDate:    cursorDate,
		TailLocalID:   cursor.TailLocalID,
		CursorNow:     cursorNow,
		ChannelID:     arg.ChannelID,
		OwnerID:       arg.OwnerID,
		OffsetDate:    arg.OffsetDate,
		AddOffset:     arg.AddOffset,
		Lim:           arg.Lim,
	}

	rows, err := q.queries.ChannelHistoryPageByDateNegative(ctx, sqliteArg)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	result, err := sqliteConvert[[]db.ChannelHistoryPageByDateNegativeRow](rows)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	return result, nil
}
