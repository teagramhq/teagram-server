-- Media search with a text reads only the rows that match every key.
-- atlas:txmode none

CREATE INDEX CONCURRENTLY messages_media_text_idx
    ON messages USING GIN (
        (public.message_media_scope(owner_id, peer_type, peer_id)),
        (public.message_media_tags(media_kinds, message)),
        (public.message_media_expiry_day(expires_at)),
        (tsvector_to_array(message_tsv))
    )
    WHERE deleted = false AND (media_kinds <> 0 OR message ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)'); -- noqa: LT05
