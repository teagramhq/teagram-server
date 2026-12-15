-- name: MarkChatRemovalEventsIssuedForAuthKey :exec
INSERT INTO chat_removal_client_state (
    owner_id, auth_key_id, chat_id, delivered_at,
    difference_state_pts, difference_state_qts, difference_state_date, resume_date
)
SELECT sqlc.arg(owner_id),
       sqlc.arg(auth_key_id),
       CAST(pending.value AS INTEGER),
       sqlite_now_unix_micros(),
       sqlc.arg(difference_state_pts),
       sqlc.arg(difference_state_qts),
       sqlc.arg(difference_state_date),
       sqlc.arg(resume_date)
FROM json_each(sqlc.arg(chat_ids)) AS pending
WHERE 1
ON CONFLICT (owner_id, auth_key_id, chat_id)
DO UPDATE SET delivered_at = excluded.delivered_at,
              difference_state_pts = excluded.difference_state_pts,
              difference_state_qts = excluded.difference_state_qts,
              difference_state_date = excluded.difference_state_date,
              resume_date = excluded.resume_date;
