-- name: PruneChatRemovalClientStateHistoryForAuthKey :exec
WITH selected_chats AS MATERIALIZED (
    SELECT CAST(value AS INTEGER) AS chat_id
    FROM json_each(sqlc.arg(chat_ids))
GROUP BY CAST(value AS INTEGER)
), ranked AS (
    SELECT history.rowid AS history_rowid,
           row_number() OVER (
               PARTITION BY history.owner_id, history.auth_key_id, history.chat_id
               ORDER BY history.difference_state_date DESC
           ) AS token_rank
    FROM selected_chats
    CROSS JOIN chat_removal_client_state_history AS history
    WHERE history.chat_id = selected_chats.chat_id
      AND history.owner_id = sqlc.arg(owner_id)
      AND history.auth_key_id = sqlc.arg(auth_key_id)
), rows_to_delete AS (
    SELECT history_rowid
    FROM ranked
    WHERE token_rank > sqlc.arg(keep_count)
)
DELETE FROM chat_removal_client_state_history
WHERE rowid IN (SELECT history_rowid FROM rows_to_delete);
