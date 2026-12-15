-- name: InitializeChannelPostSummaries :exec
UPDATE channel_post_summary_state
SET version = 1, ready = 1, expiring_ready = 1
WHERE channel_id = sqlc.arg(p_channel_id);
