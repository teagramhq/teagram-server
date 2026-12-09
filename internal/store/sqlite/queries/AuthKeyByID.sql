-- name: AuthKeyByID :one
SELECT ak.id, ak.key_value, ak.user_id, ak.created_at, ak.last_seen_at, ak.ever_bound_at,
       ak.pending_user_id,
       ak.pending_started_at,
       max(0, COALESCE(
           ak.pending_started_at + sqlc.arg(pending_lifetime_micros)
               - sqlite_now_unix_micros(),
           0
       )) AS pending_remaining_micros,
       u.login_mode,
       (up.user_id IS NOT NULL) AS has_password
FROM auth_keys ak
LEFT JOIN users u ON u.id = ak.user_id
LEFT JOIN user_passwords up ON up.user_id = ak.user_id
WHERE ak.id = sqlc.arg(id);
