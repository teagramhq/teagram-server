-- name: CountAllFilteredChannelPosts :many
SELECT 1 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 1) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND f.media_kind = 'document')
UNION ALL
SELECT 2 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 2) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND f.media_kind = 'photo')
UNION ALL
SELECT 3 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 4) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND CASE WHEN instr(post.message, '.') > 0 OR instr(post.message, '://') > 0
    THEN sqlite_message_has_url(post.message)
    ELSE false END
UNION ALL
SELECT 4 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 8) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_videos') )
UNION ALL
SELECT 5 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 16) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_gifs') )
UNION ALL
SELECT 6 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 32) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND false
UNION ALL
SELECT 7 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 64) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND (sqlite_text_array_contains(f.subtype_rights, 'send_roundvideos') OR sqlite_text_array_contains(f.subtype_rights, 'send_voices')) )
UNION ALL
SELECT 8 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 128) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND sqlite_text_array_contains(f.subtype_rights, 'send_audios') )
UNION ALL
SELECT 9 AS filter, count(*) AS count
FROM channel_messages post
WHERE (sqlc.arg(filter_mask) & 256) <> 0
  AND post.channel_id = sqlc.arg(channel_id)
  AND post.deleted = false
  AND (post.expires_at IS NULL OR post.expires_at > sqlite_now_unix_micros())
  AND post.action_type = 0
  AND EXISTS (SELECT 1 FROM channel_participants cp WHERE cp.channel_id = post.channel_id
  AND cp.user_id = sqlc.arg(owner_id)
  AND post.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= sqlite_now_unix_micros()))
  AND post.file_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM files f WHERE f.id = post.file_id
  AND f.stored = true
  AND (f.media_kind = 'photo' OR sqlite_text_array_contains(f.subtype_rights, 'send_videos')));
