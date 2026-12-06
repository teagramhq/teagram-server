-- name: HoldChannelUsername :one
UPDATE usernames
SET owner_type = 'channel_hold',
    hold_creator_id = sqlc.arg(creator_id),
    hold_until = sqlite_now_unix_micros() + 7776000000000
WHERE owner_type = 'channel' AND owner_id = sqlc.arg(channel_id)
RETURNING handle;
