-- name: InsertChannelAlbumMessages :exec
WITH args AS MATERIALIZED (
    SELECT sqlc.arg(channel_id) AS channel_id,
           CAST(sqlc.arg(local_ids) AS TEXT) AS rows,
           sqlc.arg(from_id) AS from_id,
           sqlc.arg(texts) AS texts,
           sqlc.arg(random_ids) AS random_ids,
           sqlc.arg(file_ids) AS file_ids,
           sqlc.narg(reply_to_msg_id) AS reply_to_msg_id,
           sqlc.arg(grouped_id) AS grouped_id,
           sqlc.narg(post_author) AS post_author,
           sqlc.arg(entities) AS entities,
           sqlc.narg(quote_text) AS quote_text,
           sqlc.arg(quote_entities) AS quote_entities,
           sqlc.narg(quote_offset) AS quote_offset,
           sqlite_now_unix_micros() AS date
)
INSERT INTO channel_messages (
    channel_id,
    local_id,
    from_id,
    message,
    date,
    random_id,
    file_id,
    reply_to_msg_id,
    grouped_id,
    post_author,
    entities,
    quote_text, quote_entities, quote_offset
)
SELECT args.channel_id,
       CAST(json_extract(batch_rows.value, '$[0]') AS INTEGER),
       args.from_id,
       json_extract(batch_rows.value, '$[1]'),
       args.date,
       CAST(json_extract(batch_rows.value, '$[2]') AS INTEGER),
       CAST(json_extract(batch_rows.value, '$[3]') AS INTEGER),
       args.reply_to_msg_id,
       args.grouped_id,
       args.post_author,
       NULLIF(json_extract(batch_rows.value, '$[4]'), ''),
       args.quote_text,
       NULLIF(args.quote_entities, ''),
       args.quote_offset
FROM args, json_each(args.rows) AS batch_rows;
