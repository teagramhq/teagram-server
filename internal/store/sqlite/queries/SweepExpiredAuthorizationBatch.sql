-- name: SweepExpiredAuthorizationBatch :many
WITH clock AS MATERIALIZED (
    SELECT COALESCE(sqlc.narg(test_transaction_at_unix_micros), sqlite_now_unix_micros()) AS at
), expired AS MATERIALIZED (
    SELECT auth_key.id, auth_key.user_id
    FROM auth_keys AS auth_key
    JOIN users AS user ON user.id = auth_key.user_id
    CROSS JOIN clock
    WHERE auth_key.user_id IS NOT NULL
      AND auth_key.last_seen_at < clock.at - user.authorization_ttl_days * 86400000000
      AND NOT (
          user.login_mode = 'username'
          AND NOT EXISTS (
              SELECT 1 FROM user_passwords AS password
              WHERE password.user_id = user.id
          )
      )
    ORDER BY auth_key.last_seen_at, auth_key.id
    LIMIT max(0, sqlc.arg(batch))
)
UPDATE auth_keys AS auth_key
SET user_id = NULL, pending_user_id = NULL, pending_started_at = NULL,
    device_model = NULL, platform = NULL, system_version = NULL,
    api_id = NULL, app_version = NULL, ip = NULL
WHERE auth_key.id IN (SELECT id FROM expired)
  AND EXISTS (
    SELECT 1 FROM expired
    WHERE expired.id = auth_key.id AND expired.user_id = auth_key.user_id
)
RETURNING id, (SELECT user_id FROM expired WHERE expired.id = auth_keys.id) AS user_id;
