-- name: EntitledUserIDs :many
WITH candidate_ids AS MATERIALIZED (
    SELECT CAST(value AS INTEGER) AS id, key AS ordinality
    FROM json_each(sqlc.arg(ids))
), entitled_ids AS (
    SELECT sqlc.arg(viewer_id) AS id
    WHERE sqlc.arg(viewer_id) IN (SELECT id FROM candidate_ids)
    UNION
    SELECT d.peer_id
    FROM dialogs d
    WHERE d.owner_id = sqlc.arg(viewer_id)
      AND d.peer_type = 1
      AND d.peer_id IN (SELECT id FROM candidate_ids)
    UNION
    SELECT d.owner_id
    FROM dialogs d
    WHERE d.owner_id IN (SELECT id FROM candidate_ids)
      AND d.peer_type = 1
      AND d.peer_id = sqlc.arg(viewer_id)
    UNION
    SELECT p2.user_id
    FROM chat_participants p1
    JOIN chat_participants p2 ON p1.chat_id = p2.chat_id
    WHERE p1.user_id = sqlc.arg(viewer_id)
      AND p2.user_id IN (SELECT id FROM candidate_ids)
    UNION
    SELECT m.user_id
    FROM channel_participants v
    JOIN channel_participants m ON v.channel_id = m.channel_id
    JOIN users AS live_viewer ON live_viewer.id = v.user_id AND live_viewer.deleted_at IS NULL
    WHERE v.user_id = sqlc.arg(viewer_id)
      AND m.user_id IN (SELECT id FROM candidate_ids)
      AND (v.banned_until IS NULL OR v.banned_until <= sqlite_now_unix_micros())
      AND (m.banned_until IS NULL OR m.banned_until <= sqlite_now_unix_micros())
)
SELECT candidate.id
FROM candidate_ids candidate
JOIN entitled_ids USING (id)
ORDER BY candidate.ordinality;
