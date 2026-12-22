-- name: InsertLastSeenPrivacyDisallowedUsers :exec
INSERT INTO user_privacy_rule_users (owner_id, privacy_key, user_id, entry_type)
SELECT ?1, 'status_timestamp', CAST(value AS INTEGER), 'disallow'
FROM json_each(?2);
