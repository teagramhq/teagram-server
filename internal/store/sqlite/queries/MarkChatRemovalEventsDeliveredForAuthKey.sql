-- name: MarkChatRemovalEventsDeliveredForAuthKey :exec
INSERT INTO chat_removal_client_state (
    owner_id, auth_key_id, chat_id, delivered_at
)
SELECT sqlc.arg(owner_id),
       sqlc.arg(auth_key_id),
       CAST(pending.value AS INTEGER),
       sqlite_now_unix_micros()
FROM json_each(sqlc.arg(chat_ids)) AS pending
WHERE 1
ON CONFLICT (owner_id, auth_key_id, chat_id)
DO UPDATE SET delivered_at = excluded.delivered_at
WHERE chat_removal_client_state.acknowledged_at IS NULL;
