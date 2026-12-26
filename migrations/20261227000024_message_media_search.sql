-- The keys a media search with a text looks up together in one GIN index per
-- message table, so that a page reads only rows that match both. Each function
-- names a column of that index; the query uses the same expressions, so no
-- other index can serve them.

-- The media filters a message matches, as MediaSearchFilter numbers them:
-- 1 document, 2 photo, 3 link, 4 video, 5 GIF, 7 round video or voice, 8 music.
CREATE FUNCTION public.message_media_tags(media_kinds INTEGER, message TEXT)
RETURNS INTEGER[]
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT array_remove(ARRAY[
        CASE WHEN ($1 & 2) <> 0 THEN 1 END,
        CASE WHEN ($1 & 1) <> 0 THEN 2 END,
        CASE WHEN $2 ~* '(^|[^[:alnum:]_@])(([[:alpha:]][[:alnum:]+.-]*://|www[.])[^[:space:]]+|[[:alnum:]-]+[.][[:alpha:]]{2,}(:[0-9]{1,5})?(/[[:graph:]]*)?)' THEN 3 END, -- noqa: LT05
        CASE WHEN ($1 & 4) <> 0 THEN 4 END,
        CASE WHEN ($1 & 8) <> 0 THEN 5 END,
        CASE WHEN ($1 & 48) <> 0 THEN 7 END,
        CASE WHEN ($1 & 64) <> 0 THEN 8 END
    ], NULL);
$$;

-- One key per owner and chat: 0 for every private chat, the chat id for a basic
-- group, so copies of groups the owner left are never read.
CREATE FUNCTION public.message_media_scope(owner_id BIGINT, peer_type SMALLINT, peer_id BIGINT)
RETURNS TEXT[]
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT ARRAY[$1::TEXT || ':' || (CASE WHEN $2 = 1 THEN 0 ELSE $3 END)::TEXT];
$$;

-- A post is found by its channel, or by its channel and block of 1024 posts for
-- a member whose history starts late, so hidden blocks are never read.
CREATE FUNCTION public.channel_media_scope(channel_id BIGINT, local_id BIGINT)
RETURNS TEXT[]
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT ARRAY[$1::TEXT, $1::TEXT || ':' || ($2 / 1024)::TEXT];
$$;

-- The UTC day a message expires on, 0 for never. Days already past are never
-- looked up, however far the sweeper is behind.
CREATE FUNCTION public.message_media_expiry_day(expires_at TIMESTAMPTZ)
RETURNS INTEGER[]
LANGUAGE sql
IMMUTABLE
PARALLEL SAFE
AS $$
    SELECT ARRAY[coalesce(floor(extract(EPOCH FROM $1) / 86400)::INTEGER, 0)];
$$;
