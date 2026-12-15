-- name: UpsertChatAdminEventRecipients :exec
INSERT INTO chat_admin_event_recipients (owner_id, chat_id, target_id, event_id)
SELECT CAST(recipient.value AS INTEGER),
       sqlc.arg(chat_id),
       sqlc.arg(target_id),
       sqlc.arg(event_id)
FROM json_each(sqlc.arg(owner_ids)) AS recipient
WHERE 1
ON CONFLICT (owner_id, chat_id, target_id)
DO UPDATE SET event_id = excluded.event_id;
