-- name: InsertChannelForwardMessages :exec
WITH args AS MATERIALIZED (
    SELECT sqlc.arg(channel_id) AS channel_id,
           CAST(sqlc.arg(local_ids) AS TEXT) AS rows,
           sqlc.arg(from_id) AS from_id,
           sqlc.arg(texts) AS texts,
           sqlc.arg(random_ids) AS random_ids,
           sqlc.arg(file_ids) AS file_ids,
           sqlc.arg(sticker_document_ids) AS sticker_document_ids,
           sqlc.arg(grouped_ids) AS grouped_ids,
           sqlc.narg(post_author) AS post_author,
           sqlc.arg(fwd_from_ids) AS fwd_from_ids,
           sqlc.arg(fwd_dates) AS fwd_dates,
           sqlc.arg(fwd_channel_ids) AS fwd_channel_ids,
           sqlc.arg(fwd_channel_posts) AS fwd_channel_posts,
           sqlc.arg(fwd_post_authors) AS fwd_post_authors,
           sqlite_now_unix_micros() AS date
)
INSERT INTO channel_messages (
    channel_id, local_id, from_id, message, date, random_id, file_id, sticker_document_id, grouped_id, post_author,
    fwd_from_id, fwd_date, fwd_channel_id, fwd_channel_post, fwd_post_author
)
SELECT args.channel_id,
       CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       args.from_id,
       json_extract(batch_rows.value, '$[1]'),
       args.date,
       CAST(json_extract(batch_rows.value, '$[2]') AS INTEGER),
       NULLIF(CAST(json_extract(batch_rows.value, '$[3]') AS INTEGER), 0),
       NULLIF(CAST(json_extract(batch_rows.value, '$[4]') AS INTEGER), 0),
       NULLIF(CAST(json_extract(batch_rows.value, '$[5]') AS INTEGER), 0),
       args.post_author,
       NULLIF(CAST(json_extract(batch_rows.value, '$[6]') AS INTEGER), 0),
       CAST(json_extract(batch_rows.value, '$[7]') AS INTEGER),
       NULLIF(CAST(json_extract(batch_rows.value, '$[8]') AS INTEGER), 0),
       NULLIF(CAST(json_extract(batch_rows.value, '$[9]') AS INTEGER), 0),
       NULLIF(json_extract(batch_rows.value, '$[10]'), '')
FROM args, json_each(args.rows) AS batch_rows;
