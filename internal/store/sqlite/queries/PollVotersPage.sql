-- name: PollVotersPage :many
SELECT v.voter_id, v.first_voted_at,
       COALESCE(group_concat(sqlite_base64(selected.option), '.' ORDER BY selected.option)
           FILTER (WHERE selected.option IS NOT NULL), '') AS options
FROM poll_votes v
LEFT JOIN poll_vote_options selected
  ON selected.poll_id = v.poll_id AND selected.voter_id = v.voter_id
WHERE v.poll_id = sqlc.arg(poll_id)
  AND (length(sqlc.arg(option)) = 0 OR EXISTS (
      SELECT 1 FROM poll_vote_options filtered
      WHERE filtered.poll_id = v.poll_id
        AND filtered.voter_id = v.voter_id
        AND filtered.option = sqlc.arg(option)
  ))
  AND (NOT sqlc.arg(has_cursor) OR
       (v.first_voted_at, v.voter_id) <
       (sqlc.arg(cursor_at), sqlc.arg(cursor_user_id)))
GROUP BY v.voter_id, v.first_voted_at
ORDER BY v.first_voted_at DESC, v.voter_id DESC
LIMIT sqlc.arg(lim);
