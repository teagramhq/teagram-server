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
