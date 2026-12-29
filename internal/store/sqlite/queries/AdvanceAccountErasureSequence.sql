-- name: AdvanceAccountErasureSequence :exec
-- An explicit seq already moves AUTOINCREMENT past itself.
SELECT CAST(sqlc.arg(seq) AS INTEGER);
