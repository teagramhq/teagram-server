-- name: InitializeChannelPostExpiringSummaries :one
UPDATE channel_post_summary_state
SET expiring_ready = 1
WHERE channel_id = sqlc.arg(p_channel_id)
  AND version = 1
  AND ready = 1
  AND expiring_ready = 0
RETURNING 1 = 1 AS initialized;
