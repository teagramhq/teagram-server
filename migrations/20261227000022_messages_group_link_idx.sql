-- One source of a messages.searchGlobal media filter, read newest first
-- within each message lifetime.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY messages_group_link_idx
    ON messages (owner_id, peer_id, ttl_period, date DESC, local_id DESC)
    WHERE peer_type = 2 AND deleted = false AND message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)'; -- noqa: LT05
