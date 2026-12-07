-- name: HistoryPageByDateAround :many
WITH shifted_window AS MATERIALIZED (
    SELECT *
    FROM messages
    WHERE owner_id = sqlc.arg(owner_id)
      AND peer_type = sqlc.arg(peer_type)
      AND peer_id = sqlc.arg(peer_id)
      AND deleted = false
      AND (expires_at IS NULL OR expires_at > sqlite_now_unix_micros())
      AND date >= sqlc.arg(offset_date) * 1000000
    ORDER BY date ASC, local_id ASC
    LIMIT min(-sqlc.arg(add_offset), sqlc.arg(lim))
    OFFSET max(0, -sqlc.arg(add_offset) - sqlc.arg(lim))
),
window_state AS MATERIALIZED (
    SELECT count(*) AS row_count
    FROM shifted_window
),
shifted_page AS (
    SELECT window_message.*
    FROM shifted_window AS window_message
    WHERE (SELECT row_count FROM window_state) = min(-sqlc.arg(add_offset), sqlc.arg(lim))
    ORDER BY window_message.date DESC, window_message.local_id DESC
    LIMIT sqlc.arg(lim)
),
older_page AS (
    SELECT page_message.*
    FROM messages AS page_message
    WHERE page_message.owner_id = sqlc.arg(owner_id)
      AND page_message.peer_type = sqlc.arg(peer_type)
      AND page_message.peer_id = sqlc.arg(peer_id)
      AND page_message.deleted = false
      AND (page_message.expires_at IS NULL OR page_message.expires_at > sqlite_now_unix_micros())
      AND (page_message.date, page_message.local_id) < (
          SELECT window_message.date, window_message.local_id
          FROM shifted_window AS window_message
          ORDER BY window_message.date ASC, window_message.local_id ASC
          LIMIT 1
      )
      AND (SELECT row_count FROM window_state) = min(-sqlc.arg(add_offset), sqlc.arg(lim))
    ORDER BY page_message.date DESC, page_message.local_id DESC
    LIMIT max(0, sqlc.arg(lim) + sqlc.arg(add_offset))
),
latest_page AS (
    SELECT page_message.*
    FROM messages AS page_message
    WHERE page_message.owner_id = sqlc.arg(owner_id)
      AND page_message.peer_type = sqlc.arg(peer_type)
      AND page_message.peer_id = sqlc.arg(peer_id)
      AND page_message.deleted = false
      AND (page_message.expires_at IS NULL OR page_message.expires_at > sqlite_now_unix_micros())
      AND (SELECT row_count FROM window_state) < min(-sqlc.arg(add_offset), sqlc.arg(lim))
    ORDER BY page_message.date DESC, page_message.local_id DESC
    LIMIT sqlc.arg(lim)
)
SELECT page_message.*
FROM (
    SELECT * FROM shifted_page
    UNION ALL
    SELECT * FROM older_page
    UNION ALL
    SELECT * FROM latest_page
) AS page_message
ORDER BY page_message.date DESC, page_message.local_id DESC
LIMIT sqlc.arg(lim);
