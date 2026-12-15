-- name: InsertChannelAlbumMessages :exec
INSERT INTO channel_messages (
    channel_id, local_id, from_id, message, random_id, file_id, reply_to_msg_id, grouped_id, post_author, entities
)
SELECT sqlc.arg(channel_id),
       CAST(local.value AS INTEGER),
       sqlc.arg(from_id),
       body.value,
       CAST(random.value AS INTEGER),
       CAST(file.value AS INTEGER),
       sqlc.narg(reply_to_msg_id),
       sqlc.arg(grouped_id),
       sqlc.narg(post_author),
       NULLIF(entities.value, '')
FROM json_each(sqlc.arg(local_ids)) AS local
LEFT JOIN json_each(sqlc.arg(texts)) AS body ON body.key = local.key
LEFT JOIN json_each(sqlc.arg(random_ids)) AS random ON random.key = local.key
LEFT JOIN json_each(sqlc.arg(file_ids)) AS file ON file.key = local.key
LEFT JOIN json_each(sqlc.arg(entities)) AS entities ON entities.key = local.key;
