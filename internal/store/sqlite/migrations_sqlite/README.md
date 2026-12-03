Embedded SQLite migrations belong in this directory as `<numeric-version>_<name>.sql` files.

`20261127000002_baseline.sql` is the SQLite schema baseline for every PostgreSQL
migration through `20261127000002`. It is generated from the migrated
`internal/pgtest` catalog. The package parity test compares its tables, columns,
type classes, nullability, keys, indexes, and foreign-key actions with that
catalog. PostgreSQL-only search indexes and the column-list `SET NULL` emulation
are documented in the baseline.

Timestamps are stored as Unix microseconds. The opener registers validation
functions used by the baseline checks and a timestamp source for timestamp
defaults, then enables foreign keys on every connection.

Foreign-key enforcement stays enabled for migrations by default. Any migration
whose SQL contains `DROP TABLE` must start with the exact
`-- teagram: foreign-keys=off` directive. Use it for table rebuilds to prevent
`DROP TABLE` from applying delete actions to the old table. The migrator checks
all foreign keys before commit and restores enforcement before returning the
connection to the pool. Keep ordinary data changes under normal foreign-key
enforcement so their declared actions run.
