-- A user_hold keeps an erased account's username unclaimable until hold_until.
-- Unlike channel_hold it has no creator, so nobody can reclaim it early. The
-- new checks only widen what is allowed. They are added NOT VALID and
-- validated in the next migration so no scan runs under an exclusive lock.
-- An older binary ignores user_hold rows and cannot claim their handles.

ALTER TABLE usernames
    DROP CONSTRAINT usernames_owner_type_check,
    DROP CONSTRAINT usernames_channel_hold_fields_check,
    ADD CONSTRAINT usernames_owner_type_check
        CHECK (owner_type IN ('user', 'channel', 'channel_hold', 'user_hold')) NOT VALID,
    ADD CONSTRAINT usernames_channel_hold_fields_check CHECK (
        (owner_type = 'channel_hold' AND hold_creator_id IS NOT NULL AND hold_until IS NOT NULL)
        OR (owner_type = 'user_hold' AND hold_creator_id IS NULL AND hold_until IS NOT NULL)
        OR (owner_type NOT IN ('channel_hold', 'user_hold') AND hold_creator_id IS NULL AND hold_until IS NULL)
    ) NOT VALID;
