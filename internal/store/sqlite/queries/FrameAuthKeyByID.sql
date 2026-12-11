-- name: FrameAuthKeyByID :one
WITH permanent AS (
    SELECT ak.id AS key_id,
           ak.key_value,
           ak.id AS authorization_id,
           ak.user_id,
           ak.pending_user_id,
           ak.pending_started_at,
           CASE
               WHEN ak.pending_started_at IS NOT NULL
                    AND ak.pending_started_at + sqlc.arg(pending_lifetime_micros) - sqlite_now_unix_micros() > 0
               THEN ak.pending_started_at + sqlc.arg(pending_lifetime_micros) - sqlite_now_unix_micros()
               ELSE 0
           END AS pending_remaining_micros,
           u.login_mode,
           (up.user_id IS NOT NULL) AS has_password,
           0 AS temporary_remaining_micros,
           0 AS temporary
    FROM auth_keys ak
    LEFT JOIN users u ON u.id = ak.user_id
    LEFT JOIN user_passwords up ON up.user_id = ak.user_id
    WHERE ak.id = sqlc.arg(id)
), temporary AS (
    SELECT temp.id AS key_id,
           temp.key_value,
           COALESCE(temp.permanent_auth_key_id, temp.id) AS authorization_id,
           perm.user_id,
           perm.pending_user_id,
           perm.pending_started_at,
           CASE
               WHEN perm.pending_started_at IS NOT NULL
                    AND perm.pending_started_at + sqlc.arg(pending_lifetime_micros) - sqlite_now_unix_micros() > 0
               THEN perm.pending_started_at + sqlc.arg(pending_lifetime_micros) - sqlite_now_unix_micros()
               ELSE 0
           END AS pending_remaining_micros,
           u.login_mode,
           (up.user_id IS NOT NULL) AS has_password,
           CASE
               WHEN temp.expires_at - sqlite_now_unix_micros() > 0
               THEN temp.expires_at - sqlite_now_unix_micros()
               ELSE 0
           END AS temporary_remaining_micros,
           1 AS temporary
    FROM temporary_auth_keys temp
    LEFT JOIN auth_keys perm ON perm.id = temp.permanent_auth_key_id
    LEFT JOIN users u ON u.id = perm.user_id
    LEFT JOIN user_passwords up ON up.user_id = perm.user_id
    WHERE temp.id = sqlc.arg(id)
      AND temp.expires_at > sqlite_now_unix_micros()
      AND (temp.permanent_auth_key_id IS NULL OR perm.id IS NOT NULL)
)
SELECT resolved.key_id, resolved.key_value, resolved.authorization_id,
       resolved.user_id, resolved.pending_user_id, resolved.pending_started_at,
       resolved.pending_remaining_micros, resolved.login_mode,
       resolved.has_password, resolved.temporary_remaining_micros,
       resolved.temporary
FROM (
    SELECT * FROM temporary
    UNION ALL
    SELECT * FROM permanent
) AS resolved
ORDER BY resolved.temporary DESC
LIMIT 1;
