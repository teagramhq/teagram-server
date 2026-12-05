package dbsqlite

import (
	"context"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

const allocatedFileIDCeiling = `SELECT max(
    coalesce((SELECT seq FROM sqlite_sequence WHERE name = 'files'), 0),
    coalesce((SELECT max(id) FROM files), 0)
)`

// AllocatedFileIDCeiling returns the greatest file ID that SQLite has assigned,
// including IDs whose rows have since been deleted.
func (q *Queries) AllocatedFileIDCeiling(ctx context.Context) (int64, error) {
	var ceiling int64
	var row interface{ Scan(...any) error }
	if reader, ok := q.db.(interface {
		ReadQueryRowContext(context.Context, string, ...any) *sqlite.Row
	}); ok {
		row = reader.ReadQueryRowContext(ctx, allocatedFileIDCeiling)
	} else {
		row = q.db.QueryRowContext(ctx, allocatedFileIDCeiling)
	}
	err := row.Scan(&ceiling)
	return ceiling, err
}
