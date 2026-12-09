-- name: UpsertSRPChallenge :exec
INSERT INTO srp_challenges (srp_id, auth_key_id, user_id, b_secret, b_public, expires_at)
VALUES (sqlc.arg(srp_id), sqlc.arg(auth_key_id), sqlc.arg(user_id), sqlc.arg(b_secret), sqlc.arg(b_public),
        sqlite_now_unix_micros() + sqlc.arg(ttl_us))
ON CONFLICT (auth_key_id, user_id) DO UPDATE
SET srp_id = excluded.srp_id,
    b_secret = excluded.b_secret,
    b_public = excluded.b_public,
    expires_at = excluded.expires_at;
