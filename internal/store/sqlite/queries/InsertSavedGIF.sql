-- name: InsertSavedGIF :execrows
-- Message expiry and saved_at use statement time; channel bans use transaction time.
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_statement_at_unix_micros), sqlite_now_unix_micros()) AS at,
           COALESCE(sqlc.narg(test_transaction_at_unix_micros), sqlite_now_unix_micros()) AS transaction_at
)
INSERT INTO saved_gifs (owner_id, file_id, saved_at)
SELECT ?1, file.id,
       sqlite_greatest(
           clock.at,
           COALESCE(
               (SELECT max(saved_at) + 1 FROM saved_gifs WHERE owner_id = ?1),
               clock.at
           )
       )
FROM files AS file
CROSS JOIN clock
WHERE file.id = ?2
  AND file.access_hash = ?3
  AND file.stored = 1
  AND file.media_kind = 'document'
  AND sqlite_text_array_contains(file.subtype_rights, 'send_gifs')
  AND file.mime_type IN ('video/mp4', 'image/gif')
  AND (
      EXISTS (
          SELECT 1 FROM messages AS message
          WHERE message.owner_id = ?1
            AND message.file_id <> 0
            AND message.file_id = file.id
            AND message.deleted = 0
            AND (message.expires_at IS NULL OR message.expires_at > clock.at)
      )
      OR EXISTS (
          SELECT 1
          FROM channel_messages AS message
          JOIN channel_participants AS participant
            ON participant.channel_id = message.channel_id
           AND participant.user_id = ?1
          JOIN users AS viewer ON viewer.id = participant.user_id AND viewer.deleted_at IS NULL
          WHERE message.file_id = file.id
            AND message.deleted = 0
            AND message.local_id > participant.available_min_id
            AND (message.expires_at IS NULL OR message.expires_at > clock.at)
            AND (participant.banned_until IS NULL OR participant.banned_until <= clock.transaction_at)
      )
  )
ON CONFLICT (owner_id, file_id) DO UPDATE SET saved_at = excluded.saved_at;
