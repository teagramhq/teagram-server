-- name: ReserveChatRemovalDifferenceStateDateForAuthKey :one
INSERT INTO chat_removal_difference_state_tokens AS token_state (
    owner_id, auth_key_id, last_state_date
)
VALUES (
    sqlc.arg(owner_id),
    sqlc.arg(auth_key_id),
    max(
        sqlc.arg(candidate_date),
        COALESCE((
            SELECT MAX(difference_state_date)
            FROM chat_removal_client_state
            WHERE owner_id = sqlc.arg(owner_id)
              AND auth_key_id = sqlc.arg(auth_key_id)
        ), 0) + 1
    )
)
ON CONFLICT (owner_id, auth_key_id)
DO UPDATE SET last_state_date = max(token_state.last_state_date + 1, excluded.last_state_date)
RETURNING last_state_date;
