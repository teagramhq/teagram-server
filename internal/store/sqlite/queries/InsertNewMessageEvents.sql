-- name: InsertNewMessageEvents :exec
INSERT INTO message_events (owner_id, pts, type, local_id)
SELECT CAST(owner.value AS INTEGER),
       CAST(pts.value AS INTEGER),
       sqlc.arg(type),
       CAST(local.value AS INTEGER)
FROM json_each(sqlc.arg(owner_ids)) AS owner
LEFT JOIN json_each(sqlc.arg(pts)) AS pts ON pts.key = owner.key
LEFT JOIN json_each(sqlc.arg(local_ids)) AS local ON local.key = owner.key;
