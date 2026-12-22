package store

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

//go:embed sqlite/queries_only/ConsumedUploadGrantFileMetadata.sql
var consumedUploadGrantFileMetadataSQL string

type sqliteUploadGrantQuerier struct {
	Querier

	database *sqlite.DB
	dbtx     DBTX
	queries  *dbsqlite.Queries
}

func newSQLiteUploadGrantQuerier(
	base Querier,
	database *sqlite.DB,
	dbtx DBTX,
	queries *dbsqlite.Queries,
) Querier {
	return &sqliteUploadGrantQuerier{
		Querier: base, database: database, dbtx: dbtx, queries: queries,
	}
}

func (q *sqliteUploadGrantQuerier) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	reader, ok := q.Querier.(interface {
		SQLiteFileIDCeiling(context.Context) (int64, error)
	})
	if !ok {
		return 0, errors.New("SQLite upload-grant adapter cannot read the file id ceiling")
	}
	return reader.SQLiteFileIDCeiling(ctx)
}

func (q *sqliteUploadGrantQuerier) ConsumeUploadGrants(
	ctx context.Context,
	arg db.ConsumeUploadGrantsParams,
) ([]db.ConsumeUploadGrantsRow, error) {
	var result []db.ConsumeUploadGrantsRow
	consume := func(ctx context.Context, queries *dbsqlite.Queries) error {
		sqliteArg, err := sqliteConvert[dbsqlite.ConsumeUploadGrantsParams](arg)
		if err != nil {
			return err
		}
		deleted, err := queries.ConsumeUploadGrants(ctx, sqliteArg)
		if err != nil {
			return err
		}
		ids := make([]int64, len(deleted))
		for i, row := range deleted {
			ids[i] = row.ID
		}
		if len(ids) == 0 {
			result = []db.ConsumeUploadGrantsRow{}
			return nil
		}
		metadata, err := readConsumedUploadGrantFileMetadata(ctx, queries, ids)
		if err != nil {
			return err
		}
		byID := make(map[int64]db.ConsumeUploadGrantsRow, len(metadata))
		for _, row := range metadata {
			byID[row.ID] = row
		}
		result = make([]db.ConsumeUploadGrantsRow, 0, len(ids))
		for _, id := range ids {
			row, ok := byID[id]
			if !ok {
				return fmt.Errorf("consumed upload grant file %d has no metadata row", id)
			}
			result = append(result, row)
		}
		return nil
	}

	var err error
	switch {
	case sqliteDBTXInTransaction(q.dbtx):
		err = consume(ctx, q.queries)
	case sqliteDBTXIsTransaction(q.dbtx):
		err = errors.New("SQLite upload-grant consumption requires a writer transaction")
	default:
		err = q.database.WithWriteTx(ctx, func(writeCtx context.Context, tx *sqlite.Tx) error {
			return consume(writeCtx, dbsqlite.New(tx))
		})
	}
	return result, normalizeSQLiteQueryError(err)
}

func readConsumedUploadGrantFileMetadata(
	ctx context.Context,
	queries *dbsqlite.Queries,
	ids []int64,
) (result []db.ConsumeUploadGrantsRow, err error) {
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := queries.QueryContext(ctx, consumedUploadGrantFileMetadataSQL, string(idsJSON))
	if err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, normalizeSQLiteQueryError(closeErr))
		}
	}()
	result = make([]db.ConsumeUploadGrantsRow, 0, len(ids))
	for rows.Next() {
		var row db.ConsumeUploadGrantsRow
		if err := rows.Scan(&row.ID, &row.MediaKind, &row.SubtypeRights); err != nil {
			return nil, normalizeSQLiteQueryError(err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeSQLiteQueryError(err)
	}
	return result, nil
}
