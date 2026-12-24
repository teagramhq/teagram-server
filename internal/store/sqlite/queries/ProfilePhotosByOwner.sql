-- name: ProfilePhotosByOwner :many
WITH visible AS MATERIALIZED (
    SELECT f.id, f.uploader_id, f.access_hash, f.size, f.mime_type, f.file_name,
           f.stored, f.date, f.subtype_rights, f.media_kind, f.width, f.height,
           d.file_id AS derivative_file_id,
           d.m_width, d.m_height, d.m_size, d.stripped
    FROM user_photos AS up
    JOIN users AS u ON u.id = up.user_id
    JOIN files AS f ON f.id = up.file_id AND f.uploader_id = up.user_id
    LEFT JOIN photo_derivatives AS d ON d.file_id = f.id
    WHERE up.user_id = sqlc.arg(owner_id)
      AND u.deleted_at IS NULL
      AND f.stored = true
      AND f.media_kind = 'photo'
      AND NOT EXISTS (
          SELECT 1 FROM blocked_users AS bu
          WHERE bu.blocker_id = up.user_id
            AND bu.blocked_id = sqlc.arg(viewer_id)
      )
), page AS (
    SELECT *
    FROM visible
    WHERE (sqlc.arg(page_offset) = -1 AND id = sqlc.arg(max_id))
       OR (sqlc.arg(page_offset) >= 0 AND (sqlc.arg(max_id) <= 0 OR id < sqlc.arg(max_id)))
    ORDER BY id DESC
    LIMIT sqlc.arg(page_limit)
    OFFSET MAX(sqlc.arg(page_offset), 0)
), visible_count AS (
    SELECT count(*) AS total FROM visible
)
SELECT COALESCE(page.id, 0) > 0 AS has_photo,
       COALESCE(page.id, 0) AS id,
       COALESCE(page.uploader_id, 0) AS uploader_id,
       COALESCE(page.access_hash, 0) AS access_hash,
       COALESCE(page.size, 0) AS size,
       COALESCE(page.mime_type, '') AS mime_type,
       COALESCE(page.file_name, '') AS file_name,
       COALESCE(page.stored, false) AS stored,
       COALESCE(page.date, 0) AS date,
       page.subtype_rights,
       COALESCE(page.media_kind, '') AS media_kind,
       page.width, page.height,
       page.derivative_file_id, page.m_width, page.m_height, page.m_size,
       page.stripped, visible_count.total
FROM visible_count
LEFT JOIN page ON true
ORDER BY page.id DESC;
