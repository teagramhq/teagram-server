-- name: InsertAccountErasure :exec
INSERT INTO account_erasures (user_id, deleted_at)
VALUES (sqlc.arg(user_id), sqlc.arg(deleted_at)::timestamptz);

-- RestoreAccountErasure writes back a record the journal holds and the database
-- lost, under its original sequence.
-- name: RestoreAccountErasure :exec
INSERT INTO account_erasures (seq, user_id, deleted_at, flushed)
VALUES (sqlc.arg(seq), sqlc.arg(user_id), sqlc.arg(deleted_at)::timestamptz, true);

-- name: CountAccountErasuresForUser :one
SELECT count(*) FROM account_erasures
WHERE user_id = sqlc.arg(user_id);

-- name: CountAccountErasuresBySeq :one
SELECT count(*) FROM account_erasures
WHERE seq = sqlc.arg(seq);

-- name: AccountErasures :many
SELECT seq, user_id, deleted_at, flushed FROM account_erasures
ORDER BY seq;

-- name: PendingAccountErasures :many
SELECT seq, user_id, deleted_at, flushed FROM account_erasures
WHERE NOT flushed
ORDER BY seq;

-- name: MarkAccountErasureFlushed :exec
UPDATE account_erasures SET flushed = true
WHERE seq = sqlc.arg(seq);

-- InsertUserTombstone claims the id of an account that was created and erased
-- after the restore point, so it is never issued again.
-- name: InsertUserTombstone :exec
INSERT INTO users (id, first_name, deleted_at)
VALUES (sqlc.arg(user_id), '', sqlc.arg(deleted_at)::timestamptz);

-- AdvanceUserIDSequence moves the sequence past user_id and never back.
-- name: AdvanceUserIDSequence :exec
SELECT setval('users_id_seq', GREATEST(nextval('users_id_seq'), sqlc.arg(user_id)::bigint));

-- name: AdvanceAccountErasureSequence :exec
SELECT setval('account_erasures_seq_seq', GREATEST(nextval('account_erasures_seq_seq'), sqlc.arg(seq)::bigint));

-- name: AccountErasureState :one
SELECT beat, last_restore_at FROM account_erasure_state
WHERE singleton_id = 1;

-- RaiseAccountErasureBeat never lowers the heartbeat another replica advanced.
-- name: RaiseAccountErasureBeat :exec
INSERT INTO account_erasure_state (singleton_id, beat)
VALUES (1, sqlc.arg(beat))
ON CONFLICT (singleton_id) DO UPDATE SET beat = GREATEST(account_erasure_state.beat, excluded.beat);

-- name: AdvanceAccountErasureBeat :one
INSERT INTO account_erasure_state (singleton_id, beat)
VALUES (1, 1)
ON CONFLICT (singleton_id) DO UPDATE SET beat = account_erasure_state.beat + 1
RETURNING beat;

-- RecordAccountErasureRestore stamps a detected restore with database time.
-- name: RecordAccountErasureRestore :exec
INSERT INTO account_erasure_state (singleton_id, beat, last_restore_at)
VALUES (1, 0, now())
ON CONFLICT (singleton_id) DO UPDATE SET last_restore_at = excluded.last_restore_at;
