-- One source of a messages.searchGlobal media filter, read newest first.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY channel_messages_link_idx
    ON channel_messages (channel_id, date DESC, local_id DESC)
    WHERE deleted = false AND action_type = 0 AND message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)'; -- noqa: LT05
