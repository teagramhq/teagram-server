-- name: PollIDsForMessageCopies :many
SELECT DISTINCT c.poll_id
FROM json_each(sqlc.arg(owner_ids)) AS owner
JOIN json_each(sqlc.arg(local_ids)) AS local ON owner.key = local.key
JOIN poll_message_copies AS c
  ON c.owner_id = CAST(owner.value AS INTEGER) AND c.local_id = CAST(local.value AS INTEGER)
ORDER BY c.poll_id;
