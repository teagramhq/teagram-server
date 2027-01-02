-- name: AdvanceUserIDSequence :exec
-- A user id is the highest rowid plus one, and tombstone rows are never
-- deleted, so the replayed row has already moved allocation past it.
SELECT CAST(sqlc.arg(user_id) AS INTEGER);
