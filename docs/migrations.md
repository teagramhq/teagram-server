# Database migrations

Schema changes are managed with [Atlas](https://atlasgo.io). Migration files live
in `migrations/` and are tracked by `migrations/atlas.sum` (an integrity hash).
Atlas records which files it has applied, so migrations run exactly once — no
`IF NOT EXISTS` guards.

Config is in `atlas.hcl` under `env "local"`:

- `url` — the target database, read from `TG_POSTGRES_DSN`.
- `dev` — a throwaway Postgres 18 container Atlas spins up to parse/execute SQL
  for `validate` and `diff` (`docker://postgres/18`). Requires Docker.

## Add a migration

`atlas.hcl` declares no desired schema, so migrations are written as SQL rather
than generated from a schema diff. Hand-write a file
`migrations/<version>_<name>.sql` (version is a sortable timestamp, e.g.
`20260721000001`), then hash and validate it:

```bash
atlas migrate hash --env local
atlas migrate validate --env local
```

## Validate

```bash
atlas migrate validate --env local                 # checksum only
atlas migrate validate --env local \
  --dev-url "docker://postgres/18/dev?search_path=public"   # + SQL semantics
```

## Apply

```bash
export TG_POSTGRES_DSN="postgres://user:pass@host:5432/db?sslmode=disable"
make migrate   # atlas migrate apply --env local
```

The channel post summary migration adds hooks and derived-state tables without
backfilling existing channels. Initialize one channel explicitly with:

```bash
teagramd maintenance initialize-channel-post-summaries --channel-id <id>
```

The command rebuilds only that channel's summary nodes and readiness in a
separate transaction from the Atlas migration. It serializes with that
channel's posts; draining writers is an operational performance precaution,
not a correctness requirement.

The expiring-post summary migrations (`20261108000001` to `20261108000003`) add two
summary scopes for live posts with an expiry (by local ID, and by expiry time in
microseconds), an `expiring_ready` flag on `channel_post_summary_state`, and a
concurrently built expiry index. Group history reads the channel-wide expiring
total and expired-unswept backlog in O(log n) and runs the cheaper exact scan,
so per-open cost follows the smaller of the backlog and the live expiring posts.
The migrations read and rewrite no source rows. Existing channels start with
`expiring_ready = false` and history keeps the old direct expired-row count for
them, so the fix does not take effect until the rollout below finishes. New
channels are created ready. The scope check on `channel_post_summaries` is added
`NOT VALID` and validated in the next migration so no scan runs under an
exclusive lock.

Rollout, after the migrations are applied and the new binary is serving:

```bash
teagramd maintenance initialize-channel-post-expiring-summaries [--batch-size <1-1000>]
```

Each run rebuilds the expiring nodes of up to `--batch-size` (default 100)
ready channels, one transaction per channel, serialized with that channel's
posts, and prints `Channel post expiring summaries initialized: N channels, M
remaining`. Re-run until `M` is `0`; that is the completion signal, and it is
safe to interrupt and resume. A channel that fails is skipped for that run and named in the error together with the rebuilt and pending counts, so one bad channel does not hide progress. While any channel is pending, `teagramd` logs a startup warning with the pending count. Channels still waiting for
`initialize-channel-post-summaries` are rebuilt in full by that command, which
also sets the flag. Reversal: drop the index, the column and the scope-2 and
scope-3 rows, and restore the previous function bodies.

The group history offset page read (`ChannelHistoryPageWithOffset`) needs no schema change or backfill. On a channel
whose expiring nodes are initialized and whose expired backlog is larger than
its unexpired expiring posts, it reads the page from the existing history TTL,
service and expiry indexes instead of walking past the expired rows; every other
channel keeps the primary-key walk.

The basic-group read-receipt migration adds only `chat_read_receipts`; it does
not alter messages or read markers and does not fabricate dates for earlier
reads. If the application rollout is reverted, leave this additive table in
place. The existing message and dialog read state remains intact, and the
pre-receipt application ignores the table. Reapplying the application later
continues to use any receipts already captured. The schema expansion is
reversible with loss of the feature-only receipt rows: an Atlas down migration
removes this table and its index, but does not change messages or dialog read
markers. Receipt dates removed this way cannot be reconstructed or backfilled.

The test harness (`internal/pgtest`) and production both apply these same
migrations to reach the current schema. (Wiring pgtest to apply them lands in a
later task.)

### Ordered message-search postings

Migrations `20261102000001_message_search_postings.sql` and
`20261102000002_message_search_postings_readiness.sql` add an ordered lexeme
posting table, per-dialog lexeme counts, and a marker table for dialogs whose
existing history has not been initialized. The first migration installs and
commits the message-write triggers; the second takes the readiness snapshot in
a separate transaction so its full-table read does not extend the lock needed
to install those triggers. Message inserts, text edits, soft deletes, and hard
deletes keep postings and counts in sync transactionally. The migrations do
not copy historical lexemes into the postings table. Existing dialogs with
messages remain on the original `messages.search` query until the separate
history initializer runs; dialogs with no messages are ready immediately, and
new dialogs use postings from their first message. Ready-dialog searches use
the per-dialog counts to walk postings for the least frequent query lexeme. The
initializer must build counts from the same history before clearing a dialog's
unready marker.

Initialize the existing dialogs with:

```bash
teagramd maintenance initialize-message-search-postings [--batch-size <n>]
```

The default batch size is 100 messages per dialog transaction; `n` can be from
1 to 1000 and bounds the message rows locked and rebuilt in each chunk. The
initializer scans dialog keys in owner, peer type, and peer ID order. For each
dialog it locks the unready marker, then up to `n` message rows by `local_id`,
then that chunk's postings and posting-count rows. Each chunk has its own
transaction. Its commit advances the marker's `last_local_id`; after the final
empty chunk, the marker is deleted and the dialog becomes ready.

The source rows are locked before their postings are cleared and rebuilt from
the same statement snapshot. A chunk only clears postings for its selected
message IDs, so inserts outside that chunk keep the postings maintained by the
message triggers. Edits and deletes of selected rows wait for the chunk to
commit; later chunks see their committed state. The marker remains until all
chunks complete, so searches use the legacy query during a partial rebuild.
If the process stops or a chunk fails, that chunk's postings and cursor update
roll back together. Earlier chunks remain committed and the marker stays
unready; a rerun resumes at its saved cursor.

While a dialog has an unready marker, the initializer and message triggers
serialize posting changes through one of 1024 transaction advisory lock
buckets derived from the affected dialog. A trigger invocation that touches
old and new dialogs acquires the buckets for marked dialogs in ascending bucket
order. Hash collisions only serialize unrelated dialogs; the buckets are
scoped by database. The initializer locks the unready marker, message rows by
`local_id`, dialog bucket, then posting and count rows.

Every application writer locks each affected owner before its first message-copy
write, including for ready dialogs. These owner advisory locks serialize
posting and count changes for ready dialogs, which do not take posting-dialog
buckets; a chat lock alone is not a substitute. Before a user-to-user send
inserts its first copy, a trigger locks the buckets for any unready reciprocal
dialogs in ascending order; the second copy reuses those locks. Message updates
and hard deletes lock any operation-specific poll rows, then the complete
affected message-copy set in `(owner_id, local_id)` order, then the buckets for
affected unready dialogs in ascending bucket order, and finally posting and
count rows. This transaction-wide row-before-bucket order covers revokes and
batches that touch several dialogs; their triggers reuse the already-held bucket
set. The initializer does not take owner or chat locks, and each chunk holds
message rows for only one dialog.

Before a basic-group send, chat forward, or album writes its first message
copy, it locks the buckets for recipients whose dialogs have unready markers as
one set in ascending bucket order. Its insert triggers reuse that set, so
disjoint group fan-outs with colliding buckets cannot acquire them in opposite
per-copy orders.

Sends, edits, and deletes in the dialog can wait for the active chunk to commit.
A send into that dialog can wait on its advisory bucket while holding its owner
locks, which queues other sends from that owner until the chunk commits. An
edit or delete that needs a row locked by the chunk waits before acquiring any
posting bucket, so it does not hold a bucket needed by the initializer. This
stall is limited to one chunk, rather than the dialog's full history; choose
`--batch-size` for the write delay the deployment can tolerate. The initializer
omits the configured Postgres statement timeout so it can finish a chunk;
message writers still use their normal request timeout. Run it in a low-traffic
window when large dialogs are expected.

Existing send, edit, and delete transactions acquire the affected owner locks
before changing message rows, then their message triggers update postings and
counts. A batch may touch rows in multiple dialogs: it locks the complete row
set by `(owner_id, local_id)` before taking any required unready-dialog bucket,
so it cannot hold a bucket while waiting for a row in the initializer's
current chunk. The initializer holds rows for only one dialog in one chunk
and releases them before starting another chunk.

Reverting the application leaves these additive tables, index, and triggers in
place. The old search query ignores the postings, so its results remain
unchanged; the database triggers still maintain postings on message writes.
Application rollback alone does not stop collection or erase existing rows.

The lexemes are sensitive message-derived data. Their access, retention,
erasure, and rollback boundaries are documented in the
[message-search postings threat model](security.md#threat-model-private-message-search-postings).

### SQLite global-search postings

SQLite migration `20261207000003_search_global_postings.sql` adds owner-scoped
message-token and channel-scoped post-token indexes for `SearchGlobalPage`.
Database open builds them from existing rows in resumable batches of 500
messages or posts per transaction before the store becomes available. Migration
`20261207000004_search_global_compound_terms.sql` resets that progress so
existing databases are rescanned with compound-aware tokenization. Migration
`20261207000005_search_numeric_url_tokens.sql` rebuilds the FTS5 indexes with
PostgreSQL-compatible numeric, URL, and slash-compound tokens, then resets
posting progress so old split lexemes are replaced in the same bounded batches.
`20261208000001_search_slash_compound_tokens.sql` rebuilds all FTS5 indexes and
resets posting progress for databases that already applied migration 05 with
split slash tokens. Existing message and post postings are rescanned in batches
of 500 before the store becomes available; the duration grows with indexed row
counts. Migration `20261208000002_search_url_scheme_tokens.sql` rebuilds all
FTS5 indexes and resets posting progress so URL protocol schemes are omitted
from persisted terms, matching PostgreSQL's `simple` configuration. Existing
message and post postings are rescanned in batches of 500 before the store
becomes available; the duration grows with indexed row counts. A database
applying multiple pending tokenization migrations rebuilds FTS5 once per
migration, then performs one postings backfill after all pending migrations
complete. Each FTS5 rebuild scans indexed messages, posts, users, and channels
in its migration transaction. Triggers maintain tokens for later inserts, text
edits, and hard deletes.

An application rollback to a binary containing migrations through
`20261208000002` and registering `sqlite_search_terms_json` can use the migrated
database. A binary predating an applied SQLite migration cannot open it because
the migrator rejects the recorded version. To use an older binary, stop the
server and restore a complete database backup from before the first migration
that binary does not contain; this discards writes made after the backup. A
binary predating `20261207000003` also requires a backup from before that
migration because it lacks the trigger function. If no compatible backup is
available, use a binary that contains the applied migrations and registers the
trigger function. There is no supported in-place downgrade.
The lexemes are plaintext message-derived data in the encrypted SQLite
database, with the same retention and access boundaries described in the
[SQLite FTS5 threat model](security.md#sqlite-fts5-indexes).

### Media kinds for global search

The SQLite forms of `20261227000001` to `20261227000035` are numbered
`20261228000002` to `20261228000036`: the SQLite migrator refuses a version
below one a database already applied, and `20261228000001` was there first.

`20261227000001` adds `media_kinds` to `messages` and `channel_messages` with
triggers that set it from the file, so writes by the previous binary get it too.
`20261227000002` fills existing rows in primary-key batches of 500 that each
commit; it can be run again and then rewrites nothing. `20261227000003` to
`20261227000023` build one partial index each, concurrently, one per
`messages.searchGlobal` media filter and row source. The fill scans both message
tables once and rewrites the rows that carry a file, so its duration grows with
the table sizes. The change only adds: rolling the server back needs no data
change. A concurrent build that fails leaves an invalid index, which the server
refuses at startup; drop it and apply again.

`20261227000024` adds the key functions of a media search with a text, and
`20261227000025` and `20261227000026` build one GIN index per message table on
them, concurrently. The indexes hold only messages with media or a link. SQLite
keeps the same keys in two posting tables with a count of rows per word, filled
when the database is opened;
they hold words of those messages in plain text inside the encrypted database,
with the same retention and access boundaries as its other search postings.

`20261227000027` adds `channel_post_date_skews` and a trigger that records in it
how far behind an earlier post any post of a channel is dated, and
`20261227000028` fills it for existing posts, one channel per committed
transaction. It reads each channel's posts once.

`20261227000029` to `20261227000035` add, concurrently, one more partial index
per filter on channel posts, keyed by post id. A member whose history starts
late is read from these, so no hidden post is read.

Browser acceptance binding evidence is an additive, unenrolled expansion.
Its versioned read API, owner-only enrollment transaction, retention and rollback
contract are documented in [browser-acceptance-binding-evidence.md](browser-acceptance-binding-evidence.md).
