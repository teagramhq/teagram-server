-- name: SaveAuthKey :exec
INSERT INTO auth_keys (id, key_value)
VALUES ($1, $2)
ON CONFLICT (id) DO UPDATE
  SET key_value = EXCLUDED.key_value,
      last_seen_at = now();

-- name: SaveTemporaryAuthKey :exec
WITH db_clock AS MATERIALIZED (
    SELECT clock_timestamp() AS created_at
)
INSERT INTO temporary_auth_keys (id, key_value, created_at, expires_at)
SELECT sqlc.arg(id), sqlc.arg(key_value), db_clock.created_at,
       db_clock.created_at + LEAST(sqlc.arg(expires_in_seconds)::bigint, 86400) * interval '1 second'
FROM db_clock
ON CONFLICT (id) DO UPDATE
SET key_value = EXCLUDED.key_value,
    created_at = EXCLUDED.created_at,
    expires_at = EXCLUDED.expires_at;

-- name: PermanentAuthKeyValue :one
-- Loads only permanent rows: a temporary key ID never verifies a bind as its
-- own permanent key.
SELECT key_value
FROM auth_keys
WHERE id = sqlc.arg(id);

-- name: TemporaryAuthKeyPermanentLink :one
SELECT permanent_auth_key_id
FROM temporary_auth_keys
WHERE id = sqlc.arg(id);

-- The account a permanent key is bound or password-pending for, 0 if none.
-- name: AuthKeyOwner :one
SELECT COALESCE(user_id, pending_user_id, 0)::bigint AS owner_id
FROM auth_keys
WHERE id = sqlc.arg(id);

-- name: BindTemporaryAuthKey :execrows
-- One conditional write: an unbound, unexpired temporary key takes the permanent
-- key and never outlives its stored expiry.
UPDATE temporary_auth_keys
SET permanent_auth_key_id = sqlc.arg(permanent_auth_key_id),
    expires_at = LEAST(expires_at, to_timestamp(sqlc.arg(expires_at_unix)::bigint))
WHERE temporary_auth_keys.id = sqlc.arg(id)
  AND permanent_auth_key_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM auth_keys AS permanent
      JOIN users AS owner ON owner.id = permanent.user_id
      WHERE permanent.id = sqlc.arg(permanent_auth_key_id)
        AND owner.deleted_at IS NOT NULL
  )
  AND expires_at > clock_timestamp()
  AND to_timestamp(sqlc.arg(expires_at_unix)::bigint) > clock_timestamp();

