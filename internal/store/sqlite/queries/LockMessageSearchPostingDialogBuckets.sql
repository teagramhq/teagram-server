-- name: LockMessageSearchPostingDialogBuckets :one
SELECT true AS locked
WHERE COALESCE(json_array_length(sqlc.arg(owner_ids)), 0) >= 0
  AND COALESCE(json_array_length(sqlc.arg(peer_types)), 0) >= 0
  AND COALESCE(json_array_length(sqlc.arg(peer_ids)), 0) >= 0;
