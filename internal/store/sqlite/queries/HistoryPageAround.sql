-- name: HistoryPageAround :many
WITH clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS now
), shifted_window AS MATERIALIZED (
    SELECT local_id
    FROM messages
    WHERE owner_id = sqlc.arg(owner_id)
      AND peer_type = sqlc.arg(peer_type)
      AND peer_id = sqlc.arg(peer_id)
      AND deleted = false
      AND (expires_at IS NULL OR expires_at > (SELECT now FROM clock))
      AND local_id >= sqlc.arg(offset_id)
    ORDER BY local_id ASC
    LIMIT max(0, -sqlc.arg(add_offset))
)
SELECT
    m.owner_id,
    m.local_id,
    m.peer_id,
    m.from_id,
    m.date,
    m.message,
    m.out,
    m.edit_date,
    m.deleted,
    m.random_id,
    m.peer_local_id,
    m.peer_type,
    m.fanout_id,
    m.action_type,
    m.action_user_id,
    m.file_id,
    m.reply_to_msg_id,
    m.fwd_from_id,
    m.fwd_date,
    m.fwd_channel_id,
    m.fwd_channel_post,
    m.message_tsv,
    m.reply_to_trusted,
    m.grouped_id,
    m.fwd_post_author,
    m.ttl_period,
    m.expires_at,
    m.entities,
    m.sticker_document_id,
    m.quote_text,
    m.quote_entities,
    m.quote_offset,
    m.media_kinds
FROM messages AS m
WHERE m.owner_id = sqlc.arg(owner_id)
  AND m.peer_type = sqlc.arg(peer_type)
  AND m.peer_id = sqlc.arg(peer_id)
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > (SELECT now FROM clock))
  AND m.local_id <= COALESCE(
      (SELECT max(local_id) FROM shifted_window
       HAVING count(*) = -sqlc.arg(add_offset)),
      9223372036854775807
  )
ORDER BY m.local_id DESC
LIMIT sqlc.arg(lim);
