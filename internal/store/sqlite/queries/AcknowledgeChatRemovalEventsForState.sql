-- The generated SQLite method applies the acknowledgement update and returns
-- these rows in one write transaction.
-- name: AcknowledgeChatRemovalEventsForState :many
SELECT state_rows.chat_id, state_rows.resume_date
FROM (
    SELECT history.chat_id, history.resume_date
    FROM chat_removal_client_state_history AS history
    WHERE history.owner_id = sqlc.arg(owner_id)
      AND history.auth_key_id = sqlc.arg(auth_key_id)
      AND history.difference_state_date = sqlc.arg(difference_state_date)
      AND history.difference_state_pts <= sqlc.arg(request_pts)
      AND history.difference_state_qts <= sqlc.arg(request_qts)
    UNION ALL
    SELECT client_state.chat_id, client_state.resume_date
    FROM chat_removal_client_state AS client_state
    WHERE client_state.owner_id = sqlc.arg(owner_id)
      AND client_state.auth_key_id = sqlc.arg(auth_key_id)
      AND client_state.difference_state_date = sqlc.arg(difference_state_date)
      AND client_state.difference_state_pts <= sqlc.arg(request_pts)
      AND client_state.difference_state_qts <= sqlc.arg(request_qts)
) AS state_rows
ORDER BY state_rows.chat_id;
