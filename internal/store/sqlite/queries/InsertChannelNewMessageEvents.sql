-- name: InsertChannelNewMessageEvents :exec
INSERT INTO channel_events (channel_id, pts, type, local_id)
SELECT sqlc.arg(channel_id),
       CAST(pts.value AS INTEGER),
       sqlc.arg(type),
       CAST(local.value AS INTEGER)
FROM json_each(sqlc.arg(pts)) AS pts
LEFT JOIN json_each(sqlc.arg(local_ids)) AS local ON local.key = pts.key;
