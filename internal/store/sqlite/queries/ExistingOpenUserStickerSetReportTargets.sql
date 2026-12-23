-- name: ExistingOpenUserStickerSetReportTargets :many
WITH requested AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT position,
           max(CASE WHEN field = 1 THEN value END) AS set_id,
           max(CASE WHEN field = 2 THEN value END) AS message_id
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(set_ids))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(message_ids))
    )
    GROUP BY position
)
SELECT report.set_id, report.message_id
FROM requested
CROSS JOIN user_sticker_set_reports AS report
  ON report.set_id = requested.set_id AND report.message_id = requested.message_id
WHERE report.reporter_id = sqlc.arg(reporter_id)
  AND report.message_peer_type = sqlc.arg(message_peer_type)
  AND report.message_peer_id = sqlc.arg(message_peer_id)
  AND report.reason = sqlc.arg(reason)
  AND report.comment = sqlc.arg(comment)
  AND report.status = 'open';
