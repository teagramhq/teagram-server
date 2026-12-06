package store

import "context"

const sqliteAllocatedFileIDCeiling = `SELECT max(
    coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'files'), 0),
    coalesce((SELECT max(id) FROM files), 0)
)`

func (q *sqliteQuerier) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	var ceiling int64
	if err := q.queries.ReadQueryRowContext(ctx, sqliteAllocatedFileIDCeiling).Scan(&ceiling); err != nil {
		return 0, err
	}
	return ceiling, nil
}
