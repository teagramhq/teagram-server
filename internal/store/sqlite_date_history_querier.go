package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
)

//go:embed sqlite/queries_only/ChannelHistoryPageByDateCursor.sql
var channelHistoryPageByDateCursorSQL string

//go:embed sqlite/queries_only/ChannelHistoryPageByDatePositive.sql
var channelHistoryPageByDatePositiveSQL string

//go:embed sqlite/queries_only/ChannelHistoryPageByDateNegative.sql
var channelHistoryPageByDateNegativeSQL string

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
) (result []db.ChannelHistoryPageByDateRow, err error) {
	var cursorLocalID, cursorDate, tailLocalID, cursorNow int64
	if err := q.queries.QueryRowContext(ctx, channelHistoryPageByDateCursorSQL,
		arg.ChannelID, arg.OwnerID, arg.OffsetDate,
	).Scan(&cursorLocalID, &cursorDate, &tailLocalID, &cursorNow); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return []db.ChannelHistoryPageByDateRow{}, nil
		}
		return nil, normalizeSQLiteQueryError(err)
	}
	querySQL := channelHistoryPageByDatePositiveSQL
	queryArgs := []any{
		arg.MaxID, arg.MinID, arg.ChannelID, arg.OwnerID, arg.OffsetDate,
		arg.AddOffset, arg.Lim, cursorLocalID, cursorDate, cursorNow,
	}
	if arg.AddOffset < 0 {
		querySQL = channelHistoryPageByDateNegativeSQL
		queryArgs = []any{
			arg.MaxID, arg.MinID, cursorLocalID, cursorDate, cursorNow, tailLocalID,
			arg.ChannelID, arg.OwnerID, arg.OffsetDate, arg.AddOffset, arg.Lim,
		}
	}
	rows, err := q.queries.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			normalizedCloseErr := normalizeSQLiteQueryError(closeErr)
			if err != nil {
				err = errors.Join(err, normalizedCloseErr)
				return
			}
			result = nil
			err = normalizedCloseErr
		}
	}()
	var pageRows []dbsqlite.ChannelHistoryPageByDateRow
	for rows.Next() {
		var row dbsqlite.ChannelHistoryPageByDateRow
		if err := rows.Scan(
			&row.ChannelID,
			&row.LocalID,
			&row.FromID,
			&row.Date,
			&row.Message,
			&row.EditDate,
			&row.Deleted,
			&row.RandomID,
			&row.GroupedID,
			&row.FileID,
			&row.StickerDocumentID,
			&row.ReplyToMsgID,
			&row.ActionType,
			&row.TtlPeriod,
			&row.PostAuthor,
			&row.Entities,
			&row.QuoteText,
			&row.QuoteEntities,
			&row.QuoteOffset,
			&row.FwdFromID,
			&row.FwdDate,
			&row.FwdChannelID,
			&row.FwdChannelPost,
			&row.FwdPostAuthor,
		); err != nil {
			return nil, normalizeSQLiteQueryError(err)
		}
		pageRows = append(pageRows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	converted, convertErr := sqliteConvert[[]db.ChannelHistoryPageByDateRow](pageRows)
	if convertErr != nil {
		return nil, normalizeSQLiteQueryError(convertErr)
	}
	return converted, nil
}
