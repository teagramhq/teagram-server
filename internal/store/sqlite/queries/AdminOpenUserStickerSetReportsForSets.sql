-- name: AdminOpenUserStickerSetReportsForSets :many
WITH requested AS (
    SELECT CAST(key AS INTEGER) AS request_position, CAST(value AS INTEGER) AS set_id
    FROM json_each(sqlc.arg(set_ids))
), bounded_reports AS (
    -- Only the page set reads past its limit, so an unrelated set in the same
    -- request reads just limit rows, as the PostgreSQL LATERAL window does.
    SELECT requested.request_position, report.id AS report_id, report.set_id, s.title AS set_title,
           s.short_name AS set_short_name, s.is_live AS set_is_live, report.reporter_id,
           report.message_peer_type, report.message_peer_id, report.message_id, report.reason,
           report.comment, report.created_at
    FROM requested
    JOIN user_created_sticker_sets s ON s.id = requested.set_id
    JOIN user_sticker_set_reports report
      ON report.id IN (
          SELECT open_report.id
          FROM user_sticker_set_reports open_report
          WHERE open_report.set_id = requested.set_id
            AND open_report.status = 'open'
          ORDER BY open_report.created_at, open_report.id
          LIMIT sqlc.arg(limit_count)
      )
    WHERE requested.set_id <> sqlc.arg(page_set_id)

    UNION ALL

    SELECT requested.request_position, report.id AS report_id, report.set_id, s.title AS set_title,
           s.short_name AS set_short_name, s.is_live AS set_is_live, report.reporter_id,
           report.message_peer_type, report.message_peer_id, report.message_id, report.reason,
           report.comment, report.created_at
    FROM requested
    JOIN user_created_sticker_sets s ON s.id = requested.set_id
    JOIN user_sticker_set_reports report
      ON report.id IN (
          SELECT open_report.id
          FROM user_sticker_set_reports open_report
          WHERE open_report.set_id = requested.set_id
            AND open_report.status = 'open'
          ORDER BY open_report.created_at, open_report.id
          LIMIT sqlc.arg(offset_count) + sqlc.arg(limit_count)
      )
    WHERE requested.set_id = sqlc.arg(page_set_id)
), ranked AS (
    SELECT report_id, set_id, set_title, set_short_name, set_is_live, reporter_id,
           message_peer_type, message_peer_id, message_id, reason, comment, created_at,
           ROW_NUMBER() OVER (PARTITION BY request_position ORDER BY created_at, report_id) AS row_number
    FROM bounded_reports
)
SELECT report_id, set_id, set_title, set_short_name, set_is_live, reporter_id,
       message_peer_type, message_peer_id, message_id, reason, comment, created_at
FROM ranked
WHERE row_number > CASE WHEN set_id = sqlc.arg(page_set_id) THEN sqlc.arg(offset_count) ELSE 0 END
  AND row_number <= CASE WHEN set_id = sqlc.arg(page_set_id) THEN sqlc.arg(offset_count) ELSE 0 END
                   + sqlc.arg(limit_count)
ORDER BY set_id, created_at, report_id;
