package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type postgresSavepointBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

func beginPostgresSavepoint(ctx context.Context, tx Tx) (Tx, error) {
	beginner, ok := tx.(postgresSavepointBeginner)
	if !ok {
		return nil, errors.New("store: transaction does not support savepoints")
	}
	return beginner.Begin(ctx)
}

type postgresCopyFrom interface {
	CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error)
}

func copyFromPostgres(ctx context.Context, tx Tx, table, columns []string, source pgx.CopyFromSource) (int64, error) {
	copier, ok := tx.(postgresCopyFrom)
	if !ok {
		return 0, errors.New("store: transaction does not support Postgres COPY")
	}
	return copier.CopyFrom(ctx, pgx.Identifier(table), columns, source)
}
