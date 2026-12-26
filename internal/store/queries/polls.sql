-- name: InsertPoll :one
INSERT INTO polls (
    id, creator_id, random_id, source_local_id, question, public_voters,
    multiple_choice, quiz, shuffle_answers, revoting_disabled, close_date, solution,
    description_entities
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, sqlc.arg(description_entities)::text::jsonb)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: PollByCreatorRandomID :one
SELECT * FROM polls
WHERE creator_id = $1 AND random_id = $2 AND random_id <> 0;

-- name: PollByMessage :one
SELECT p.*
FROM polls p
JOIN poll_message_copies c ON c.poll_id = p.id
JOIN messages m ON m.owner_id = c.owner_id AND m.local_id = c.local_id
WHERE c.owner_id = $1
  AND c.local_id = $2
  AND m.peer_type = $3
  AND m.peer_id = $4
  AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp());

-- name: PollMessageCopiesByOwnerLocalIDs :many
SELECT local_id
FROM poll_message_copies
WHERE owner_id = sqlc.arg(owner_id)
  AND local_id = ANY(sqlc.arg(local_ids)::bigint[])
ORDER BY local_id;

-- name: PollMessageForOwner :one
SELECT m.peer_type, m.peer_id, m.local_id
FROM poll_message_copies c
JOIN messages m ON m.owner_id = c.owner_id AND m.local_id = c.local_id
WHERE c.owner_id = $1 AND c.poll_id = $2 AND m.deleted = false
  AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp());

-- name: PollByIDForUpdate :one
SELECT * FROM polls WHERE id = $1 FOR UPDATE;

-- Rows lock in id order, the order every batch must share.
-- name: PollsByIDsForUpdate :many
SELECT id FROM polls WHERE id = ANY(sqlc.arg(ids)::bigint[]) ORDER BY id FOR UPDATE;

-- PollIDsForMessageCopies finds every canonical poll row a message batch will
-- touch. The caller locks the returned IDs in order before changing any message
-- rows, so per-copy cleanup triggers already hold the same locks when they run.
-- name: PollIDsForMessageCopies :many
SELECT DISTINCT c.poll_id
FROM unnest(sqlc.arg(owner_ids)::bigint[]) WITH ORDINALITY AS owners(owner_id, ord)
JOIN unnest(sqlc.arg(local_ids)::bigint[]) WITH ORDINALITY AS locals(local_id, ord) USING (ord)
JOIN poll_message_copies c
  ON c.owner_id = owners.owner_id AND c.local_id = locals.local_id
ORDER BY c.poll_id;

-- name: InsertPollOption :exec
INSERT INTO poll_options (poll_id, option, text, media_url, correct, position)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: PollOptionResults :many
SELECT o.option, o.text, o.media_url, o.correct, o.position,
       count(v.voter_id)::bigint AS voter_count,
       EXISTS (
           SELECT 1 FROM poll_vote_options selected
           WHERE selected.poll_id = o.poll_id
             AND selected.option = o.option
             AND selected.voter_id = sqlc.arg(viewer_id)::bigint
       ) AS chosen
FROM poll_options o
LEFT JOIN poll_vote_options v
  ON v.poll_id = o.poll_id AND v.option = o.option
WHERE o.poll_id = sqlc.arg(poll_id)
GROUP BY o.poll_id, o.option, o.text, o.media_url, o.correct, o.position
ORDER BY o.position;

-- PollOptionResultsByPolls is PollOptionResults for several polls at once.
-- name: PollOptionResultsByPolls :many
SELECT o.poll_id, o.option, o.text, o.media_url, o.correct, o.position,
       count(v.voter_id)::bigint AS voter_count,
       EXISTS (
           SELECT 1 FROM poll_vote_options selected
           WHERE selected.poll_id = o.poll_id
             AND selected.option = o.option
             AND selected.voter_id = sqlc.arg(viewer_id)::bigint
       ) AS chosen
FROM poll_options o
LEFT JOIN poll_vote_options v
  ON v.poll_id = o.poll_id AND v.option = o.option
