-- name: DeleteExpiredUserStickerSetReports :execrows
DELETE FROM user_sticker_set_reports
WHERE id IN (
    SELECT id
    FROM user_sticker_set_reports
    WHERE status <> 'open'
      AND closed_at < sqlite_now_unix_micros() - 15552000000000
    ORDER BY closed_at, id
    LIMIT sqlc.arg(batch_size)
);
