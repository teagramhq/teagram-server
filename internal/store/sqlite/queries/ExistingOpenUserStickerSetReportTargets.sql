-- name: ExistingOpenUserStickerSetReportTargets :many
WITH requested AS MATERIALIZED (
    SELECT CAST(set_targets.value AS INTEGER) AS set_id,
           CAST(message_targets.value AS INTEGER) AS message_id
    FROM json_each(sqlc.arg(set_ids)) AS set_targets
    JOIN json_each(sqlc.arg(message_ids)) AS message_targets
      ON message_targets.key = set_targets.key
)
SELECT report.set_id, report.message_id
FROM user_sticker_set_reports AS report
JOIN requested ON requested.set_id = report.set_id AND requested.message_id = report.message_id
WHERE report.reporter_id = sqlc.arg(reporter_id)
  AND report.message_peer_type = sqlc.arg(message_peer_type)
  AND report.message_peer_id = sqlc.arg(message_peer_id)
  AND report.reason = sqlc.arg(reason)
  AND report.comment = sqlc.arg(comment)
  AND report.status = 'open';