-- name: FrameAuthKeyByID :one
WITH permanent AS (
    SELECT ak.id AS key_id,
           ak.key_value,
           ak.id AS authorization_id,
           ak.user_id,
           ak.pending_user_id,
           ak.pending_started_at,
           GREATEST(
               0::bigint,
               COALESCE(
                   FLOOR(EXTRACT(EPOCH FROM (
                       ak.pending_started_at
                       + (sqlc.arg(pending_lifetime_micros)::bigint * interval '1 microsecond')
                       - clock_timestamp()
                   )) * 1000000)::bigint,
                   0::bigint
               )
           )::bigint AS pending_remaining_micros,
           u.login_mode,
           (up.user_id IS NOT NULL) AS has_password,
           0::bigint AS temporary_remaining_micros,
           FALSE AS temporary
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
           GREATEST(
               0::bigint,
               COALESCE(
                   FLOOR(EXTRACT(EPOCH FROM (
                       perm.pending_started_at
                       + (sqlc.arg(pending_lifetime_micros)::bigint * interval '1 microsecond')
                       - clock_timestamp()
                   )) * 1000000)::bigint,
                   0::bigint
               )
           )::bigint AS pending_remaining_micros,
           u.login_mode,
           (up.user_id IS NOT NULL) AS has_password,
           GREATEST(
               0::bigint,
               FLOOR(EXTRACT(EPOCH FROM (
                   temp.expires_at - clock_timestamp()
               )) * 1000000)::bigint
           ) AS temporary_remaining_micros,
           TRUE AS temporary
    FROM temporary_auth_keys temp
    LEFT JOIN auth_keys perm ON perm.id = temp.permanent_auth_key_id
    LEFT JOIN users u ON u.id = perm.user_id
    LEFT JOIN user_passwords up ON up.user_id = perm.user_id
    WHERE temp.id = sqlc.arg(id)
      AND temp.expires_at > clock_timestamp()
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

-- name: AuthKeyByID :one
SELECT ak.id, ak.key_value, ak.user_id, ak.created_at, ak.last_seen_at, ak.ever_bound_at,
       ak.pending_user_id,
       ak.pending_started_at,
       GREATEST(
           0::bigint,
           COALESCE(
               FLOOR(EXTRACT(EPOCH FROM (
                   ak.pending_started_at
                   + (sqlc.arg(pending_lifetime_micros)::bigint * interval '1 microsecond')
                   - clock_timestamp()
               )) * 1000000)::bigint,
               0::bigint
           )
       )::bigint AS pending_remaining_micros,
       u.login_mode,
       (up.user_id IS NOT NULL) AS has_password
FROM auth_keys ak
LEFT JOIN users u ON u.id = ak.user_id
LEFT JOIN user_passwords up ON up.user_id = ak.user_id
WHERE ak.id = sqlc.arg(id);

-- name: BindAuthKeyUser :execrows
UPDATE auth_keys
SET user_id = $2, ever_bound_at = COALESCE(ever_bound_at, clock_timestamp()),
    pending_user_id = NULL, pending_started_at = NULL,
    device_model = NULL, platform = NULL, system_version = NULL,
    api_id = NULL, app_version = NULL, ip = NULL
WHERE auth_keys.id = $1
  AND EXISTS (SELECT 1 FROM users WHERE users.id = $2 AND deleted_at IS NULL);

-- name: BindAuthKeyUserWithMetadata :execrows
UPDATE auth_keys
SET user_id = sqlc.arg(user_id), ever_bound_at = COALESCE(ever_bound_at, clock_timestamp()),
    pending_user_id = NULL, pending_started_at = NULL,
    device_model = sqlc.arg(device_model), platform = sqlc.arg(platform),
    system_version = sqlc.arg(system_version), api_id = sqlc.arg(api_id),
    app_version = sqlc.arg(app_version), ip = sqlc.arg(ip)
WHERE auth_keys.id = sqlc.arg(id)
  AND EXISTS (SELECT 1 FROM users WHERE users.id = sqlc.arg(user_id) AND deleted_at IS NULL);

-- name: LockUnboundAuthKey :one
-- Locks the key admission will bind, rejecting keys already authorized. A
-- pending password challenge is cleared by the same transaction when signup
-- binds the still-unbound key.
SELECT id FROM auth_keys
WHERE id = $1 AND user_id IS NULL
FOR UPDATE;

-- name: TouchAuthKey :exec
UPDATE auth_keys
SET last_seen_at = now(),
    ip = CASE WHEN sqlc.arg(store_ip)::boolean THEN ip ELSE NULL END
WHERE id = sqlc.arg(id);

-- name: TouchAuthKeyWithIP :exec
UPDATE auth_keys
SET last_seen_at = now(),
    ip = CASE
        WHEN sqlc.narg(ip)::text IS NULL THEN NULL
        WHEN user_id IS NULL THEN NULL
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0) THEN sqlc.narg(ip)::text
        ELSE ip
    END,
    device_model = CASE
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0)
            AND sqlc.arg(update_metadata)::boolean
            AND device_model IS DISTINCT FROM sqlc.arg(device_model)::text
        THEN sqlc.arg(device_model)::text ELSE device_model
    END,
    platform = CASE
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0)
            AND sqlc.arg(update_metadata)::boolean
            AND platform IS DISTINCT FROM sqlc.arg(platform)::text
        THEN sqlc.arg(platform)::text ELSE platform
    END,
    system_version = CASE
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0)
            AND sqlc.arg(update_metadata)::boolean
            AND system_version IS DISTINCT FROM sqlc.arg(system_version)::text
        THEN sqlc.arg(system_version)::text ELSE system_version
    END,
    api_id = CASE
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0)
            AND sqlc.arg(update_metadata)::boolean
            AND api_id IS DISTINCT FROM sqlc.arg(api_id)::integer
        THEN sqlc.arg(api_id)::integer ELSE api_id
    END,
    app_version = CASE
        WHEN user_id = NULLIF(sqlc.arg(expected_user_id)::bigint, 0)
            AND sqlc.arg(update_metadata)::boolean
            AND app_version IS DISTINCT FROM sqlc.arg(app_version)::text
        THEN sqlc.arg(app_version)::text ELSE app_version
    END
WHERE id = sqlc.arg(id);

-- name: DeleteAuthKey :exec
DELETE FROM auth_keys WHERE id = $1;

-- name: ResetAuthorization :execrows
UPDATE auth_keys
SET user_id = NULL, pending_user_id = NULL, pending_started_at = NULL,
    device_model = NULL, platform = NULL, system_version = NULL,
    api_id = NULL, app_version = NULL, ip = NULL
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(owner_id);

