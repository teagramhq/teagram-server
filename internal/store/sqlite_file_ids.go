package store

import "context"

func (q *sqliteQuerier) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	return q.queries.AllocatedFileIDCeiling(ctx)
}
