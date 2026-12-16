-- name: InsertAlbumMessages :exec
WITH args AS MATERIALIZED (
    SELECT CAST(sqlc.arg(owner_ids) AS TEXT) AS rows,
           sqlc.arg(local_ids) AS local_ids,
           sqlc.arg(peer_type) AS peer_type,
           sqlc.arg(peer_ids) AS peer_ids,
           sqlc.arg(from_id) AS from_id,
           sqlc.arg(texts) AS texts,
           sqlc.arg(outs) AS outs,
           sqlc.arg(random_ids) AS random_ids,
           sqlc.arg(peer_local_ids) AS peer_local_ids,
           sqlc.arg(fanout_ids) AS fanout_ids,
           sqlc.arg(file_ids) AS file_ids,
           sqlc.arg(grouped_id) AS grouped_id,
           sqlc.arg(entities) AS entities,
           sqlite_now_unix_micros() AS date
)
INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, random_id, peer_local_id, date,
                      fanout_id, file_id, grouped_id, entities)
SELECT CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[1]') AS INTEGER),
       args.peer_type,
       CAST(json_extract(batch_rows.value, '$[2]') AS INTEGER),
       args.from_id,
       json_extract(batch_rows.value, '$[3]'),
       CAST(json_extract(batch_rows.value, '$[4]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[5]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[6]') AS INTEGER),
       args.date,
       CAST(json_extract(batch_rows.value, '$[7]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[8]') AS INTEGER),
       args.grouped_id,
       NULLIF(json_extract(batch_rows.value, '$[9]'), '')
FROM args, json_each(args.rows) AS batch_rows;
