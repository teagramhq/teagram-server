-- name: InsertNewMessageEvents :exec
WITH args AS MATERIALIZED (
    SELECT CAST(sqlc.arg(owner_ids) AS TEXT) AS rows,
           sqlc.arg(pts) AS pts,
           sqlc.arg(type) AS type,
           sqlc.arg(local_ids) AS local_ids
)
INSERT INTO message_events (owner_id, pts, type, local_id)
SELECT CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[1]') AS INTEGER),
       args.type,
       CAST(json_extract(batch_rows.value, '$[2]') AS INTEGER)
FROM args, json_each(args.rows) AS batch_rows;
