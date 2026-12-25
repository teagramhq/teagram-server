-- name: InsertChannelPollMessage :execrows
INSERT INTO channel_poll_messages (channel_id, local_id, poll_id)
VALUES ($1, $2, $3)
ON CONFLICT (channel_id, local_id) DO NOTHING;

-- name: PollByChannelMessage :one
SELECT p.*
FROM polls p
JOIN channel_poll_messages cpm ON cpm.poll_id = p.id
JOIN channel_messages cm ON cm.channel_id = cpm.channel_id AND cm.local_id = cpm.local_id
JOIN channels c ON c.id = cpm.channel_id AND c.deleted_at IS NULL
WHERE cpm.channel_id = $1
  AND cpm.local_id = $2
  AND cm.deleted = false
  AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp());

-- PollsByChannelMessages is PollByChannelMessage for a whole page of posts,
-- with each poll's closed state and voter count and whether this viewer voted.
-- name: PollsByChannelMessages :many
SELECT cpm.local_id,
       p.id, p.creator_id, p.question, p.description_entities, p.public_voters,
       p.multiple_choice, p.quiz, p.shuffle_answers, p.revoting_disabled,
       p.close_date, p.solution,
       COALESCE(
           p.closed OR (p.close_date IS NOT NULL AND p.close_date <= clock_timestamp()), false
       )::boolean AS is_closed,
       (SELECT count(*) FROM poll_votes v WHERE v.poll_id = p.id)::bigint AS voter_count,
       EXISTS (
           SELECT 1 FROM poll_votes mine
           WHERE mine.poll_id = p.id AND mine.voter_id = sqlc.arg(viewer_id)::bigint
       ) AS has_voted
FROM polls p
JOIN channel_poll_messages cpm ON cpm.poll_id = p.id
JOIN channel_messages cm ON cm.channel_id = cpm.channel_id AND cm.local_id = cpm.local_id
JOIN channels c ON c.id = cpm.channel_id AND c.deleted_at IS NULL
WHERE cpm.channel_id = sqlc.arg(channel_id)::bigint
  AND cpm.local_id = ANY(sqlc.arg(local_ids)::bigint[])
  AND cm.deleted = false
  AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp());

-- name: ChannelPollMessageLocalIDs :many
SELECT local_id
FROM channel_poll_messages
WHERE channel_id = sqlc.arg(channel_id)::bigint
  AND local_id = ANY(sqlc.arg(local_ids)::bigint[])
ORDER BY local_id;

-- name: PollChannelMessageForViewer :one
SELECT cpm.channel_id, cpm.local_id
FROM channel_poll_messages cpm
JOIN channel_participants cp ON cp.channel_id = cpm.channel_id
JOIN channel_messages cm ON cm.channel_id = cpm.channel_id AND cm.local_id = cpm.local_id
WHERE cpm.poll_id = $1
  AND cp.user_id = $2
  AND cm.deleted = false
  AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
  AND cpm.local_id > cp.available_min_id
  AND (cp.banned_until IS NULL OR cp.banned_until <= clock_timestamp());
