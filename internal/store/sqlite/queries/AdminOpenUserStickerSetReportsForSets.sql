-- name: AdminOpenUserStickerSetReportsForSets :many
WITH requested AS (
    SELECT CAST(key AS INTEGER) AS request_position, CAST(value AS INTEGER) AS set_id
    FROM json_each(sqlc.arg(set_ids))
), page_reports AS (
    -- The page set's offset is applied inside its own ID lookup, so the skipped
    -- prefix is never fetched, sorted or ranked.
    SELECT report.id AS report_id, report.set_id, s.title AS set_title, s.short_name AS set_short_name,
           s.is_live AS set_is_live, report.reporter_id, report.message_peer_type, report.message_peer_id,
           report.message_id, report.reason, report.comment, report.created_at
    FROM requested
    JOIN user_created_sticker_sets s ON s.id = requested.set_id
    JOIN user_sticker_set_reports report
      ON report.id IN (
          SELECT open_report.id
          FROM user_sticker_set_reports open_report
          WHERE open_report.set_id = requested.set_id
            AND open_report.status = 'open'
          ORDER BY open_report.created_at, open_report.id
          LIMIT sqlc.arg(limit_count) OFFSET sqlc.arg(offset_count)
      )
    WHERE requested.set_id = sqlc.arg(page_set_id)

    UNION ALL

    -- Other requested sets read only limit rows, as the Postgres window does.
    SELECT report.id AS report_id, report.set_id, s.title AS set_title, s.short_name AS set_short_name,
           s.is_live AS set_is_live, report.reporter_id, report.message_peer_type, report.message_peer_id,
           report.message_id, report.reason, report.comment, report.created_at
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
)
SELECT report_id, set_id, set_title, set_short_name, set_is_live, reporter_id,
       message_peer_type, message_peer_id, message_id, reason, comment, created_at
FROM page_reports
ORDER BY set_id, created_at, report_id;