-- name: UnbindAuthKeyForLogout :one
WITH target AS MATERIALIZED (
    SELECT auth_key.id, auth_key.user_id
    FROM auth_keys AS auth_key
    WHERE auth_key.id = sqlc.arg(id)
    FOR UPDATE
), unbound AS (
    UPDATE auth_keys AS key
    SET user_id = NULL, pending_user_id = NULL, pending_started_at = NULL,
        device_model = NULL, platform = NULL, system_version = NULL,
        api_id = NULL, app_version = NULL, ip = NULL
    FROM target
    WHERE key.id = target.id
    RETURNING target.user_id
)
SELECT COALESCE(unbound.user_id, 0)::bigint AS user_id
FROM unbound;

-- name: AuthKeysByUser :many
SELECT * FROM auth_keys WHERE user_id = $1;

-- name: SetAuthorizationTTLDays :execrows
UPDATE users
SET authorization_ttl_days = sqlc.arg(authorization_ttl_days)
WHERE id = sqlc.arg(user_id);

-- name: AuthorizationTTLDaysByUser :one
SELECT authorization_ttl_days
FROM users
WHERE id = sqlc.arg(user_id);

-- name: TouchBoundAuthKey :execrows
UPDATE auth_keys
SET last_seen_at = now()
WHERE id = sqlc.arg(auth_key_id)
  AND user_id = sqlc.arg(user_id);

-- name: SweepExpiredAuthorizationBatch :many
WITH expired AS MATERIALIZED (
    SELECT ak.id, ak.user_id
    FROM auth_keys ak
    JOIN users u ON u.id = ak.user_id
    -- Keep the partial-index predicate explicit for the ordered batch scan.
    WHERE ak.user_id IS NOT NULL
      AND ak.last_seen_at < now() - (u.authorization_ttl_days * interval '1 day')
      AND NOT (
          u.login_mode = 'username'
          AND NOT EXISTS (SELECT 1 FROM user_passwords up WHERE up.user_id = u.id)
      )
    ORDER BY ak.last_seen_at, ak.id
    LIMIT sqlc.arg(batch)::int
    FOR UPDATE OF ak SKIP LOCKED
), unbound AS (
    UPDATE auth_keys AS ak
    SET user_id = NULL, pending_user_id = NULL, pending_started_at = NULL,
        device_model = NULL, platform = NULL, system_version = NULL,
        api_id = NULL, app_version = NULL, ip = NULL
    FROM expired
    WHERE ak.id = expired.id
      AND ak.user_id = expired.user_id
    RETURNING expired.id, expired.user_id
)
SELECT id, user_id
FROM unbound;

-- name: SweepNeverBoundAuthKeyBatch :execrows
WITH candidates AS MATERIALIZED (
    SELECT auth_key.id
    FROM auth_keys AS auth_key
    WHERE auth_key.user_id IS NULL
      AND auth_key.ever_bound_at IS NULL
      AND (
          auth_key.last_seen_at < clock_timestamp() - (sqlc.arg(idle_window_micros)::bigint * interval '1 microsecond')
          OR auth_key.created_at < clock_timestamp() - (sqlc.arg(max_age_micros)::bigint * interval '1 microsecond')
      )
      AND NOT (
          auth_key.pending_user_id IS NOT NULL
          AND auth_key.pending_started_at IS NOT NULL
          AND (
              auth_key.pending_started_at
              + (sqlc.arg(pending_lifetime_micros)::bigint * interval '1 microsecond')
              > clock_timestamp()
          )
      )
    ORDER BY auth_key.last_seen_at, auth_key.id
    LIMIT sqlc.arg(batch)::int
    FOR UPDATE OF auth_key SKIP LOCKED
)
DELETE FROM auth_keys AS auth_key
USING candidates
WHERE auth_key.id = candidates.id
  AND auth_key.user_id IS NULL
  AND auth_key.ever_bound_at IS NULL
  AND (
      auth_key.last_seen_at < clock_timestamp() - (sqlc.arg(idle_window_micros)::bigint * interval '1 microsecond')
      OR auth_key.created_at < clock_timestamp() - (sqlc.arg(max_age_micros)::bigint * interval '1 microsecond')
  )
  AND NOT (
      auth_key.pending_user_id IS NOT NULL
      AND auth_key.pending_started_at IS NOT NULL
      AND (
          auth_key.pending_started_at
          + (sqlc.arg(pending_lifetime_micros)::bigint * interval '1 microsecond')
          > clock_timestamp()
      )
  );

