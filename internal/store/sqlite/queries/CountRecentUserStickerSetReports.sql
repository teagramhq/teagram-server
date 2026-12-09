-- name: CountRecentUserStickerSetReports :one
SELECT count(*) FROM user_sticker_set_reports
WHERE reporter_id = sqlc.arg(reporter_id)
  AND created_at > sqlite_now_unix_micros() - 3600000000;