WHERE o.poll_id = ANY(sqlc.arg(poll_ids)::bigint[])
GROUP BY o.poll_id, o.option, o.text, o.media_url, o.correct, o.position
ORDER BY o.poll_id, o.position;

-- name: PollVoterCount :one
SELECT count(*)::bigint FROM poll_votes WHERE poll_id = $1;

-- name: PollOptionExists :one
SELECT EXISTS(SELECT 1 FROM poll_options WHERE poll_id = $1 AND option = $2);

-- name: PollVoterCountForOption :one
SELECT count(*)::bigint
FROM poll_votes v
WHERE v.poll_id = sqlc.arg(poll_id)
  AND (octet_length(sqlc.arg(option)::bytea) = 0 OR EXISTS (
      SELECT 1 FROM poll_vote_options selected
      WHERE selected.poll_id = v.poll_id
        AND selected.voter_id = v.voter_id
        AND selected.option = sqlc.arg(option)::bytea
  ));

-- PollVotersPage returns one row per voter. The composite first-vote timestamp
-- and voter id cursor is stable even when multiple votes share one timestamp.
-- name: PollVotersPage :many
SELECT v.voter_id, v.first_voted_at,
       COALESCE(string_agg(encode(selected.option, 'base64'), '.' ORDER BY selected.option)
           FILTER (WHERE selected.option IS NOT NULL), '') AS options
FROM poll_votes v
LEFT JOIN poll_vote_options selected
  ON selected.poll_id = v.poll_id AND selected.voter_id = v.voter_id
WHERE v.poll_id = sqlc.arg(poll_id)
  AND (octet_length(sqlc.arg(option)::bytea) = 0 OR EXISTS (
      SELECT 1 FROM poll_vote_options filtered
      WHERE filtered.poll_id = v.poll_id
        AND filtered.voter_id = v.voter_id
        AND filtered.option = sqlc.arg(option)::bytea
  ))
  AND (NOT sqlc.arg(has_cursor)::boolean OR
       (v.first_voted_at, v.voter_id) <
       (sqlc.arg(cursor_at)::timestamptz, sqlc.arg(cursor_user_id)::bigint))
GROUP BY v.voter_id, v.first_voted_at
ORDER BY v.first_voted_at DESC, v.voter_id DESC
LIMIT sqlc.arg(lim)::int;

-- name: PollVoteByVoter :one
SELECT poll_id, voter_id, first_voted_at
FROM poll_votes
WHERE poll_id = $1 AND voter_id = $2;

-- name: PollVoteOptionsByVoter :many
SELECT option FROM poll_vote_options
WHERE poll_id = $1 AND voter_id = $2
ORDER BY option;

-- name: InsertPollVote :exec
INSERT INTO poll_votes (poll_id, voter_id) VALUES ($1, $2)
ON CONFLICT (poll_id, voter_id) DO NOTHING;

-- name: InsertPollVoteOption :exec
INSERT INTO poll_vote_options (poll_id, voter_id, option) VALUES ($1, $2, $3);

-- name: DeletePollVoteOptionsByVoter :exec
DELETE FROM poll_vote_options WHERE poll_id = $1 AND voter_id = $2;

-- name: DeletePollVote :exec
DELETE FROM poll_votes WHERE poll_id = $1 AND voter_id = $2;

-- name: ClosePoll :execrows
UPDATE polls SET closed = true
WHERE id = $1 AND closed = false;

-- Poll close_date is evaluated by Postgres while the caller holds the poll row
-- lock, so replicas with different wall clocks agree on vote admission.
-- name: PollIsClosed :one
SELECT COALESCE(closed OR (close_date IS NOT NULL AND close_date <= clock_timestamp()), false)::boolean AS is_closed
FROM polls
WHERE id = $1;

-- name: InsertPollMessageCopy :execrows
INSERT INTO poll_message_copies (owner_id, local_id, poll_id)
VALUES ($1, $2, $3)
ON CONFLICT (owner_id, local_id) DO NOTHING;
