-- channel_public_readers pairs a public channel with each live account that has
-- no participant row in it: the accounts that may read it without joining.
-- Constrain both columns when reading it.
CREATE VIEW channel_public_readers AS
SELECT
    c.id AS channel_id,
    u.id AS user_id
FROM channels AS c
INNER JOIN users AS u ON u.deleted_at IS NULL
WHERE
    c.deleted_at IS NULL
    AND NOT c.pre_history_hidden
    AND EXISTS (
        SELECT 1 FROM usernames AS n
        WHERE n.owner_type = 'channel' AND n.owner_id = c.id
    )
    AND NOT EXISTS (
        SELECT 1 FROM channel_participants AS p
        WHERE p.channel_id = c.id AND p.user_id = u.id
    );

-- channel_readers is who history queries read for: every participant row, whose
-- floor and ban the query applies, and every public reader, who has neither.
CREATE VIEW channel_readers AS
SELECT
    channel_id,
    user_id,
    available_min_id,
    banned_until,
    FALSE AS public_reader
FROM channel_participants
UNION ALL
SELECT
    channel_id,
    user_id,
    0::BIGINT AS available_min_id,
    NULL::TIMESTAMPTZ AS banned_until,
    TRUE AS public_reader
FROM channel_public_readers;
