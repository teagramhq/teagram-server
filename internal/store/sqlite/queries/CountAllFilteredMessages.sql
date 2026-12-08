-- name: CountAllFilteredMessages :many
SELECT 1 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 1) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND f.media_kind = 'document')
UNION ALL
SELECT 2 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 2) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND f.media_kind = 'photo')
UNION ALL
SELECT 3 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 4) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND CASE WHEN instr(m.message, '.') > 0 OR instr(m.message, '://') > 0
    THEN sqlite_message_has_url(m.message)
    ELSE false END
UNION ALL
SELECT 4 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 8) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_videos') )
UNION ALL
SELECT 5 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 16) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_gifs') )
UNION ALL
SELECT 6 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 32) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND EXISTS (SELECT 1 FROM poll_message_copies pmc WHERE pmc.owner_id = m.owner_id
  AND pmc.local_id = m.local_id)
UNION ALL
SELECT 7 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 64) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND (sqlite_text_array_contains(f.subtype_rights, 'send_roundvideos') OR sqlite_text_array_contains(f.subtype_rights, 'send_voices')) )
UNION ALL
SELECT 8 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 128) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_audios') )
UNION ALL
SELECT 9 AS filter, count(*) AS count
FROM messages m
WHERE (sqlc.arg(filter_mask) & 256) <> 0
  AND m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.peer_type IN (1, 2)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > sqlite_now_unix_micros())
  AND (m.peer_type <> 2 OR EXISTS (SELECT 1 FROM chat_participants cp WHERE cp.chat_id = m.peer_id
  AND cp.user_id = m.owner_id))
  AND m.file_id <> 0
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = m.file_id
  AND f.stored = true
  AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos')));