-- name: SweepExpiredTemporaryAuthKeyBatch :execrows
-- Expiry uses the database clock sampled once at statement start. A stable
-- cutoff lets the expires_at index serve the batch select; it never deletes a
-- key that FrameAuthKeyByID still resolves, since that read happens later.
WITH expired AS MATERIALIZED (
    SELECT temp.id
    FROM temporary_auth_keys AS temp
    WHERE temp.expires_at <= statement_timestamp()
    ORDER BY temp.expires_at, temp.id
    LIMIT sqlc.arg(batch)::int
    FOR UPDATE OF temp SKIP LOCKED
)
DELETE FROM temporary_auth_keys AS temp
USING expired
WHERE temp.id = expired.id
  AND temp.expires_at <= statement_timestamp();

-- name: LockAuthKeyForResetAuthorization :one
SELECT id FROM auth_keys
WHERE id = sqlc.arg(caller_id)
  AND user_id = sqlc.arg(owner_id)
FOR UPDATE;

-- name: UnbindOtherAuthKeysForOwner :many
-- Lock and return the old user binding while a promotion waiting on a row lock
-- is rechecked against its committed state.
WITH targets AS MATERIALIZED (
    SELECT auth_key.id, auth_key.user_id
    FROM auth_keys AS auth_key
    WHERE auth_key.id <> sqlc.arg(caller_id)
      AND (auth_key.user_id = sqlc.arg(owner_id) OR auth_key.pending_user_id = sqlc.arg(owner_id))
    FOR UPDATE
), unbound AS (
    UPDATE auth_keys AS key
    SET user_id = NULL, pending_user_id = NULL, pending_started_at = NULL,
        device_model = NULL, platform = NULL, system_version = NULL,
        api_id = NULL, app_version = NULL, ip = NULL
    FROM targets
    WHERE key.id = targets.id
      AND (key.user_id = sqlc.arg(owner_id) OR key.pending_user_id = sqlc.arg(owner_id))
    RETURNING targets.id, targets.user_id
)
SELECT id, user_id
FROM unbound;

-- name: SetPendingUser :one
UPDATE auth_keys
SET user_id = NULL, pending_user_id = sqlc.arg(user_id), pending_started_at = clock_timestamp(),
    device_model = NULL, platform = NULL, system_version = NULL,
    api_id = NULL, app_version = NULL, ip = NULL
WHERE auth_keys.id = sqlc.arg(id)
  AND EXISTS (SELECT 1 FROM users WHERE users.id = sqlc.arg(user_id) AND deleted_at IS NULL)
RETURNING pending_started_at,
       GREATEST(
           0::bigint,
           FLOOR(EXTRACT(EPOCH FROM (
               pending_started_at
               + (sqlc.arg(lifetime_micros)::bigint * interval '1 microsecond')
               - clock_timestamp()
           )) * 1000000)::bigint
       )::bigint AS pending_remaining_micros;

-- name: PendingLoginByID :one
SELECT pending_user_id, pending_started_at,
       COALESCE(
           pending_started_at + (sqlc.arg(lifetime_micros)::bigint * interval '1 microsecond') > clock_timestamp(),
           false
       ) AS active
FROM auth_keys
WHERE id = sqlc.arg(id) AND pending_user_id IS NOT NULL;

-- name: ClearExpiredPendingUser :execrows
UPDATE auth_keys
SET pending_user_id = NULL, pending_started_at = NULL
WHERE id = sqlc.arg(id)
  AND pending_user_id = sqlc.arg(user_id)
  AND pending_started_at IS NOT DISTINCT FROM sqlc.narg(started_at)::timestamptz
  AND (
      pending_started_at IS NULL
      OR pending_started_at + (sqlc.arg(lifetime_micros)::bigint * interval '1 microsecond') <= clock_timestamp()
  );

-- name: PromotePendingUser :execrows
UPDATE auth_keys
SET user_id = sqlc.arg(user_id), ever_bound_at = COALESCE(ever_bound_at, clock_timestamp()),
    pending_user_id = NULL, pending_started_at = NULL,
    device_model = sqlc.arg(device_model), platform = sqlc.arg(platform),
    system_version = sqlc.arg(system_version), api_id = sqlc.arg(api_id),
    app_version = sqlc.arg(app_version), ip = sqlc.arg(ip)
WHERE auth_keys.id = sqlc.arg(id)
  AND EXISTS (SELECT 1 FROM users WHERE users.id = sqlc.arg(user_id) AND deleted_at IS NULL)
  AND pending_user_id = sqlc.arg(user_id)
  AND pending_started_at = sqlc.arg(started_at)::timestamptz
  AND pending_started_at IS NOT NULL
  AND pending_started_at + (sqlc.arg(lifetime_micros)::bigint * interval '1 microsecond') > clock_timestamp();

-- name: LockAuthKeyForPromotion :one
SELECT id
FROM auth_keys
WHERE id = sqlc.arg(id)
FOR UPDATE;
