-- name: InsertAlbumMessages :exec
INSERT INTO messages (owner_id, local_id, peer_type, peer_id, from_id, message, out, random_id, peer_local_id,
                      fanout_id, file_id, grouped_id, entities)
SELECT CAST(owner.value AS INTEGER),
       CAST(local.value AS INTEGER),
       sqlc.arg(peer_type),
       CAST(peer.value AS INTEGER),
       sqlc.arg(from_id),
       body.value,
       CAST(outgoing.value AS INTEGER),
       CAST(random.value AS INTEGER),
       CAST(peer_local.value AS INTEGER),
       CAST(fanout.value AS INTEGER),
       CAST(file.value AS INTEGER),
       sqlc.arg(grouped_id),
       NULLIF(entities.value, '')
FROM json_each(sqlc.arg(owner_ids)) AS owner
LEFT JOIN json_each(sqlc.arg(local_ids)) AS local ON local.key = owner.key
LEFT JOIN json_each(sqlc.arg(peer_ids)) AS peer ON peer.key = owner.key
LEFT JOIN json_each(sqlc.arg(texts)) AS body ON body.key = owner.key
LEFT JOIN json_each(sqlc.arg(outs)) AS outgoing ON outgoing.key = owner.key
LEFT JOIN json_each(sqlc.arg(random_ids)) AS random ON random.key = owner.key
LEFT JOIN json_each(sqlc.arg(peer_local_ids)) AS peer_local ON peer_local.key = owner.key
LEFT JOIN json_each(sqlc.arg(fanout_ids)) AS fanout ON fanout.key = owner.key
LEFT JOIN json_each(sqlc.arg(file_ids)) AS file ON file.key = owner.key
LEFT JOIN json_each(sqlc.arg(entities)) AS entities ON entities.key = owner.key;
