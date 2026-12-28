-- name: PollIDsForMessageCopies :many
WITH requested AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT max(CASE WHEN field = 1 THEN value END) AS owner_id,
           max(CASE WHEN field = 2 THEN value END) AS local_id
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(owner_ids))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(local_ids))
    )
    GROUP BY position
)
SELECT DISTINCT c.poll_id
FROM requested
CROSS JOIN poll_message_copies AS c
  ON c.owner_id = requested.owner_id AND c.local_id = requested.local_id
ORDER BY c.poll_id;
