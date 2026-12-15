-- name: InsertChannelNewMessageEvents :exec
WITH args AS MATERIALIZED (
    SELECT sqlc.arg(channel_id) AS channel_id,
           CAST(sqlc.arg(pts) AS TEXT) AS rows,
           sqlc.arg(type) AS type,
           sqlc.arg(local_ids) AS local_ids
)
INSERT INTO channel_events (channel_id, pts, type, local_id)
SELECT args.channel_id,
       CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       args.type,
       CAST(json_extract(batch_rows.value, '$[1]') AS INTEGER)
FROM args, json_each(args.rows) AS batch_rows;
