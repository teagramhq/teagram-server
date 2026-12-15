-- name: PruneChatRemovalClientStateHistoryForAuthKey :exec
WITH selected_chats AS (
    SELECT CAST(value AS INTEGER) AS chat_id
    FROM json_each(sqlc.arg(chat_ids))
GROUP BY CAST(value AS INTEGER)
), ranked AS (
    SELECT history.owner_id,
           history.auth_key_id,
           history.chat_id,
           history.difference_state_date,
           row_number() OVER (
               PARTITION BY history.owner_id, history.auth_key_id, history.chat_id
               ORDER BY history.difference_state_date DESC
           ) AS token_rank
    FROM chat_removal_client_state_history AS history
    JOIN selected_chats ON selected_chats.chat_id = history.chat_id
    WHERE history.owner_id = sqlc.arg(owner_id)
      AND history.auth_key_id = sqlc.arg(auth_key_id)
)
DELETE FROM chat_removal_client_state_history AS history
WHERE history.owner_id = sqlc.arg(owner_id)
  AND history.auth_key_id = sqlc.arg(auth_key_id)
  AND EXISTS (
      SELECT 1
      FROM ranked
      WHERE ranked.owner_id = history.owner_id
        AND ranked.auth_key_id = history.auth_key_id
        AND ranked.chat_id = history.chat_id
        AND ranked.difference_state_date = history.difference_state_date
        AND ranked.token_rank > sqlc.arg(keep_count)
  );
