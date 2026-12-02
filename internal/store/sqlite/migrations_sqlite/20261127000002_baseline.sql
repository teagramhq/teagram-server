-- Schema baseline through PostgreSQL migration 20261127000002.
-- Generated from the migrated internal/pgtest catalog; timestamps use integer Unix microseconds.
-- PostgreSQL-only indexes below are explicit exceptions for later search/query work.

CREATE TABLE admin_sessions (
    session_hash BLOB NOT NULL,
    token_fingerprint BLOB NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT admin_sessions_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    last_activity INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT admin_sessions_last_activity_integer CHECK (last_activity IS NULL OR typeof(last_activity) = 'integer'),
    CONSTRAINT admin_sessions_pkey PRIMARY KEY (session_hash)
);

CREATE TABLE admin_sticker_set_events (
    id INTEGER PRIMARY KEY,
    action TEXT NOT NULL,
    set_id INTEGER NOT NULL,
    set_title TEXT NOT NULL,
    set_short_name TEXT NOT NULL,
    reason TEXT NOT NULL,
    session_fingerprint BLOB NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT admin_sticker_set_events_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT admin_sticker_set_events_action_check CHECK ((action IN ('takedown', 'restore'))),
    CONSTRAINT admin_sticker_set_events_reason_check CHECK (((length(CAST(reason AS BLOB)) >= 1) AND (length(CAST(reason AS BLOB)) <= 512))),
    CONSTRAINT admin_sticker_set_events_session_fingerprint_check CHECK ((length(CAST(session_fingerprint AS BLOB)) = 32))
);

CREATE TABLE auth_keys (
    id INTEGER NOT NULL,
    key_value BLOB NOT NULL,
    user_id INTEGER,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT auth_keys_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    last_seen_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT auth_keys_last_seen_at_integer CHECK (last_seen_at IS NULL OR typeof(last_seen_at) = 'integer'),
    pending_user_id INTEGER,
    pending_started_at INTEGER CONSTRAINT auth_keys_pending_started_at_integer CHECK (pending_started_at IS NULL OR typeof(pending_started_at) = 'integer'),
    device_model TEXT,
    platform TEXT,
    system_version TEXT,
    api_id INTEGER,
    app_version TEXT,
    ip TEXT,
    ever_bound_at INTEGER CONSTRAINT auth_keys_ever_bound_at_integer CHECK (ever_bound_at IS NULL OR typeof(ever_bound_at) = 'integer'),
    user_kind TEXT GENERATED ALWAYS AS ('human') STORED,
    pending_user_kind TEXT GENERATED ALWAYS AS ('human') STORED,
    CONSTRAINT auth_keys_pkey PRIMARY KEY (id),
    CONSTRAINT auth_keys_pending_user_human_fk FOREIGN KEY (pending_user_id, pending_user_kind) REFERENCES users(id, kind),
    CONSTRAINT auth_keys_pending_user_id_fkey FOREIGN KEY (pending_user_id) REFERENCES users(id),
    CONSTRAINT auth_keys_user_human_fk FOREIGN KEY (user_id, user_kind) REFERENCES users(id, kind),
    CONSTRAINT auth_keys_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id),
    CONSTRAINT auth_keys_app_version_check CHECK ((length(CAST(app_version AS BLOB)) <= 128)),
    CONSTRAINT auth_keys_device_model_check CHECK ((length(CAST(device_model AS BLOB)) <= 128)),
    CONSTRAINT auth_keys_ip_check CHECK ((length(CAST(ip AS BLOB)) <= 128)),
    CONSTRAINT auth_keys_platform_check CHECK ((length(CAST(platform AS BLOB)) <= 128)),
    CONSTRAINT auth_keys_system_version_check CHECK ((length(CAST(system_version AS BLOB)) <= 128))
);

CREATE TABLE blocked_users (
    blocker_id INTEGER NOT NULL,
    blocked_id INTEGER NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT blocked_users_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT blocked_users_pkey PRIMARY KEY (blocker_id, blocked_id),
    CONSTRAINT blocked_users_blocked_id_fkey FOREIGN KEY (blocked_id) REFERENCES users(id),
    CONSTRAINT blocked_users_blocker_id_fkey FOREIGN KEY (blocker_id) REFERENCES users(id),
    CONSTRAINT blocked_users_check CHECK ((blocker_id <> blocked_id))
);

CREATE TABLE bot_tokens (
    user_id INTEGER NOT NULL,
    user_kind TEXT GENERATED ALWAYS AS ('bot') STORED,
    token_hash BLOB,
    issued_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT bot_tokens_issued_at_integer CHECK (issued_at IS NULL OR typeof(issued_at) = 'integer'),
    revoked_at INTEGER CONSTRAINT bot_tokens_revoked_at_integer CHECK (revoked_at IS NULL OR typeof(revoked_at) = 'integer'),
    update_offset INTEGER DEFAULT 0 NOT NULL,
    poll_generation INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT bot_tokens_pkey PRIMARY KEY (user_id),
    CONSTRAINT bot_tokens_user_id_user_kind_fkey FOREIGN KEY (user_id, user_kind) REFERENCES users(id, kind) ON DELETE CASCADE,
    CONSTRAINT bot_tokens_check CHECK ((((revoked_at IS NULL) AND (token_hash IS NOT NULL)) OR ((revoked_at IS NOT NULL) AND (token_hash IS NULL)))),
    CONSTRAINT bot_tokens_poll_generation_check CHECK ((poll_generation >= 0)),
    CONSTRAINT bot_tokens_token_hash_check CHECK (((token_hash IS NULL) OR (length(CAST(token_hash AS BLOB)) = 32))),
    CONSTRAINT bot_tokens_update_offset_check CHECK ((update_offset >= 0))
);

CREATE TABLE browser_acceptance_binding_evidence (
    user_id INTEGER NOT NULL,
    evidence_version INTEGER NOT NULL,
    epoch INTEGER NOT NULL,
    additions INTEGER NOT NULL,
    removals INTEGER NOT NULL,
    last_added_created_at INTEGER CONSTRAINT browser_acceptance_binding_evidence_last_added_created_at_integer CHECK (last_added_created_at IS NULL OR typeof(last_added_created_at) = 'integer'),
    CONSTRAINT browser_acceptance_binding_evidence_pkey PRIMARY KEY (user_id),
    CONSTRAINT browser_acceptance_binding_evidence_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT browser_acceptance_binding_evidence_additions_check CHECK ((additions >= 0)),
    CONSTRAINT browser_acceptance_binding_evidence_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT browser_acceptance_binding_evidence_removals_check CHECK ((removals >= 0))
);

CREATE TABLE channel_available_reactions (
    channel_id INTEGER NOT NULL,
    mode TEXT NOT NULL,
    reactions TEXT DEFAULT '[]' NOT NULL,
    allow_custom INTEGER DEFAULT 0 NOT NULL,
    custom_emoji_ids TEXT DEFAULT '[]' NOT NULL,
    CONSTRAINT channel_available_reactions_pkey PRIMARY KEY (channel_id),
    CONSTRAINT channel_available_reactions_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE,
    CONSTRAINT channel_available_reactions_allow_custom_mode_check CHECK (((mode = 'all') OR (NOT allow_custom))),
    CONSTRAINT channel_available_reactions_check CHECK (((mode = 'some') OR (json_array_length(reactions) = 0))),
    CONSTRAINT channel_available_reactions_custom_ids_mode_check CHECK (((mode = 'some') OR (json_array_length(custom_emoji_ids) = 0))),
    CONSTRAINT channel_available_reactions_mode_check CHECK ((mode IN ('all', 'some', 'none')))
);

CREATE TABLE channel_deletion_jobs (
    channel_id INTEGER NOT NULL,
    post_cursor INTEGER DEFAULT 0 NOT NULL,
    posts_tombstoned_at INTEGER CONSTRAINT channel_deletion_jobs_posts_tombstoned_at_integer CHECK (posts_tombstoned_at IS NULL OR typeof(posts_tombstoned_at) = 'integer'),
    CONSTRAINT channel_deletion_jobs_pkey PRIMARY KEY (channel_id),
    CONSTRAINT channel_deletion_jobs_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id),
    CONSTRAINT channel_deletion_jobs_post_cursor_check CHECK ((post_cursor >= 0))
);

CREATE TABLE channel_events (
    channel_id INTEGER NOT NULL,
    pts INTEGER NOT NULL,
    type INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    CONSTRAINT channel_events_pkey PRIMARY KEY (channel_id, pts),
    CONSTRAINT channel_events_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id)
);

CREATE TABLE channel_invites (
    hash TEXT NOT NULL,
    channel_id INTEGER NOT NULL,
    creator_id INTEGER NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_invites_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    revoked_at INTEGER CONSTRAINT channel_invites_revoked_at_integer CHECK (revoked_at IS NULL OR typeof(revoked_at) = 'integer'),
    CONSTRAINT channel_invites_pkey PRIMARY KEY (hash),
    CONSTRAINT channel_invites_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id),
    CONSTRAINT channel_invites_creator_id_fkey FOREIGN KEY (creator_id) REFERENCES users(id)
);

CREATE TABLE channel_message_reactions (
    channel_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    reactor_id INTEGER NOT NULL,
    reaction TEXT NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_message_reactions_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT channel_message_reactions_pkey PRIMARY KEY (channel_id, local_id, reactor_id),
    CONSTRAINT channel_message_reactions_channel_id_local_id_fkey FOREIGN KEY (channel_id, local_id) REFERENCES channel_messages(channel_id, local_id) ON DELETE CASCADE,
    CONSTRAINT channel_message_reactions_reaction_check CHECK (((length(reaction) >= 1) AND (length(reaction) <= 32)))
);

CREATE TABLE channel_messages (
    channel_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    from_id INTEGER NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_messages_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    message TEXT NOT NULL,
    edit_date INTEGER CONSTRAINT channel_messages_edit_date_integer CHECK (edit_date IS NULL OR typeof(edit_date) = 'integer'),
    deleted INTEGER DEFAULT 0 NOT NULL,
    random_id INTEGER DEFAULT 0 NOT NULL,
    file_id INTEGER,
    message_tsv TEXT,
    reply_to_msg_id INTEGER,
    action_type INTEGER DEFAULT 0 NOT NULL,
    grouped_id INTEGER,
    post_author TEXT,
    ttl_period INTEGER DEFAULT 0 NOT NULL,
    expires_at INTEGER CONSTRAINT channel_messages_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    entities TEXT,
    sticker_document_id INTEGER,
    CONSTRAINT channel_messages_pkey PRIMARY KEY (channel_id, local_id),
    CONSTRAINT channel_messages_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id),
    CONSTRAINT channel_messages_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id),
    CONSTRAINT channel_messages_ttl_period_check CHECK ((ttl_period IN (0, 86400, 604800, 2592000)))
);

CREATE TABLE channel_participant_counts (
    channel_id INTEGER NOT NULL,
    participant_count INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT channel_participant_counts_pkey PRIMARY KEY (channel_id),
    CONSTRAINT channel_participant_counts_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE,
    CONSTRAINT channel_participant_counts_nonnegative CHECK ((participant_count >= 0))
);

CREATE TABLE channel_participants (
    channel_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    role INTEGER DEFAULT 0 NOT NULL,
    banned_until INTEGER CONSTRAINT channel_participants_banned_until_integer CHECK (banned_until IS NULL OR typeof(banned_until) = 'integer'),
    join_pts INTEGER DEFAULT 0 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_participants_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    last_post_at INTEGER CONSTRAINT channel_participants_last_post_at_integer CHECK (last_post_at IS NULL OR typeof(last_post_at) = 'integer'),
    admin_change_info INTEGER DEFAULT 0 NOT NULL,
    available_min_id INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT channel_participants_pkey PRIMARY KEY (channel_id, user_id),
    CONSTRAINT channel_participants_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id),
    CONSTRAINT channel_participants_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE channel_poll_messages (
    channel_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    poll_id INTEGER NOT NULL,
    custom_emoji_document_ids TEXT DEFAULT '[]' NOT NULL,
    CONSTRAINT channel_poll_messages_pkey PRIMARY KEY (channel_id, local_id),
    CONSTRAINT channel_poll_messages_poll_id_key UNIQUE (poll_id),
    CONSTRAINT channel_poll_messages_channel_id_local_id_fkey FOREIGN KEY (channel_id, local_id) REFERENCES channel_messages(channel_id, local_id) ON DELETE CASCADE,
    CONSTRAINT channel_poll_messages_poll_id_fkey FOREIGN KEY (poll_id) REFERENCES polls(id) ON DELETE CASCADE
);

CREATE TABLE channel_post_markers (
    channel_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    last_post_at INTEGER NOT NULL CONSTRAINT channel_post_markers_last_post_at_integer CHECK (last_post_at IS NULL OR typeof(last_post_at) = 'integer'),
    CONSTRAINT channel_post_markers_pkey PRIMARY KEY (channel_id, user_id),
    CONSTRAINT channel_post_markers_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id),
    CONSTRAINT channel_post_markers_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE channel_post_summaries (
    channel_id INTEGER NOT NULL,
    scope_kind INTEGER NOT NULL,
    author_id INTEGER NOT NULL,
    depth INTEGER NOT NULL,
    prefix INTEGER NOT NULL,
    live_count INTEGER NOT NULL,
    CONSTRAINT channel_post_summaries_pkey PRIMARY KEY (channel_id, scope_kind, author_id, depth, prefix),
    CONSTRAINT channel_post_summaries_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channel_state(channel_id) ON DELETE CASCADE,
    CONSTRAINT channel_post_summaries_check1 CHECK (((prefix) < (1 << depth))),
    CONSTRAINT channel_post_summaries_depth_check CHECK (((depth >= 0) AND (depth <= 63))),
    CONSTRAINT channel_post_summaries_live_count_check CHECK ((live_count >= 0)),
    CONSTRAINT channel_post_summaries_prefix_check CHECK ((prefix >= 0)),
    CONSTRAINT channel_post_summaries_scope_check CHECK ((((scope_kind = 0) AND (author_id = 0)) OR ((scope_kind = 1) AND (author_id > 0)) OR ((scope_kind IN (2, 3)) AND (author_id = 0))))
);

CREATE TABLE channel_post_summary_state (
    channel_id INTEGER NOT NULL,
    version INTEGER NOT NULL,
    ready INTEGER NOT NULL,
    expiring_ready INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT channel_post_summary_state_pkey PRIMARY KEY (channel_id),
    CONSTRAINT channel_post_summary_state_version_check CHECK ((version > 0))
);

CREATE TABLE channel_read_state (
    channel_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    read_max_id INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT channel_read_state_pkey PRIMARY KEY (channel_id, user_id),
    CONSTRAINT channel_read_state_channel_id_user_id_fkey FOREIGN KEY (channel_id, user_id) REFERENCES channel_participants(channel_id, user_id) ON DELETE CASCADE,
    CONSTRAINT channel_read_state_read_max_id_check CHECK ((read_max_id >= 0))
);

CREATE TABLE channel_state (
    channel_id INTEGER NOT NULL,
    pts INTEGER DEFAULT 0 NOT NULL,
    next_local_id INTEGER DEFAULT 1 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_state_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    CONSTRAINT channel_state_pkey PRIMARY KEY (channel_id),
    CONSTRAINT channel_state_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id)
);

CREATE TABLE channel_username_changes (
    channel_id INTEGER NOT NULL,
    changed_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channel_username_changes_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT channel_username_changes_pkey PRIMARY KEY (channel_id, changed_at),
    CONSTRAINT channel_username_changes_channel_id_fkey FOREIGN KEY (channel_id) REFERENCES channels(id)
);

CREATE TABLE channels (
    id INTEGER NOT NULL,
    title TEXT NOT NULL,
    about TEXT DEFAULT '' NOT NULL,
    creator_id INTEGER NOT NULL,
    megagroup INTEGER DEFAULT 0 NOT NULL,
    version INTEGER DEFAULT 1 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT channels_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    pinned_message_id INTEGER,
    username TEXT,
    title_tsv TEXT,
    publicly_discoverable INTEGER DEFAULT 0 NOT NULL,
    default_banned_rights TEXT DEFAULT '[]' NOT NULL,
    slowmode_seconds INTEGER DEFAULT 0 NOT NULL,
    pre_history_hidden INTEGER DEFAULT 0 NOT NULL,
    deleted_at INTEGER CONSTRAINT channels_deleted_at_integer CHECK (deleted_at IS NULL OR typeof(deleted_at) = 'integer'),
    signatures INTEGER DEFAULT 0 NOT NULL,
    ttl_period INTEGER DEFAULT 0 NOT NULL,
    current_photo_file_id INTEGER,
    current_photo_uploader_id INTEGER,
    CONSTRAINT channels_pkey PRIMARY KEY (id),
    CONSTRAINT channels_creator_id_fkey FOREIGN KEY (creator_id) REFERENCES users(id),
    CONSTRAINT channels_current_photo_file_owned_by_uploader FOREIGN KEY (current_photo_file_id, current_photo_uploader_id) REFERENCES files(id, uploader_id) ON DELETE RESTRICT,
    CONSTRAINT channels_current_photo_fields_paired CHECK (((current_photo_file_id IS NULL) = (current_photo_uploader_id IS NULL))),
    CONSTRAINT channels_default_banned_rights_valid CHECK ((sqlite_text_array_valid(default_banned_rights, '["send_messages", "send_media", "send_stickers", "send_gifs", "send_games", "send_inline", "embed_links", "send_polls", "change_info", "invite_users", "pin_messages", "manage_topics", "send_photos", "send_videos", "send_roundvideos", "send_audios", "send_voices", "send_docs", "send_plain"]'))),
    CONSTRAINT channels_slowmode_seconds_valid CHECK ((slowmode_seconds IN (0, 10, 30, 60, 300, 900, 3600))),
    CONSTRAINT channels_ttl_period_check CHECK ((ttl_period IN (0, 86400, 604800, 2592000)))
);

CREATE TABLE chat_about (
    chat_id INTEGER NOT NULL,
    about TEXT NOT NULL,
    CONSTRAINT chat_about_pkey PRIMARY KEY (chat_id),
    CONSTRAINT chat_about_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES chats(id) ON DELETE CASCADE
);

CREATE TABLE chat_admin_event_recipients (
    owner_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    target_id INTEGER NOT NULL,
    event_id INTEGER NOT NULL,
    CONSTRAINT chat_admin_event_recipients_pkey PRIMARY KEY (owner_id, chat_id, target_id),
    CONSTRAINT chat_admin_event_recipients_chat_id_owner_id_fkey FOREIGN KEY (chat_id, owner_id) REFERENCES chat_participants(chat_id, user_id) ON DELETE CASCADE,
    CONSTRAINT chat_admin_event_recipients_chat_id_target_id_fkey FOREIGN KEY (chat_id, target_id) REFERENCES chat_participants(chat_id, user_id) ON DELETE CASCADE,
    CONSTRAINT chat_admin_event_recipients_event_id_fkey FOREIGN KEY (event_id) REFERENCES chat_admin_events(id) ON DELETE CASCADE
);

CREATE TABLE chat_admin_events (
    id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    is_admin INTEGER NOT NULL,
    version INTEGER NOT NULL,
    CONSTRAINT chat_admin_events_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES chats(id),
    CONSTRAINT chat_admin_events_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE chat_admin_state_markers (
    owner_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    target_id INTEGER NOT NULL,
    event_id INTEGER NOT NULL,
    CONSTRAINT chat_admin_state_markers_pkey PRIMARY KEY (owner_id, chat_id, target_id),
    CONSTRAINT chat_admin_state_markers_chat_id_owner_id_fkey FOREIGN KEY (chat_id, owner_id) REFERENCES chat_participants(chat_id, user_id) ON DELETE CASCADE,
    CONSTRAINT chat_admin_state_markers_chat_id_target_id_fkey FOREIGN KEY (chat_id, target_id) REFERENCES chat_participants(chat_id, user_id) ON DELETE CASCADE,
    CONSTRAINT chat_admin_state_markers_event_id_fkey FOREIGN KEY (event_id) REFERENCES chat_admin_events(id) ON DELETE CASCADE
);

CREATE TABLE chat_available_reactions (
    chat_id INTEGER NOT NULL,
    mode TEXT NOT NULL,
    reactions TEXT DEFAULT '[]' NOT NULL,
    allow_custom INTEGER DEFAULT 0 NOT NULL,
    custom_emoji_ids TEXT DEFAULT '[]' NOT NULL,
    CONSTRAINT chat_available_reactions_pkey PRIMARY KEY (chat_id),
    CONSTRAINT chat_available_reactions_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES chats(id) ON DELETE CASCADE,
    CONSTRAINT chat_available_reactions_allow_custom_mode_check CHECK (((mode = 'all') OR (NOT allow_custom))),
    CONSTRAINT chat_available_reactions_check CHECK (((mode = 'some') OR (json_array_length(reactions) = 0))),
    CONSTRAINT chat_available_reactions_custom_ids_mode_check CHECK (((mode = 'some') OR (json_array_length(custom_emoji_ids) = 0))),
    CONSTRAINT chat_available_reactions_mode_check CHECK ((mode IN ('all', 'some', 'none')))
);

CREATE TABLE chat_participants (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    inviter_id INTEGER NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT chat_participants_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    is_admin INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT chat_participants_pkey PRIMARY KEY (chat_id, user_id),
    CONSTRAINT chat_participants_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES chats(id),
    CONSTRAINT chat_participants_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE chat_read_receipts (
    chat_id INTEGER NOT NULL,
    fanout_id INTEGER NOT NULL,
    reader_id INTEGER NOT NULL,
    sent_at INTEGER NOT NULL CONSTRAINT chat_read_receipts_sent_at_integer CHECK (sent_at IS NULL OR typeof(sent_at) = 'integer'),
    read_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT chat_read_receipts_read_at_integer CHECK (read_at IS NULL OR typeof(read_at) = 'integer'),
    CONSTRAINT chat_read_receipts_pkey PRIMARY KEY (chat_id, fanout_id, reader_id),
    CONSTRAINT chat_read_receipts_reader_id_fkey FOREIGN KEY (reader_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT chat_read_receipts_fanout_id_check CHECK ((fanout_id <> 0))
);

CREATE TABLE chat_removal_client_state (
    owner_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    auth_key_id INTEGER NOT NULL,
    delivered_at INTEGER NOT NULL CONSTRAINT chat_removal_client_state_delivered_at_integer CHECK (delivered_at IS NULL OR typeof(delivered_at) = 'integer'),
    acknowledged_at INTEGER CONSTRAINT chat_removal_client_state_acknowledged_at_integer CHECK (acknowledged_at IS NULL OR typeof(acknowledged_at) = 'integer'),
    difference_state_pts INTEGER,
    difference_state_qts INTEGER,
    difference_state_date INTEGER,
    resume_date INTEGER,
    CONSTRAINT chat_removal_client_state_pkey PRIMARY KEY (owner_id, auth_key_id, chat_id),
    CONSTRAINT chat_removal_client_state_owner_id_chat_id_fkey FOREIGN KEY (owner_id, chat_id) REFERENCES chat_removal_events(owner_id, chat_id) ON DELETE CASCADE
);

CREATE TABLE chat_removal_client_state_history (
    owner_id INTEGER NOT NULL,
    auth_key_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    difference_state_pts INTEGER NOT NULL,
    difference_state_qts INTEGER NOT NULL,
    difference_state_date INTEGER CONSTRAINT chat_removal_client_state_histor_difference_state_date_not_null NOT NULL,
    resume_date INTEGER NOT NULL,
    CONSTRAINT chat_removal_client_state_history_pkey PRIMARY KEY (owner_id, auth_key_id, chat_id, difference_state_date),
    CONSTRAINT chat_removal_client_state_his_owner_id_auth_key_id_chat_id_fkey FOREIGN KEY (owner_id, auth_key_id, chat_id) REFERENCES chat_removal_client_state(owner_id, auth_key_id, chat_id) ON DELETE CASCADE
);

CREATE TABLE chat_removal_difference_state_tokens (
    owner_id INTEGER NOT NULL,
    auth_key_id INTEGER NOT NULL,
    last_state_date INTEGER NOT NULL,
    CONSTRAINT chat_removal_difference_state_tokens_pkey PRIMARY KEY (owner_id, auth_key_id),
    CONSTRAINT chat_removal_difference_state_tokens_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE chat_removal_events (
    owner_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    version INTEGER NOT NULL,
    CONSTRAINT chat_removal_events_pkey PRIMARY KEY (owner_id, chat_id),
    CONSTRAINT chat_removal_events_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES chats(id),
    CONSTRAINT chat_removal_events_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE chats (
    id INTEGER PRIMARY KEY,
    title TEXT NOT NULL,
    creator_id INTEGER NOT NULL,
    version INTEGER DEFAULT 1 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT chats_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    pinned_message_id INTEGER,
    default_banned_rights TEXT DEFAULT '[]' NOT NULL,
    ttl_period INTEGER DEFAULT 0 NOT NULL,
    current_photo_file_id INTEGER,
    current_photo_uploader_id INTEGER,
    CONSTRAINT chats_creator_id_fkey FOREIGN KEY (creator_id) REFERENCES users(id),
    CONSTRAINT chats_current_photo_file_owned_by_uploader FOREIGN KEY (current_photo_file_id, current_photo_uploader_id) REFERENCES files(id, uploader_id) ON DELETE RESTRICT,
    CONSTRAINT chats_current_photo_fields_paired CHECK (((current_photo_file_id IS NULL) = (current_photo_uploader_id IS NULL))),
    CONSTRAINT chats_default_banned_rights_valid CHECK ((sqlite_text_array_valid(default_banned_rights, '["send_messages", "send_media", "send_stickers", "send_gifs", "send_games", "send_inline", "embed_links", "send_polls", "change_info", "invite_users", "pin_messages", "manage_topics", "send_photos", "send_videos", "send_roundvideos", "send_audios", "send_voices", "send_docs", "send_plain"]'))),
    CONSTRAINT chats_ttl_period_check CHECK ((ttl_period IN (0, 86400, 604800, 2592000)))
);

CREATE TABLE cloud_draft_sync (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    changed_at INTEGER NOT NULL CONSTRAINT cloud_draft_sync_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT cloud_draft_sync_pkey PRIMARY KEY (owner_id, peer_type, peer_id),
    CONSTRAINT cloud_draft_sync_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT cloud_draft_sync_peer CHECK ((((peer_type >= 1) AND (peer_type <= 3)) AND (peer_id > 0)))
);

CREATE TABLE cloud_drafts (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    message TEXT NOT NULL,
    no_webpage INTEGER DEFAULT 0 NOT NULL,
    reply_to_msg_id INTEGER,
    updated_at INTEGER NOT NULL CONSTRAINT cloud_drafts_updated_at_integer CHECK (updated_at IS NULL OR typeof(updated_at) = 'integer'),
    CONSTRAINT cloud_drafts_pkey PRIMARY KEY (owner_id, peer_type, peer_id),
    CONSTRAINT cloud_drafts_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT cloud_drafts_peer CHECK ((((peer_type >= 1) AND (peer_type <= 3)) AND (peer_id > 0))),
    CONSTRAINT cloud_drafts_reply CHECK (((reply_to_msg_id IS NULL) OR (reply_to_msg_id > 0)))
);

CREATE TABLE demo_wipe_generation (
    singleton INTEGER NOT NULL,
    generation TEXT NOT NULL,
    CONSTRAINT demo_wipe_generation_pkey PRIMARY KEY (singleton),
    CONSTRAINT demo_wipe_generation_generation_check CHECK ((((length(generation) = 64 AND generation NOT GLOB '*[^0-9a-f]*')) AND (length(generation) = 64))),
    CONSTRAINT demo_wipe_generation_singleton_check CHECK ((singleton = 1))
);

CREATE TABLE dialogs (
    owner_id INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    top_message INTEGER NOT NULL,
    unread_count INTEGER DEFAULT 0 NOT NULL,
    read_inbox_max_id INTEGER DEFAULT 0 NOT NULL,
    read_outbox_max_id INTEGER DEFAULT 0 NOT NULL,
    peer_type INTEGER DEFAULT 1 NOT NULL,
    CONSTRAINT dialogs_pkey PRIMARY KEY (owner_id, peer_type, peer_id),
    CONSTRAINT dialogs_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id)
);

CREATE TABLE encrypted_events (
    owner_id INTEGER NOT NULL,
    qts INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    random_id INTEGER NOT NULL,
    bytes BLOB NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT encrypted_events_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    CONSTRAINT encrypted_events_owner_id_random_id_key UNIQUE (owner_id, random_id),
    CONSTRAINT encrypted_events_pkey PRIMARY KEY (owner_id, qts),
    CONSTRAINT encrypted_events_chat_id_fkey FOREIGN KEY (chat_id) REFERENCES secret_chats(id),
    CONSTRAINT encrypted_events_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id)
);

CREATE TABLE encrypted_send_answers (
    recipient_id INTEGER NOT NULL,
    random_id INTEGER NOT NULL,
    date INTEGER NOT NULL CONSTRAINT encrypted_send_answers_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    CONSTRAINT encrypted_send_answers_pkey PRIMARY KEY (recipient_id, random_id),
    CONSTRAINT encrypted_send_answers_recipient_id_fkey FOREIGN KEY (recipient_id) REFERENCES users(id)
);

CREATE TABLE erasure_epoch (
    epoch INTEGER NOT NULL,
    lineage_id BLOB NOT NULL,
    CONSTRAINT erasure_epoch_pkey PRIMARY KEY (epoch, lineage_id),
    CONSTRAINT erasure_epoch_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_epoch_lineage_id_check CHECK ((length(CAST(lineage_id AS BLOB)) = 16))
);

CREATE TABLE erasure_epoch_completion (
    epoch INTEGER NOT NULL,
    lineage_id BLOB NOT NULL,
    CONSTRAINT erasure_epoch_completion_pkey PRIMARY KEY (epoch, lineage_id),
    CONSTRAINT erasure_epoch_completion_marker_exists FOREIGN KEY (epoch, lineage_id) REFERENCES erasure_epoch(epoch, lineage_id) ON DELETE RESTRICT,
    CONSTRAINT erasure_epoch_completion_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_epoch_completion_lineage_id_check CHECK ((length(CAST(lineage_id AS BLOB)) = 16))
);

CREATE TABLE erasure_flush_claim (
    epoch INTEGER NOT NULL,
    stream_id BLOB NOT NULL,
    "position" INTEGER NOT NULL,
    holder BLOB NOT NULL,
    generation INTEGER NOT NULL,
    CONSTRAINT erasure_flush_claim_pkey PRIMARY KEY (epoch, stream_id),
    CONSTRAINT erasure_flush_claim_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_flush_claim_generation_check CHECK ((generation >= 1)),
    CONSTRAINT erasure_flush_claim_holder_check CHECK ((length(CAST(holder AS BLOB)) = 16)),
    CONSTRAINT erasure_flush_claim_position_check CHECK (("position" >= 1)),
    CONSTRAINT erasure_flush_claim_stream_id_check CHECK ((length(CAST(stream_id AS BLOB)) = 16))
);

CREATE TABLE erasure_flush_closed_stream (
    epoch INTEGER NOT NULL,
    stream_id BLOB NOT NULL,
    "position" INTEGER NOT NULL,
    CONSTRAINT erasure_flush_closed_stream_pkey PRIMARY KEY (epoch, stream_id),
    CONSTRAINT erasure_flush_closed_stream_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_flush_closed_stream_position_check CHECK (("position" >= 1)),
    CONSTRAINT erasure_flush_closed_stream_stream_id_check CHECK ((length(CAST(stream_id AS BLOB)) = 16))
);

CREATE TABLE erasure_flush_confirmation (
    epoch INTEGER NOT NULL,
    stream_id BLOB NOT NULL,
    seq INTEGER NOT NULL,
    operation_key BLOB NOT NULL,
    checksum BLOB NOT NULL,
    arrival_seq INTEGER NOT NULL,
    proof_kind TEXT NOT NULL,
    CONSTRAINT erasure_flush_confirmation_operation_key_unique UNIQUE (operation_key),
    CONSTRAINT erasure_flush_confirmation_pkey PRIMARY KEY (epoch, stream_id, seq),
    CONSTRAINT erasure_flush_confirmation_arrival_seq_check CHECK ((arrival_seq >= 1)),
    CONSTRAINT erasure_flush_confirmation_checksum_check CHECK ((length(CAST(checksum AS BLOB)) = 32)),
    CONSTRAINT erasure_flush_confirmation_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_flush_confirmation_operation_key_check CHECK ((length(CAST(operation_key AS BLOB)) = 16)),
    CONSTRAINT erasure_flush_confirmation_proof_kind_check CHECK ((proof_kind = 'synthetic')),
    CONSTRAINT erasure_flush_confirmation_seq_check CHECK ((seq >= 1)),
    CONSTRAINT erasure_flush_confirmation_stream_id_check CHECK ((length(CAST(stream_id AS BLOB)) = 16))
);

CREATE TABLE erasure_outbox (
    operation_key BLOB NOT NULL,
    epoch INTEGER NOT NULL,
    stream_id BLOB NOT NULL,
    seq INTEGER NOT NULL,
    kind INTEGER NOT NULL,
    record BLOB NOT NULL,
    CONSTRAINT erasure_outbox_operation_key_unique UNIQUE (operation_key),
    CONSTRAINT erasure_outbox_pkey PRIMARY KEY (epoch, stream_id, seq),
    CONSTRAINT erasure_outbox_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_outbox_kind_check CHECK (((kind >= 1) AND (kind <= 9))),
    CONSTRAINT erasure_outbox_operation_key_check CHECK ((length(CAST(operation_key AS BLOB)) = 16)),
    CONSTRAINT erasure_outbox_record_check CHECK (((length(CAST(record AS BLOB)) >= 1) AND (length(CAST(record AS BLOB)) <= 65536))),
    CONSTRAINT erasure_outbox_seq_check CHECK ((seq >= 1)),
    CONSTRAINT erasure_outbox_stream_id_check CHECK ((length(CAST(stream_id AS BLOB)) = 16))
);

CREATE TABLE erasure_stream_counter (
    epoch INTEGER NOT NULL,
    stream_id BLOB NOT NULL,
    last_position INTEGER NOT NULL,
    CONSTRAINT erasure_stream_counter_pkey PRIMARY KEY (epoch, stream_id),
    CONSTRAINT erasure_stream_counter_epoch_check CHECK ((epoch >= 1)),
    CONSTRAINT erasure_stream_counter_last_position_check CHECK ((last_position >= 0)),
    CONSTRAINT erasure_stream_counter_stream_id_check CHECK ((length(CAST(stream_id AS BLOB)) = 16))
);

CREATE TABLE file_upload_grants (
    file_id INTEGER NOT NULL,
    owner_id INTEGER NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT file_upload_grants_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT file_upload_grants_pkey PRIMARY KEY (file_id),
    CONSTRAINT file_upload_grants_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE CASCADE,
    CONSTRAINT file_upload_grants_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE files (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uploader_id INTEGER NOT NULL,
    access_hash INTEGER NOT NULL,
    size INTEGER NOT NULL,
    mime_type TEXT NOT NULL,
    file_name TEXT NOT NULL,
    stored INTEGER DEFAULT 0 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT files_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    subtype_rights TEXT,
    media_kind TEXT DEFAULT 'document' NOT NULL,
    width INTEGER,
    height INTEGER,
    content_sha256 BLOB,
    CONSTRAINT files_uploader_id_fkey FOREIGN KEY (uploader_id) REFERENCES users(id),
    CONSTRAINT files_content_sha256_length CHECK (((content_sha256 IS NULL) OR (length(CAST(content_sha256 AS BLOB)) = 32))),
    CONSTRAINT files_id_positive CHECK ((id > 0)),
    CONSTRAINT files_media_metadata_valid CHECK ((((media_kind = 'document') AND (width IS NULL) AND (height IS NULL) AND ((subtype_rights IS NULL) OR (NOT sqlite_text_array_contains(subtype_rights, 'send_photos')))) OR ((media_kind = 'photo') AND (stored = 1) AND (width IS NOT NULL) AND (height IS NOT NULL) AND ((width >= 1) AND (width <= 10000)) AND ((height >= 1) AND (height <= 10000)) AND (((width) + (height)) <= 10000) AND ((max(width, height)) <= ((min(width, height)) * 20)) AND (((width) * (height)) <= 16777216) AND (subtype_rights IS NOT NULL) AND sqlite_text_array_equals(subtype_rights, '["send_photos"]')))),
    CONSTRAINT files_subtype_rights_valid CHECK (((subtype_rights IS NULL) OR (sqlite_text_array_valid(subtype_rights, '["send_stickers", "send_gifs", "send_videos", "send_roundvideos", "send_audios", "send_voices", "send_photos"]'))))
);

CREATE TABLE fleet_live_accounts (
    generation TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    CONSTRAINT fleet_live_accounts_pkey PRIMARY KEY (generation, user_id),
    CONSTRAINT fleet_live_accounts_generation_check CHECK (((length(generation) = 32 AND generation NOT GLOB '*[^0-9a-f]*'))),
    CONSTRAINT fleet_live_accounts_user_id_check CHECK ((user_id > 0))
);

CREATE TABLE fleet_process_snapshots (
    generation TEXT NOT NULL,
    replica_id TEXT,
    version TEXT DEFAULT '' NOT NULL,
    process_started_at INTEGER NOT NULL CONSTRAINT fleet_process_snapshots_process_started_at_integer CHECK (process_started_at IS NULL OR typeof(process_started_at) = 'integer'),
    heartbeat_at INTEGER NOT NULL CONSTRAINT fleet_process_snapshots_heartbeat_at_integer CHECK (heartbeat_at IS NULL OR typeof(heartbeat_at) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT fleet_process_snapshots_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    connections INTEGER NOT NULL,
    sessions INTEGER NOT NULL,
    accounts_complete INTEGER NOT NULL,
    CONSTRAINT fleet_process_snapshots_pkey PRIMARY KEY (generation),
    CONSTRAINT fleet_process_snapshots_check CHECK ((process_started_at <= heartbeat_at)),
    CONSTRAINT fleet_process_snapshots_check1 CHECK ((heartbeat_at < expires_at)),
    CONSTRAINT fleet_process_snapshots_check2 CHECK ((accounts_complete = (sessions <= 100000))),
    CONSTRAINT fleet_process_snapshots_connections_check CHECK ((connections >= 0)),
    CONSTRAINT fleet_process_snapshots_generation_check CHECK (((length(generation) = 32 AND generation NOT GLOB '*[^0-9a-f]*'))),
    CONSTRAINT fleet_process_snapshots_replica_id_check CHECK (((replica_id IS NULL) OR ((length(replica_id) BETWEEN 1 AND 64 AND replica_id NOT GLOB '*[^A-Za-z0-9._-]*')))),
    CONSTRAINT fleet_process_snapshots_sessions_check CHECK ((sessions >= 0)),
    CONSTRAINT fleet_process_snapshots_version_check CHECK (((length(version) <= 128) AND (version NOT GLOB '*[^A-Za-z0-9._+-]*')))
);

CREATE TABLE language_catalog_changes (
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    version INTEGER NOT NULL,
    key TEXT NOT NULL,
    kind INTEGER NOT NULL,
    value TEXT NOT NULL,
    plural_zero TEXT,
    plural_one TEXT,
    plural_two TEXT,
    plural_few TEXT,
    plural_many TEXT,
    plural_other TEXT,
    deleted INTEGER NOT NULL,
    CONSTRAINT language_catalog_changes_pkey PRIMARY KEY (lang_pack, lang_code, version, key),
    CONSTRAINT language_catalog_changes_check CHECK ((deleted OR ((kind = 0) AND (plural_zero IS NULL) AND (plural_one IS NULL) AND (plural_two IS NULL) AND (plural_few IS NULL) AND (plural_many IS NULL) AND (plural_other IS NULL)) OR ((kind = 1) AND (plural_other IS NOT NULL)))),
    CONSTRAINT language_catalog_changes_kind_check CHECK ((kind IN (0, 1))),
    CONSTRAINT language_catalog_changes_version_check CHECK ((version > 0))
);

CREATE TABLE language_catalog_current_strings (
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    key TEXT NOT NULL,
    kind INTEGER NOT NULL,
    value TEXT NOT NULL,
    plural_zero TEXT,
    plural_one TEXT,
    plural_two TEXT,
    plural_few TEXT,
    plural_many TEXT,
    plural_other TEXT,
    deleted INTEGER NOT NULL,
    last_changed_version INTEGER NOT NULL,
    CONSTRAINT language_catalog_current_strings_pkey PRIMARY KEY (lang_pack, lang_code, key),
    CONSTRAINT language_catalog_current_strings_check CHECK ((deleted OR ((kind = 0) AND (plural_zero IS NULL) AND (plural_one IS NULL) AND (plural_two IS NULL) AND (plural_few IS NULL) AND (plural_many IS NULL) AND (plural_other IS NULL)) OR ((kind = 1) AND (plural_other IS NOT NULL)))),
    CONSTRAINT language_catalog_current_strings_kind_check CHECK ((kind IN (0, 1))),
    CONSTRAINT language_catalog_current_strings_last_changed_version_check CHECK ((last_changed_version > 0))
);

CREATE TABLE language_catalog_packs (
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    current_version INTEGER NOT NULL,
    name TEXT NOT NULL,
    native_name TEXT NOT NULL,
    plural_code TEXT NOT NULL,
    current_content_sha256 BLOB NOT NULL,
    current_manifest_sha256 BLOB NOT NULL,
    source_url TEXT NOT NULL,
    source_revision TEXT NOT NULL,
    source_sha256 BLOB NOT NULL,
    source_notice TEXT NOT NULL,
    attribution TEXT NOT NULL,
    updated_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT language_catalog_packs_updated_at_integer CHECK (updated_at IS NULL OR typeof(updated_at) = 'integer'),
    CONSTRAINT language_catalog_packs_pkey PRIMARY KEY (lang_pack, lang_code),
    CONSTRAINT language_catalog_packs_current_content_sha256_check CHECK ((length(CAST(current_content_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_packs_current_manifest_sha256_check CHECK ((length(CAST(current_manifest_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_packs_current_version_check CHECK ((current_version > 0)),
    CONSTRAINT language_catalog_packs_source_sha256_check CHECK ((length(CAST(source_sha256 AS BLOB)) = 32))
);

CREATE TABLE language_catalog_publication_audit (
    id INTEGER PRIMARY KEY,
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    old_version INTEGER,
    new_version INTEGER NOT NULL,
    source_commit_sha TEXT NOT NULL,
    source_revision TEXT NOT NULL,
    source_sha256 BLOB NOT NULL,
    content_sha256 BLOB NOT NULL,
    manifest_sha256 BLOB NOT NULL,
    validator_result TEXT NOT NULL,
    os_user TEXT NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT language_catalog_publication_audit_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT language_catalog_publication_audit_content_sha256_check CHECK ((length(CAST(content_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_publication_audit_manifest_sha256_check CHECK ((length(CAST(manifest_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_publication_audit_new_version_check CHECK ((new_version > 0)),
    CONSTRAINT language_catalog_publication_audit_old_version_check CHECK (((old_version IS NULL) OR (old_version >= 0))),
    CONSTRAINT language_catalog_publication_audit_source_sha256_check CHECK ((length(CAST(source_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_publication_audit_validator_result_check CHECK ((validator_result = 'valid'))
);

CREATE TABLE language_catalog_tombstones (
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    version INTEGER NOT NULL,
    key TEXT NOT NULL,
    CONSTRAINT language_catalog_tombstones_pkey PRIMARY KEY (lang_pack, lang_code, version, key),
    CONSTRAINT language_catalog_tombstones_version_check CHECK ((version > 0))
);

CREATE TABLE language_catalog_versions (
    lang_pack TEXT NOT NULL,
    lang_code TEXT NOT NULL,
    version INTEGER NOT NULL,
    name TEXT NOT NULL,
    native_name TEXT NOT NULL,
    plural_code TEXT NOT NULL,
    content_sha256 BLOB NOT NULL,
    manifest_sha256 BLOB NOT NULL,
    source_url TEXT NOT NULL,
    source_revision TEXT NOT NULL,
    source_sha256 BLOB NOT NULL,
    source_notice TEXT NOT NULL,
    attribution TEXT NOT NULL,
    published_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT language_catalog_versions_published_at_integer CHECK (published_at IS NULL OR typeof(published_at) = 'integer'),
    CONSTRAINT language_catalog_versions_pkey PRIMARY KEY (lang_pack, lang_code, version),
    CONSTRAINT language_catalog_versions_content_sha256_check CHECK ((length(CAST(content_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_versions_manifest_sha256_check CHECK ((length(CAST(manifest_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_versions_source_sha256_check CHECK ((length(CAST(source_sha256 AS BLOB)) = 32)),
    CONSTRAINT language_catalog_versions_version_check CHECK ((version > 0))
);

CREATE TABLE message_delete_capacity_refusals (
    owner_id INTEGER NOT NULL,
    total INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT message_delete_capacity_refusals_pkey PRIMARY KEY (owner_id),
    CONSTRAINT message_delete_capacity_refusals_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT message_delete_capacity_refusals_total_check CHECK ((total >= 0))
);

CREATE TABLE message_delete_receipts (
    owner_id INTEGER NOT NULL,
    auth_key_id BLOB NOT NULL,
    session_id INTEGER NOT NULL,
    msg_id INTEGER NOT NULL,
    method TEXT NOT NULL,
    id_space TEXT NOT NULL,
    revoke INTEGER NOT NULL,
    target_ids TEXT NOT NULL,
    pts INTEGER NOT NULL,
    pts_count INTEGER NOT NULL,
    receipt_key BLOB NOT NULL,
    state TEXT NOT NULL,
    operation_key BLOB,
    epoch INTEGER,
    stream_id BLOB,
    "position" INTEGER,
    confirmed_at INTEGER CONSTRAINT message_delete_receipts_confirmed_at_integer CHECK (confirmed_at IS NULL OR typeof(confirmed_at) = 'integer'),
    local_completed_at INTEGER CONSTRAINT message_delete_receipts_local_completed_at_integer CHECK (local_completed_at IS NULL OR typeof(local_completed_at) = 'integer'),
    retain_until INTEGER CONSTRAINT message_delete_receipts_retain_until_integer CHECK (retain_until IS NULL OR typeof(retain_until) = 'integer'),
    CONSTRAINT message_delete_receipts_key_unique UNIQUE (receipt_key),
    CONSTRAINT message_delete_receipts_pkey PRIMARY KEY (owner_id, auth_key_id, session_id, msg_id),
    CONSTRAINT message_delete_receipts_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT message_delete_receipts_auth_key_id_check CHECK ((length(CAST(auth_key_id AS BLOB)) = 8)),
    CONSTRAINT message_delete_receipts_capture_reference CHECK ((((operation_key IS NULL) AND (epoch IS NULL) AND (stream_id IS NULL) AND ("position" IS NULL)) OR ((operation_key IS NOT NULL) AND (length(CAST(operation_key AS BLOB)) = 16) AND (operation_key <> X'00000000000000000000000000000000') AND (epoch IS NOT NULL) AND (epoch >= 1) AND (stream_id IS NOT NULL) AND (length(CAST(stream_id AS BLOB)) = 16) AND (stream_id <> X'00000000000000000000000000000000') AND ("position" IS NOT NULL) AND ("position" >= 1)))),
    CONSTRAINT message_delete_receipts_id_space_check CHECK ((id_space = 'owner_message')),
    CONSTRAINT message_delete_receipts_method_check CHECK ((method = 'messages.deleteMessages')),
    CONSTRAINT message_delete_receipts_pts_check CHECK ((pts >= 0)),
    CONSTRAINT message_delete_receipts_pts_count_check CHECK ((pts_count >= 0)),
    CONSTRAINT message_delete_receipts_receipt_key_check CHECK (((length(CAST(receipt_key AS BLOB)) = 16) AND (receipt_key <> X'00000000000000000000000000000000'))),
    CONSTRAINT message_delete_receipts_retention CHECK ((((confirmed_at IS NULL) OR 1) AND ((local_completed_at IS NULL) OR 1) AND ((retain_until IS NULL) OR (1 AND (retain_until >= (COALESCE(confirmed_at, local_completed_at) + 8380800000000)))))),
    CONSTRAINT message_delete_receipts_state CHECK ((((state = 'pending') AND (operation_key IS NOT NULL) AND (json_array_length(target_ids) > 0) AND (confirmed_at IS NULL) AND (local_completed_at IS NULL) AND (retain_until IS NULL)) OR ((state = 'confirmed') AND (operation_key IS NOT NULL) AND (json_array_length(target_ids) > 0) AND (confirmed_at IS NOT NULL) AND (local_completed_at IS NULL) AND (retain_until IS NOT NULL)) OR ((state = 'local_no_change') AND (operation_key IS NULL) AND (confirmed_at IS NULL) AND (local_completed_at IS NOT NULL) AND (retain_until IS NOT NULL)))),
    CONSTRAINT message_delete_receipts_target_ids_check CHECK (message_delete_receipt_targets_are_normalized(target_ids))
);

CREATE TABLE message_events (
    owner_id INTEGER NOT NULL,
    pts INTEGER NOT NULL,
    type INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    CONSTRAINT message_events_pkey PRIMARY KEY (owner_id, pts),
    CONSTRAINT message_events_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id)
);

CREATE TABLE message_reactions (
    owner_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    reactor_id INTEGER NOT NULL,
    reaction TEXT NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT message_reactions_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT message_reactions_pk PRIMARY KEY (owner_id, local_id, reactor_id)
);

CREATE TABLE message_search_posting_counts (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    posting_count INTEGER NOT NULL,
    CONSTRAINT message_search_posting_counts_pkey PRIMARY KEY (owner_id, peer_type, peer_id, lexeme),
    CONSTRAINT message_search_posting_counts_posting_count_check CHECK ((posting_count >= 0))
);

CREATE TABLE message_search_postings (
    owner_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    lexeme TEXT NOT NULL,
    CONSTRAINT message_search_postings_pkey PRIMARY KEY (owner_id, local_id, lexeme),
    CONSTRAINT message_search_postings_owner_id_local_id_fkey FOREIGN KEY (owner_id, local_id) REFERENCES messages(owner_id, local_id) ON DELETE CASCADE
);

CREATE TABLE message_search_unready_dialogs (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    last_local_id INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT message_search_unready_dialogs_pkey PRIMARY KEY (owner_id, peer_type, peer_id)
);

CREATE TABLE messages (
    owner_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    from_id INTEGER NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT messages_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    message TEXT NOT NULL,
    "out" INTEGER NOT NULL,
    edit_date INTEGER CONSTRAINT messages_edit_date_integer CHECK (edit_date IS NULL OR typeof(edit_date) = 'integer'),
    deleted INTEGER DEFAULT 0 NOT NULL,
    random_id INTEGER DEFAULT 0 NOT NULL,
    peer_local_id INTEGER DEFAULT 0 NOT NULL,
    peer_type INTEGER DEFAULT 1 NOT NULL,
    fanout_id INTEGER DEFAULT 0 NOT NULL,
    action_type INTEGER DEFAULT 0 NOT NULL,
    action_user_id INTEGER DEFAULT 0 NOT NULL,
    file_id INTEGER DEFAULT 0 NOT NULL,
    reply_to_msg_id INTEGER,
    fwd_from_id INTEGER,
    fwd_date INTEGER CONSTRAINT messages_fwd_date_integer CHECK (fwd_date IS NULL OR typeof(fwd_date) = 'integer'),
    fwd_channel_id INTEGER,
    fwd_channel_post INTEGER,
    message_tsv TEXT,
    reply_to_trusted INTEGER DEFAULT 0 NOT NULL,
    grouped_id INTEGER,
    fwd_post_author TEXT,
    ttl_period INTEGER DEFAULT 0 NOT NULL,
    expires_at INTEGER CONSTRAINT messages_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    entities TEXT,
    sticker_document_id INTEGER,
    CONSTRAINT messages_pkey PRIMARY KEY (owner_id, local_id),
    CONSTRAINT messages_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id),
    CONSTRAINT messages_ttl_period_check CHECK ((ttl_period IN (0, 86400, 604800, 2592000)))
);

CREATE TABLE notify_settings_difference_cursors (
    auth_key_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    cutoff INTEGER NOT NULL CONSTRAINT notify_settings_difference_cursors_cutoff_integer CHECK (cutoff IS NULL OR typeof(cutoff) = 'integer'),
    resume_date INTEGER NOT NULL,
    secret_chat_resume_at INTEGER CONSTRAINT notify_settings_difference_curso_secret_chat_resume_at_not_null NOT NULL CONSTRAINT notify_settings_difference_cursors_secret_chat_resume_at_integer CHECK (secret_chat_resume_at IS NULL OR typeof(secret_chat_resume_at) = 'integer'),
    secret_chat_resume_id INTEGER,
    secret_chat_acknowledged TEXT DEFAULT '[]' CONSTRAINT notify_settings_difference_cu_secret_chat_acknowledged_not_null NOT NULL,
    secret_chat_issued TEXT DEFAULT '[]' NOT NULL,
    last_changed_at INTEGER NOT NULL CONSTRAINT notify_settings_difference_cursors_last_changed_at_integer CHECK (last_changed_at IS NULL OR typeof(last_changed_at) = 'integer'),
    last_scope INTEGER NOT NULL,
    last_peer_type INTEGER NOT NULL,
    last_peer_id INTEGER NOT NULL,
    state_pts INTEGER NOT NULL,
    state_qts INTEGER NOT NULL,
    state_date INTEGER NOT NULL,
    state_seq INTEGER NOT NULL,
    CONSTRAINT notify_settings_difference_cursors_pkey PRIMARY KEY (auth_key_id),
    CONSTRAINT notify_settings_difference_cursors_auth_key_id_fkey FOREIGN KEY (auth_key_id) REFERENCES auth_keys(id) ON DELETE CASCADE,
    CONSTRAINT notify_settings_difference_cursors_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE owner_dialog_counts (
    owner_id INTEGER NOT NULL,
    dialog_count INTEGER DEFAULT 0 NOT NULL,
    initialized INTEGER DEFAULT 0 NOT NULL,
    dialog_unread_total INTEGER DEFAULT 0 NOT NULL,
    dialog_unread_initialized INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT owner_dialog_counts_pkey PRIMARY KEY (owner_id),
    CONSTRAINT owner_dialog_counts_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT owner_dialog_counts_dialog_count_check CHECK ((dialog_count >= 0)),
    CONSTRAINT owner_dialog_counts_dialog_unread_total_check CHECK ((dialog_unread_total >= 0))
);

CREATE TABLE peer_settings_bar_dismissals (
    owner_id INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    CONSTRAINT peer_settings_bar_dismissals_pkey PRIMARY KEY (owner_id, peer_id),
    CONSTRAINT peer_settings_bar_dismissals_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT peer_settings_bar_dismissals_peer_id_fkey FOREIGN KEY (peer_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT peer_settings_bar_dismissals_check CHECK ((owner_id <> peer_id))
);

CREATE TABLE phone_codes (
    phone TEXT NOT NULL,
    code_hash TEXT NOT NULL,
    code TEXT NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT phone_codes_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    attempts INTEGER DEFAULT 0 NOT NULL,
    consumed_at INTEGER CONSTRAINT phone_codes_consumed_at_integer CHECK (consumed_at IS NULL OR typeof(consumed_at) = 'integer'),
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT phone_codes_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    id INTEGER NOT NULL,
    turnstile_action TEXT,
    turnstile_auth_key_id INTEGER,
    CONSTRAINT phone_codes_code_hash_key UNIQUE (code_hash)
);

CREATE TABLE phone_lookups (
    caller_id INTEGER NOT NULL,
    phone TEXT NOT NULL,
    looked_up_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT phone_lookups_looked_up_at_integer CHECK (looked_up_at IS NULL OR typeof(looked_up_at) = 'integer'),
    CONSTRAINT phone_lookups_pkey PRIMARY KEY (caller_id, phone, looked_up_at),
    CONSTRAINT phone_lookups_caller_id_fkey FOREIGN KEY (caller_id) REFERENCES users(id)
);

CREATE TABLE photo_derivatives (
    file_id INTEGER NOT NULL,
    m_width INTEGER,
    m_height INTEGER,
    m_size INTEGER,
    m_bytes BLOB,
    stripped BLOB NOT NULL,
    CONSTRAINT photo_derivatives_pkey PRIMARY KEY (file_id),
    CONSTRAINT photo_derivatives_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE CASCADE,
    CONSTRAINT photo_derivatives_m_dimensions_valid CHECK (((m_width IS NULL) OR (((m_width >= 1) AND (m_width <= 320)) AND ((m_height >= 1) AND (m_height <= 320)) AND (max(m_width, m_height) = 320)))),
    CONSTRAINT photo_derivatives_m_fields_present CHECK ((((m_width IS NULL) AND (m_height IS NULL) AND (m_size IS NULL) AND (m_bytes IS NULL)) OR ((m_width IS NOT NULL) AND (m_height IS NOT NULL) AND (m_size IS NOT NULL) AND (m_bytes IS NOT NULL)))),
    CONSTRAINT photo_derivatives_m_size_valid CHECK (((m_size IS NULL) OR (((m_size >= 1) AND (m_size <= 65536)) AND (m_size = length(CAST(m_bytes AS BLOB)))))),
    CONSTRAINT photo_derivatives_stripped_valid CHECK (
CASE
    WHEN ((length(CAST(stripped AS BLOB)) >= 3) AND (length(CAST(stripped AS BLOB)) <= 2048)) THEN ((sqlite_blob_byte(stripped, 0) = 1) AND ((sqlite_blob_byte(stripped, 1) >= 1) AND (sqlite_blob_byte(stripped, 1) <= 40)) AND ((sqlite_blob_byte(stripped, 2) >= 1) AND (sqlite_blob_byte(stripped, 2) <= 40)))
    ELSE 0
END)
);

CREATE TABLE poll_message_copies (
    owner_id INTEGER NOT NULL,
    local_id INTEGER NOT NULL,
    poll_id INTEGER NOT NULL,
    custom_emoji_document_ids TEXT DEFAULT '[]' NOT NULL,
    CONSTRAINT poll_message_copies_pkey PRIMARY KEY (owner_id, local_id),
    CONSTRAINT poll_message_copies_owner_id_local_id_fkey FOREIGN KEY (owner_id, local_id) REFERENCES messages(owner_id, local_id) ON DELETE CASCADE,
    CONSTRAINT poll_message_copies_poll_id_fkey FOREIGN KEY (poll_id) REFERENCES polls(id) ON DELETE CASCADE
);

CREATE TABLE poll_options (
    poll_id INTEGER NOT NULL,
    option BLOB NOT NULL,
    text BLOB NOT NULL,
    correct INTEGER DEFAULT 0 NOT NULL,
    "position" INTEGER NOT NULL,
    media_url TEXT,
    CONSTRAINT poll_options_pkey PRIMARY KEY (poll_id, option),
    CONSTRAINT poll_options_poll_id_position_key UNIQUE (poll_id, "position"),
    CONSTRAINT poll_options_poll_id_fkey FOREIGN KEY (poll_id) REFERENCES polls(id) ON DELETE CASCADE,
    CONSTRAINT poll_options_media_url_length_check CHECK (((media_url IS NULL) OR ((length(CAST(media_url AS BLOB)) >= 1) AND (length(CAST(media_url AS BLOB)) <= 2048)))),
    CONSTRAINT poll_options_option_check CHECK (((length(CAST(option AS BLOB)) >= 1) AND (length(CAST(option AS BLOB)) <= 100))),
    CONSTRAINT poll_options_position_check CHECK ((("position" >= 0) AND ("position" <= 9))),
    CONSTRAINT poll_options_text_check CHECK (((length(CAST(text AS BLOB)) >= 1) AND (length(CAST(text AS BLOB)) <= 4096)))
);

CREATE TABLE poll_vote_options (
    poll_id INTEGER NOT NULL,
    voter_id INTEGER NOT NULL,
    option BLOB NOT NULL,
    CONSTRAINT poll_vote_options_pkey PRIMARY KEY (poll_id, voter_id, option),
    CONSTRAINT poll_vote_options_poll_id_option_fkey FOREIGN KEY (poll_id, option) REFERENCES poll_options(poll_id, option) ON DELETE CASCADE,
    CONSTRAINT poll_vote_options_poll_id_voter_id_fkey FOREIGN KEY (poll_id, voter_id) REFERENCES poll_votes(poll_id, voter_id) ON DELETE CASCADE
);

CREATE TABLE poll_votes (
    poll_id INTEGER NOT NULL,
    voter_id INTEGER NOT NULL,
    first_voted_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT poll_votes_first_voted_at_integer CHECK (first_voted_at IS NULL OR typeof(first_voted_at) = 'integer'),
    CONSTRAINT poll_votes_pkey PRIMARY KEY (poll_id, voter_id),
    CONSTRAINT poll_votes_poll_id_fkey FOREIGN KEY (poll_id) REFERENCES polls(id) ON DELETE CASCADE,
    CONSTRAINT poll_votes_voter_id_fkey FOREIGN KEY (voter_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE polls (
    id INTEGER NOT NULL,
    creator_id INTEGER NOT NULL,
    random_id INTEGER DEFAULT 0 NOT NULL,
    source_local_id INTEGER NOT NULL,
    question BLOB NOT NULL,
    public_voters INTEGER DEFAULT 0 NOT NULL,
    multiple_choice INTEGER DEFAULT 0 NOT NULL,
    quiz INTEGER DEFAULT 0 NOT NULL,
    shuffle_answers INTEGER DEFAULT 0 NOT NULL,
    revoting_disabled INTEGER DEFAULT 0 NOT NULL,
    closed INTEGER DEFAULT 0 NOT NULL,
    close_date INTEGER CONSTRAINT polls_close_date_integer CHECK (close_date IS NULL OR typeof(close_date) = 'integer'),
    solution BLOB,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT polls_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    description_entities TEXT DEFAULT '{"version": 1, "entities": []}' NOT NULL,
    CONSTRAINT polls_pkey PRIMARY KEY (id),
    CONSTRAINT polls_creator_id_fkey FOREIGN KEY (creator_id) REFERENCES users(id),
    CONSTRAINT polls_check CHECK (((NOT quiz) OR revoting_disabled)),
    CONSTRAINT polls_id_check CHECK ((id > 0)),
    CONSTRAINT polls_question_check CHECK (((length(CAST(question AS BLOB)) >= 1) AND (length(CAST(question AS BLOB)) <= 4096)))
);

CREATE TABLE profile_delete_operation (
    user_id INTEGER NOT NULL,
    auth_key_id INTEGER NOT NULL,
    session_id INTEGER NOT NULL,
    msg_id INTEGER NOT NULL,
    operation_key BLOB NOT NULL,
    target_file_id INTEGER,
    client_file_id INTEGER,
    clear_revision INTEGER,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT profile_delete_operation_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT profile_delete_operation_operation_key_key UNIQUE (operation_key),
    CONSTRAINT profile_delete_operation_pkey PRIMARY KEY (user_id, auth_key_id, session_id, msg_id),
    CONSTRAINT profile_delete_operation_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT profile_delete_operation_clear_revision_check CHECK (((clear_revision IS NULL) OR (clear_revision >= 0))),
    CONSTRAINT profile_delete_operation_operation_key_check CHECK ((length(CAST(operation_key AS BLOB)) = 16))
);

CREATE TABLE profile_photo_state (
    user_id INTEGER NOT NULL,
    current_file_id INTEGER,
    mutation_revision INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT profile_photo_state_pkey PRIMARY KEY (user_id),
    CONSTRAINT profile_photo_state_current_is_own_gallery_entry FOREIGN KEY (user_id, current_file_id) REFERENCES user_photos(user_id, file_id) ON DELETE RESTRICT,
    CONSTRAINT profile_photo_state_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT profile_photo_state_mutation_revision_check CHECK ((mutation_revision >= 0))
);

CREATE TABLE profile_upload_receipt (
    user_id INTEGER NOT NULL,
    client_file_id INTEGER NOT NULL,
    file_id INTEGER,
    state INTEGER NOT NULL,
    request_size INTEGER NOT NULL,
    part_count INTEGER NOT NULL,
    payload_digest BLOB NOT NULL,
    media_mode TEXT NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT profile_upload_receipt_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    updated_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT profile_upload_receipt_updated_at_integer CHECK (updated_at IS NULL OR typeof(updated_at) = 'integer'),
    CONSTRAINT profile_upload_receipt_pkey PRIMARY KEY (user_id, client_file_id),
    CONSTRAINT profile_upload_receipt_file_owned_by_owner FOREIGN KEY (file_id, user_id) REFERENCES files(id, uploader_id) ON DELETE NO ACTION,
    CONSTRAINT profile_upload_receipt_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT profile_upload_receipt_media_mode_check CHECK ((media_mode = 'photo')),
    CONSTRAINT profile_upload_receipt_part_count_check CHECK ((part_count >= 0)),
    CONSTRAINT profile_upload_receipt_payload_digest_check CHECK ((length(CAST(payload_digest AS BLOB)) = 32)),
    CONSTRAINT profile_upload_receipt_request_size_check CHECK ((request_size >= 0)),
    CONSTRAINT profile_upload_receipt_state_check CHECK ((state IN (0, 1, 2)))
);

CREATE TABLE public_send_code_ip_calls (
    ip_key TEXT NOT NULL,
    token_count INTEGER NOT NULL,
    window_start INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT public_send_code_ip_calls_window_start_integer CHECK (window_start IS NULL OR typeof(window_start) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT public_send_code_ip_calls_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT public_send_code_ip_calls_pkey PRIMARY KEY (ip_key)
);

CREATE TABLE public_send_code_ip_phones (
    ip_key TEXT NOT NULL,
    phone TEXT NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT public_send_code_ip_phones_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT public_send_code_ip_phones_pkey PRIMARY KEY (ip_key, phone)
);

CREATE TABLE public_sign_in_fail_calls (
    ip_key TEXT NOT NULL,
    token_count INTEGER NOT NULL,
    window_start INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT public_sign_in_fail_calls_window_start_integer CHECK (window_start IS NULL OR typeof(window_start) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT public_sign_in_fail_calls_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT public_sign_in_fail_calls_pkey PRIMARY KEY (ip_key)
);

CREATE TABLE rate_limits (
    subject_id INTEGER NOT NULL,
    surface TEXT NOT NULL,
    token_count INTEGER DEFAULT 0 NOT NULL,
    window_start INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT rate_limits_window_start_integer CHECK (window_start IS NULL OR typeof(window_start) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT rate_limits_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT rate_limits_pkey PRIMARY KEY (subject_id, surface)
);

CREATE TABLE registration_invites (
    id INTEGER PRIMARY KEY,
    handle TEXT,
    secret_digest BLOB NOT NULL,
    issued_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT registration_invites_issued_at_integer CHECK (issued_at IS NULL OR typeof(issued_at) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT registration_invites_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    state TEXT DEFAULT 'issued' NOT NULL,
    consumed_at INTEGER CONSTRAINT registration_invites_consumed_at_integer CHECK (consumed_at IS NULL OR typeof(consumed_at) = 'integer'),
    revoked_at INTEGER CONSTRAINT registration_invites_revoked_at_integer CHECK (revoked_at IS NULL OR typeof(revoked_at) = 'integer'),
    inviter_user_id INTEGER,
    consumed_by_user_id INTEGER,
    CONSTRAINT registration_invites_consumed_by_user_id_fkey FOREIGN KEY (consumed_by_user_id) REFERENCES users(id),
    CONSTRAINT registration_invites_inviter_user_id_fkey FOREIGN KEY (inviter_user_id) REFERENCES users(id),
    CONSTRAINT registration_invites_check CHECK ((expires_at > issued_at)),
    CONSTRAINT registration_invites_check1 CHECK ((expires_at <= (issued_at + '30 days'))),
    CONSTRAINT registration_invites_check2 CHECK ((((state IN ('issued', 'expired')) AND (consumed_at IS NULL) AND (revoked_at IS NULL)) OR ((state = 'consumed') AND (consumed_at IS NOT NULL) AND (revoked_at IS NULL)) OR ((state = 'revoked') AND (consumed_at IS NULL) AND (revoked_at IS NOT NULL)))),
    CONSTRAINT registration_invites_handle_check CHECK ((handle <> '')),
    CONSTRAINT registration_invites_handle_inviter_kind_check CHECK ((((handle IS NOT NULL) AND (handle <> '') AND (inviter_user_id IS NULL)) OR ((handle IS NULL) AND (inviter_user_id IS NOT NULL)))),
    CONSTRAINT registration_invites_secret_digest_check CHECK ((length(CAST(secret_digest AS BLOB)) = 32)),
    CONSTRAINT registration_invites_state_check CHECK ((state IN ('issued', 'consumed', 'revoked', 'expired')))
);

CREATE TABLE saved_gifs (
    owner_id INTEGER NOT NULL,
    file_id INTEGER NOT NULL,
    saved_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT saved_gifs_saved_at_integer CHECK (saved_at IS NULL OR typeof(saved_at) = 'integer'),
    CONSTRAINT saved_gifs_pkey PRIMARY KEY (owner_id, file_id),
    CONSTRAINT saved_gifs_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE secret_chats (
    id INTEGER NOT NULL,
    admin_id INTEGER NOT NULL,
    participant_id INTEGER NOT NULL,
    state TEXT NOT NULL,
    g_a_hash BLOB,
    g_a BLOB,
    g_a_or_b BLOB,
    key_fingerprint INTEGER,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT secret_chats_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    random_id INTEGER DEFAULT 0 NOT NULL,
    withheld INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT secret_chats_pkey PRIMARY KEY (id),
    CONSTRAINT secret_chats_admin_id_fkey FOREIGN KEY (admin_id) REFERENCES users(id),
    CONSTRAINT secret_chats_participant_id_fkey FOREIGN KEY (participant_id) REFERENCES users(id),
    CONSTRAINT secret_chats_state_check CHECK ((state IN ('requested', 'active', 'discarded')))
);

CREATE TABLE send_code_ip_calls (
    ip_key TEXT NOT NULL,
    token_count INTEGER NOT NULL,
    window_start INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT send_code_ip_calls_window_start_integer CHECK (window_start IS NULL OR typeof(window_start) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT send_code_ip_calls_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT send_code_ip_calls_pkey PRIMARY KEY (ip_key)
);

CREATE TABLE send_code_ip_phones (
    ip_key TEXT NOT NULL,
    phone TEXT NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT send_code_ip_phones_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT send_code_ip_phones_pkey PRIMARY KEY (ip_key, phone)
);

CREATE TABLE server_administration (
    singleton_id INTEGER NOT NULL,
    election_closed INTEGER NOT NULL,
    administrator_user_id INTEGER,
    CONSTRAINT server_administration_administrator_user_id_key UNIQUE (administrator_user_id),
    CONSTRAINT server_administration_pkey PRIMARY KEY (singleton_id),
    CONSTRAINT server_administration_administrator_user_id_fkey FOREIGN KEY (administrator_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT server_administration_check CHECK ((election_closed OR (administrator_user_id IS NULL))),
    CONSTRAINT server_administration_singleton_id_check CHECK ((singleton_id = 1))
);

CREATE TABLE server_limit_leases (
    lease_id BLOB NOT NULL,
    subject_id INTEGER NOT NULL,
    surface TEXT NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT server_limit_leases_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT server_limit_leases_pkey PRIMARY KEY (lease_id),
    CONSTRAINT server_limit_leases_lease_id_check CHECK ((length(CAST(lease_id AS BLOB)) = 16))
);

CREATE TABLE sign_in_fail_calls (
    ip_key TEXT NOT NULL,
    token_count INTEGER NOT NULL,
    window_start INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT sign_in_fail_calls_window_start_integer CHECK (window_start IS NULL OR typeof(window_start) = 'integer'),
    expires_at INTEGER NOT NULL CONSTRAINT sign_in_fail_calls_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT sign_in_fail_calls_pkey PRIMARY KEY (ip_key)
);

CREATE TABLE srp_challenges (
    srp_id INTEGER NOT NULL,
    auth_key_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    b_secret BLOB NOT NULL,
    b_public BLOB NOT NULL,
    expires_at INTEGER NOT NULL CONSTRAINT srp_challenges_expires_at_integer CHECK (expires_at IS NULL OR typeof(expires_at) = 'integer'),
    CONSTRAINT srp_challenges_auth_key_id_user_id_key UNIQUE (auth_key_id, user_id),
    CONSTRAINT srp_challenges_pkey PRIMARY KEY (srp_id),
    CONSTRAINT srp_challenges_auth_key_id_fkey FOREIGN KEY (auth_key_id) REFERENCES auth_keys(id) ON DELETE CASCADE,
    CONSTRAINT srp_challenges_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT srp_challenges_srp_id_check CHECK ((srp_id <> 0))
);

CREATE TABLE update_state (
    user_id INTEGER NOT NULL,
    pts INTEGER DEFAULT 0 NOT NULL,
    seq INTEGER DEFAULT 0 NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT update_state_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    next_local_id INTEGER DEFAULT 1 NOT NULL,
    qts INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT update_state_pkey PRIMARY KEY (user_id),
    CONSTRAINT update_state_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE upload_parts (
    user_id INTEGER NOT NULL,
    file_id INTEGER NOT NULL,
    part_index INTEGER NOT NULL,
    date INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT upload_parts_date_integer CHECK (date IS NULL OR typeof(date) = 'integer'),
    size INTEGER DEFAULT 0 NOT NULL,
    blob_key TEXT DEFAULT '' NOT NULL,
    CONSTRAINT upload_parts_pkey PRIMARY KEY (user_id, file_id, part_index),
    CONSTRAINT upload_parts_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE user_contacts (
    owner_id INTEGER NOT NULL,
    contact_id INTEGER NOT NULL,
    CONSTRAINT user_contacts_pkey PRIMARY KEY (owner_id, contact_id),
    CONSTRAINT user_contacts_contact_id_fkey FOREIGN KEY (contact_id) REFERENCES users(id),
    CONSTRAINT user_contacts_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id),
    CONSTRAINT user_contacts_check CHECK ((owner_id <> contact_id))
);

CREATE TABLE user_created_sticker_set_items (
    set_id INTEGER NOT NULL,
    "position" INTEGER NOT NULL,
    file_id INTEGER NOT NULL,
    emoji TEXT NOT NULL,
    keywords TEXT DEFAULT '' NOT NULL,
    format TEXT NOT NULL,
    width INTEGER NOT NULL,
    height INTEGER NOT NULL,
    duration_ns INTEGER DEFAULT 0 NOT NULL,
    mask_coords TEXT,
    content_sha256 BLOB,
    is_active INTEGER DEFAULT 1 NOT NULL,
    CONSTRAINT user_created_sticker_set_items_file_id_key UNIQUE (file_id),
    CONSTRAINT user_created_sticker_set_items_pkey PRIMARY KEY (set_id, "position"),
    CONSTRAINT user_created_sticker_set_items_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE RESTRICT,
    CONSTRAINT user_created_sticker_set_items_set_id_fkey FOREIGN KEY (set_id) REFERENCES user_created_sticker_sets(id) ON DELETE CASCADE,
    CONSTRAINT user_created_sticker_set_items_content_sha256_length CHECK (((content_sha256 IS NULL) OR (length(CAST(content_sha256 AS BLOB)) = 32))),
    CONSTRAINT user_created_sticker_set_items_duration_ns_check CHECK ((duration_ns >= 0)),
    CONSTRAINT user_created_sticker_set_items_emoji_limit CHECK (((length(emoji) >= 1) AND (length(emoji) <= 20))),
    CONSTRAINT user_created_sticker_set_items_format_check CHECK ((format IN ('WEBP', 'TGS', 'WEBM'))),
    CONSTRAINT user_created_sticker_set_items_height_check CHECK ((height > 0)),
    CONSTRAINT user_created_sticker_set_items_keywords_limit CHECK (user_created_sticker_keywords_within_limits(keywords)),
    CONSTRAINT user_created_sticker_set_items_position_check CHECK (("position" >= 0)),
    CONSTRAINT user_created_sticker_set_items_width_check CHECK ((width > 0))
);

CREATE TABLE user_created_sticker_sets (
    id INTEGER PRIMARY KEY,
    access_hash INTEGER NOT NULL,
    creator_id INTEGER NOT NULL,
    title TEXT NOT NULL,
    short_name TEXT NOT NULL,
    software TEXT DEFAULT '' NOT NULL,
    kind TEXT NOT NULL,
    text_color INTEGER DEFAULT 0 NOT NULL,
    item_count INTEGER NOT NULL,
    set_hash INTEGER DEFAULT 1 NOT NULL,
    is_live INTEGER DEFAULT 1 NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_created_sticker_sets_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    thumb_file_id INTEGER,
    thumb_format TEXT,
    thumb_size INTEGER,
    thumb_width INTEGER,
    thumb_height INTEGER,
    thumb_duration_ns INTEGER DEFAULT 0 NOT NULL,
    thumb_version INTEGER DEFAULT 0 NOT NULL,
    thumb_document_id INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT user_created_sticker_sets_access_hash_key UNIQUE (access_hash),
    CONSTRAINT user_created_sticker_sets_creator_id_fkey FOREIGN KEY (creator_id) REFERENCES users(id),
    CONSTRAINT user_created_sticker_sets_thumb_file_id_fkey FOREIGN KEY (thumb_file_id) REFERENCES files(id) ON DELETE RESTRICT,
    CONSTRAINT user_created_sticker_sets_access_hash_check CHECK ((access_hash <> 0)),
    CONSTRAINT user_created_sticker_sets_id_check CHECK ((id > 0)),
    CONSTRAINT user_created_sticker_sets_item_count_check CHECK (((item_count >= 1) AND (item_count <= 200))),
    CONSTRAINT user_created_sticker_sets_kind_check CHECK ((kind IN ('regular', 'mask', 'emojis'))),
    CONSTRAINT user_created_sticker_sets_set_hash_check CHECK (((set_hash >= 1) AND (set_hash <= 2147483647))),
    CONSTRAINT user_created_sticker_sets_short_name_check CHECK (((length(short_name) BETWEEN 1 AND 64 AND substr(short_name, 1, 1) GLOB '[A-Za-z]' AND short_name NOT GLOB '*[^A-Za-z0-9_]*'))),
    CONSTRAINT user_created_sticker_sets_software_check CHECK ((length(CAST(software AS BLOB)) <= 256)),
    CONSTRAINT user_created_sticker_sets_thumb_document_kind_check CHECK (((thumb_document_id >= 0) AND ((thumb_document_id = 0) OR (kind = 'emojis')))),
    CONSTRAINT user_created_sticker_sets_thumb_fields_check CHECK ((((thumb_file_id IS NULL) AND (thumb_format IS NULL) AND (thumb_size IS NULL) AND (thumb_width IS NULL) AND (thumb_height IS NULL) AND (thumb_duration_ns = 0) AND (thumb_version >= 0)) OR ((thumb_file_id IS NOT NULL) AND (thumb_format IS NOT NULL) AND (thumb_size IS NOT NULL) AND (thumb_width IS NOT NULL) AND (thumb_height IS NOT NULL) AND (thumb_format IN ('WEBP', 'TGS', 'WEBM')) AND (thumb_size > 0) AND (thumb_width = 100) AND (thumb_height = 100) AND (thumb_duration_ns >= 0) AND (thumb_version >= 0) AND (((thumb_format = 'WEBP') AND (thumb_size <= 131072)) OR ((thumb_format IN ('TGS', 'WEBM')) AND (thumb_size <= 32768))) AND (thumb_document_id = 0) AND (kind <> 'emojis')))),
    CONSTRAINT user_created_sticker_sets_thumb_version_check CHECK ((thumb_version >= 0)),
    CONSTRAINT user_created_sticker_sets_title_check CHECK (((length(title) >= 1) AND (length(title) <= 64)))
);

CREATE TABLE user_dialog_filter_entities (
    owner_id INTEGER NOT NULL,
    filter_id INTEGER NOT NULL,
    entity_position INTEGER NOT NULL,
    entity_offset INTEGER NOT NULL,
    length INTEGER NOT NULL,
    document_id INTEGER NOT NULL,
    CONSTRAINT user_dialog_filter_entities_pkey PRIMARY KEY (owner_id, filter_id, entity_position),
    CONSTRAINT user_dialog_filter_entities_owner_id_filter_id_fkey FOREIGN KEY (owner_id, filter_id) REFERENCES user_dialog_filters(owner_id, filter_id) ON DELETE CASCADE,
    CONSTRAINT user_dialog_filter_entities_document_id_check CHECK ((document_id > 0)),
    CONSTRAINT user_dialog_filter_entities_entity_offset_check CHECK ((entity_offset >= 0)),
    CONSTRAINT user_dialog_filter_entities_entity_position_check CHECK (((entity_position >= 0) AND (entity_position <= 11))),
    CONSTRAINT user_dialog_filter_entities_length_check CHECK ((length > 0))
);

CREATE TABLE user_dialog_filter_peers (
    owner_id INTEGER NOT NULL,
    filter_id INTEGER NOT NULL,
    list_type INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    peer_position INTEGER NOT NULL,
    CONSTRAINT user_dialog_filter_peers_owner_id_filter_id_list_type_peer__key UNIQUE (owner_id, filter_id, list_type, peer_type, peer_id),
    CONSTRAINT user_dialog_filter_peers_pkey PRIMARY KEY (owner_id, filter_id, list_type, peer_position),
    CONSTRAINT user_dialog_filter_peers_owner_id_filter_id_fkey FOREIGN KEY (owner_id, filter_id) REFERENCES user_dialog_filters(owner_id, filter_id) ON DELETE CASCADE,
    CONSTRAINT user_dialog_filter_peers_list_type_check CHECK (((list_type >= 1) AND (list_type <= 3))),
    CONSTRAINT user_dialog_filter_peers_peer_position_check CHECK (((peer_position >= 0) AND (peer_position <= 99))),
    CONSTRAINT user_dialog_filter_peers_peer_type_check CHECK (((peer_type >= 1) AND (peer_type <= 3)))
);

CREATE TABLE user_dialog_filter_state (
    owner_id INTEGER NOT NULL,
    order_ids TEXT DEFAULT '[0]' NOT NULL,
    changed_at INTEGER CONSTRAINT user_dialog_filter_state_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    defaults_seeded_at INTEGER CONSTRAINT user_dialog_filter_state_defaults_seeded_at_integer CHECK (defaults_seeded_at IS NULL OR typeof(defaults_seeded_at) = 'integer'),
    CONSTRAINT user_dialog_filter_state_pkey PRIMARY KEY (owner_id),
    CONSTRAINT user_dialog_filter_state_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id)
);

CREATE TABLE user_dialog_filters (
    owner_id INTEGER NOT NULL,
    filter_id INTEGER NOT NULL,
    title TEXT NOT NULL,
    emoticon TEXT DEFAULT '' NOT NULL,
    color INTEGER,
    contacts INTEGER DEFAULT 0 NOT NULL,
    non_contacts INTEGER DEFAULT 0 NOT NULL,
    groups INTEGER DEFAULT 0 NOT NULL,
    broadcasts INTEGER DEFAULT 0 NOT NULL,
    bots INTEGER DEFAULT 0 NOT NULL,
    exclude_muted INTEGER DEFAULT 0 NOT NULL,
    exclude_read INTEGER DEFAULT 0 NOT NULL,
    exclude_archived INTEGER DEFAULT 0 NOT NULL,
    title_noanimate INTEGER DEFAULT 0 NOT NULL,
    CONSTRAINT user_dialog_filters_pkey PRIMARY KEY (owner_id, filter_id),
    CONSTRAINT user_dialog_filters_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id),
    CONSTRAINT user_dialog_filters_color_check CHECK (((color >= 0) AND (color <= 6))),
    CONSTRAINT user_dialog_filters_filter_id_check CHECK (((filter_id >= 2) AND (filter_id <= 255)))
);

CREATE TABLE user_dialog_history_ttls (
    user_low_id INTEGER NOT NULL,
    user_high_id INTEGER NOT NULL,
    ttl_period INTEGER NOT NULL,
    CONSTRAINT user_dialog_history_ttls_pkey PRIMARY KEY (user_low_id, user_high_id),
    CONSTRAINT user_dialog_history_ttls_user_high_id_fkey FOREIGN KEY (user_high_id) REFERENCES users(id),
    CONSTRAINT user_dialog_history_ttls_user_low_id_fkey FOREIGN KEY (user_low_id) REFERENCES users(id),
    CONSTRAINT user_dialog_history_ttls_check CHECK ((user_low_id < user_high_id)),
    CONSTRAINT user_dialog_history_ttls_ttl_period_check CHECK ((ttl_period IN (0, 86400, 604800, 2592000)))
);

CREATE TABLE user_dialog_pins (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    "position" INTEGER,
    changed_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_dialog_pins_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT user_dialog_pins_pkey PRIMARY KEY (owner_id, peer_type, peer_id),
    CONSTRAINT user_dialog_pins_position_unique UNIQUE (owner_id, "position"),
    CONSTRAINT user_dialog_pins_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT user_dialog_pins_peer_position CHECK ((((peer_type = 0) AND (peer_id = 0) AND ("position" IS NULL)) OR (((peer_type >= 1) AND (peer_type <= 3)) AND (peer_id > 0) AND ("position" IS NOT NULL) AND (("position" >= 0) AND ("position" <= 4)))))
);

CREATE TABLE user_dialog_unread_marks (
    owner_id INTEGER NOT NULL,
    peer_type INTEGER NOT NULL,
    peer_id INTEGER NOT NULL,
    unread INTEGER NOT NULL,
    changed_at INTEGER NOT NULL CONSTRAINT user_dialog_unread_marks_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT user_dialog_unread_marks_pkey PRIMARY KEY (owner_id, peer_type, peer_id),
    CONSTRAINT user_dialog_unread_marks_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT user_dialog_unread_marks_peer CHECK ((((peer_type >= 1) AND (peer_type <= 3)) AND (peer_id > 0)))
);

CREATE TABLE user_notify_settings (
    owner_id INTEGER NOT NULL,
    scope INTEGER NOT NULL,
    peer_type INTEGER DEFAULT 0 NOT NULL,
    peer_id INTEGER DEFAULT 0 NOT NULL,
    show_previews INTEGER,
    silent INTEGER,
    mute_until INTEGER,
    sound INTEGER,
    changed_at INTEGER NOT NULL CONSTRAINT user_notify_settings_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT user_notify_settings_pkey PRIMARY KEY (owner_id, scope, peer_type, peer_id),
    CONSTRAINT user_notify_settings_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT user_notify_settings_scope_key CHECK ((((scope = 1) AND ((peer_type >= 1) AND (peer_type <= 3)) AND (peer_id > 0)) OR (((scope >= 2) AND (scope <= 4)) AND (peer_type = 0) AND (peer_id = 0)))),
    CONSTRAINT user_notify_settings_sound CHECK (((sound IS NULL) OR (sound IN (0, 1))))
);

CREATE TABLE user_passwords (
    user_id INTEGER NOT NULL,
    salt1 BLOB NOT NULL,
    salt2 BLOB NOT NULL,
    verifier BLOB NOT NULL,
    hint TEXT DEFAULT '' NOT NULL,
    recovery_email TEXT,
    has_recovery INTEGER DEFAULT 0 NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_passwords_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    updated_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_passwords_updated_at_integer CHECK (updated_at IS NULL OR typeof(updated_at) = 'integer'),
    CONSTRAINT user_passwords_pkey PRIMARY KEY (user_id),
    CONSTRAINT user_passwords_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE user_photos (
    user_id INTEGER NOT NULL,
    file_id INTEGER NOT NULL,
    client_file_id INTEGER NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_photos_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    CONSTRAINT user_photos_file_id_key UNIQUE (file_id),
    CONSTRAINT user_photos_pkey PRIMARY KEY (user_id, file_id),
    CONSTRAINT user_photos_user_id_client_file_id_key UNIQUE (user_id, client_file_id),
    CONSTRAINT user_photos_file_owned_by_owner FOREIGN KEY (file_id, user_id) REFERENCES files(id, uploader_id) ON DELETE RESTRICT,
    CONSTRAINT user_photos_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE user_privacy_rule_users (
    owner_id INTEGER NOT NULL,
    privacy_key TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    entry_type TEXT NOT NULL,
    CONSTRAINT user_privacy_rule_users_pkey PRIMARY KEY (owner_id, privacy_key, user_id, entry_type),
    CONSTRAINT user_privacy_rule_users_owner_id_privacy_key_fkey FOREIGN KEY (owner_id, privacy_key) REFERENCES user_privacy_rules(owner_id, privacy_key) ON DELETE CASCADE,
    CONSTRAINT user_privacy_rule_users_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id),
    CONSTRAINT user_privacy_rule_users_check CHECK ((owner_id <> user_id)),
    CONSTRAINT user_privacy_rule_users_entry_type_check CHECK ((entry_type IN ('allow', 'disallow')))
);

CREATE TABLE user_privacy_rules (
    owner_id INTEGER NOT NULL,
    privacy_key TEXT NOT NULL,
    base_rule TEXT NOT NULL,
    CONSTRAINT user_privacy_rules_pkey PRIMARY KEY (owner_id, privacy_key),
    CONSTRAINT user_privacy_rules_owner_id_fkey FOREIGN KEY (owner_id) REFERENCES users(id),
    CONSTRAINT user_privacy_rules_base_rule_check CHECK ((base_rule IN ('everybody', 'contacts', 'nobody'))),
    CONSTRAINT user_privacy_rules_privacy_key_check CHECK ((privacy_key = 'status_timestamp'))
);

CREATE TABLE user_sticker_set_reports (
    id INTEGER PRIMARY KEY,
    reporter_id INTEGER NOT NULL,
    set_id INTEGER NOT NULL,
    message_peer_type INTEGER NOT NULL,
    message_peer_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    reason TEXT NOT NULL,
    comment TEXT DEFAULT '' NOT NULL,
    status TEXT DEFAULT 'open' NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_sticker_set_reports_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    closed_at INTEGER CONSTRAINT user_sticker_set_reports_closed_at_integer CHECK (closed_at IS NULL OR typeof(closed_at) = 'integer'),
    CONSTRAINT user_sticker_set_reports_reporter_id_fkey FOREIGN KEY (reporter_id) REFERENCES users(id),
    CONSTRAINT user_sticker_set_reports_set_id_fkey FOREIGN KEY (set_id) REFERENCES user_created_sticker_sets(id),
    CONSTRAINT user_sticker_set_reports_closed_at_check CHECK (((status = 'open') = (closed_at IS NULL))),
    CONSTRAINT user_sticker_set_reports_comment_check CHECK ((length(CAST(comment AS BLOB)) <= 512)),
    CONSTRAINT user_sticker_set_reports_id_check CHECK ((id > 0)),
    CONSTRAINT user_sticker_set_reports_message_id_check CHECK ((message_id > 0)),
    CONSTRAINT user_sticker_set_reports_message_peer_id_check CHECK ((message_peer_id > 0)),
    CONSTRAINT user_sticker_set_reports_message_peer_type_check CHECK ((message_peer_type IN (1, 2, 3))),
    CONSTRAINT user_sticker_set_reports_reason_check CHECK ((reason IN ('copyright', 'abuse', 'other'))),
    CONSTRAINT user_sticker_set_reports_status_check CHECK ((status IN ('open', 'dismissed', 'actioned')))
);

CREATE TABLE user_sticker_sets (
    user_id INTEGER NOT NULL,
    set_id INTEGER NOT NULL,
    installed_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT user_sticker_sets_installed_at_integer CHECK (installed_at IS NULL OR typeof(installed_at) = 'integer'),
    sort_position INTEGER,
    CONSTRAINT user_sticker_sets_pkey PRIMARY KEY (user_id, set_id),
    CONSTRAINT user_sticker_sets_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT user_sticker_sets_sort_position_check CHECK ((sort_position > 0))
);

CREATE TABLE username_changes (
    user_id INTEGER NOT NULL,
    changed_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT username_changes_changed_at_integer CHECK (changed_at IS NULL OR typeof(changed_at) = 'integer'),
    CONSTRAINT username_changes_pkey PRIMARY KEY (user_id, changed_at),
    CONSTRAINT username_changes_user_id_fkey FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE TABLE username_lookups (
    caller_id INTEGER NOT NULL,
    handle TEXT NOT NULL,
    looked_up_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT username_lookups_looked_up_at_integer CHECK (looked_up_at IS NULL OR typeof(looked_up_at) = 'integer'),
    CONSTRAINT username_lookups_pkey PRIMARY KEY (caller_id, handle, looked_up_at),
    CONSTRAINT username_lookups_caller_id_fkey FOREIGN KEY (caller_id) REFERENCES users(id)
);

CREATE TABLE usernames (
    handle TEXT NOT NULL,
    owner_type TEXT NOT NULL,
    owner_id INTEGER NOT NULL,
    hold_creator_id INTEGER,
    hold_until INTEGER CONSTRAINT usernames_hold_until_integer CHECK (hold_until IS NULL OR typeof(hold_until) = 'integer'),
    CONSTRAINT usernames_pkey PRIMARY KEY (handle),
    CONSTRAINT usernames_channel_hold_fields_check CHECK ((((owner_type = 'channel_hold') AND (hold_creator_id IS NOT NULL) AND (hold_until IS NOT NULL)) OR ((owner_type <> 'channel_hold') AND (hold_creator_id IS NULL) AND (hold_until IS NULL)))),
    CONSTRAINT usernames_owner_type_check CHECK ((owner_type IN ('user', 'channel', 'channel_hold')))
);

CREATE TABLE users (
    id INTEGER PRIMARY KEY,
    phone TEXT,
    first_name TEXT DEFAULT '' NOT NULL,
    last_name TEXT DEFAULT '' NOT NULL,
    created_at INTEGER DEFAULT (sqlite_now_unix_micros()) NOT NULL CONSTRAINT users_created_at_integer CHECK (created_at IS NULL OR typeof(created_at) = 'integer'),
    is_online INTEGER DEFAULT 0 NOT NULL,
    last_seen_at INTEGER CONSTRAINT users_last_seen_at_integer CHECK (last_seen_at IS NULL OR typeof(last_seen_at) = 'integer'),
    username TEXT,
    name_tsv TEXT,
    login_mode TEXT DEFAULT 'phone' NOT NULL,
    authorization_ttl_days INTEGER DEFAULT 365 NOT NULL,
    about TEXT DEFAULT '' NOT NULL,
    kind TEXT DEFAULT 'human' NOT NULL,
    emoji_status_document_id INTEGER,
    CONSTRAINT users_id_kind_key UNIQUE (id, kind),
    CONSTRAINT users_authorization_ttl_days_check CHECK ((authorization_ttl_days IN (7, 30, 90, 180, 365))),
    CONSTRAINT users_kind_check CHECK ((kind IN ('human', 'bot'))),
    CONSTRAINT users_login_mode_check CHECK ((login_mode IN ('phone', 'username')))
);

INSERT INTO server_administration (singleton_id, election_closed) VALUES (1, 0);

CREATE INDEX admin_sessions_expires_at_idx ON admin_sessions (expires_at);
CREATE INDEX admin_sticker_set_events_created_at_idx ON admin_sticker_set_events (created_at DESC, id DESC);
CREATE INDEX admin_sticker_set_events_set_id_recent_idx ON admin_sticker_set_events (set_id, id DESC);
CREATE INDEX auth_keys_bound_last_seen_id_idx ON auth_keys (last_seen_at, id) WHERE (user_id IS NOT NULL);
CREATE INDEX auth_keys_never_bound_sweep_idx ON auth_keys (last_seen_at, id) WHERE ((user_id IS NULL) AND (ever_bound_at IS NULL));
CREATE INDEX auth_keys_user_id_idx ON auth_keys (user_id);
CREATE UNIQUE INDEX browser_acceptance_binding_evidence_single_account ON browser_acceptance_binding_evidence ((1));
CREATE INDEX channel_events_new_message_idx ON channel_events (channel_id, local_id) WHERE (type = 1);
CREATE INDEX channel_invites_channel_idx ON channel_invites (channel_id);
CREATE INDEX channel_messages_expiring_post_idx ON channel_messages (channel_id, expires_at) WHERE ((deleted = 0) AND (action_type = 0) AND (expires_at IS NOT NULL));
CREATE INDEX channel_messages_file_idx ON channel_messages (file_id) WHERE (file_id IS NOT NULL);
CREATE INDEX channel_messages_history_date_idx ON channel_messages (channel_id, ttl_period, date, local_id) WHERE (deleted = 0);
CREATE INDEX channel_messages_history_service_count_idx ON channel_messages (channel_id, local_id) WHERE ((deleted = 0) AND (action_type <> 0));
CREATE INDEX channel_messages_history_ttl_expiry_idx ON channel_messages (expires_at, channel_id, local_id) WHERE ((deleted = 0) AND (action_type = 0) AND (expires_at IS NOT NULL));
CREATE INDEX channel_messages_history_ttl_local_idx ON channel_messages (channel_id, ttl_period, local_id) WHERE (deleted = 0);
CREATE INDEX channel_messages_history_ttl_service_date_idx ON channel_messages (channel_id, date, local_id) WHERE ((deleted = 0) AND (ttl_period <> 0) AND (expires_at IS NULL));
CREATE INDEX channel_messages_history_ttl_service_local_idx ON channel_messages (channel_id, local_id) WHERE ((deleted = 0) AND (ttl_period <> 0) AND (expires_at IS NULL));
CREATE UNIQUE INDEX channel_messages_random_uniq ON channel_messages (channel_id, random_id) WHERE (random_id <> 0);
CREATE INDEX channel_messages_replies_idx ON channel_messages (channel_id, reply_to_msg_id, local_id) WHERE (deleted = 0);
CREATE INDEX channel_messages_sticker_document_channel_idx ON channel_messages (sticker_document_id, channel_id, local_id) WHERE ((sticker_document_id IS NOT NULL) AND (deleted = 0));
CREATE INDEX channel_participants_user_idx ON channel_participants (user_id);
CREATE INDEX channel_poll_messages_poll_idx ON channel_poll_messages (poll_id);
CREATE INDEX channel_post_markers_user_idx ON channel_post_markers (user_id);
CREATE INDEX channel_username_changes_channel_time ON channel_username_changes (channel_id, changed_at);
CREATE INDEX channels_current_photo_file_id_idx ON channels (current_photo_file_id) WHERE (current_photo_file_id IS NOT NULL);
CREATE INDEX chat_admin_event_recipients_chat_target_idx ON chat_admin_event_recipients (chat_id, target_id);
CREATE INDEX chat_admin_event_recipients_event_owner_idx ON chat_admin_event_recipients (event_id, owner_id);
CREATE INDEX chat_admin_state_markers_chat_target_idx ON chat_admin_state_markers (chat_id, target_id);
CREATE INDEX chat_admin_state_markers_owner_event_idx ON chat_admin_state_markers (owner_id, event_id);
CREATE INDEX chat_participants_user_idx ON chat_participants (user_id);
CREATE INDEX chat_read_receipts_retention_idx ON chat_read_receipts (sent_at, chat_id, fanout_id, reader_id);
CREATE INDEX chat_removal_client_state_difference_state_idx ON chat_removal_client_state (owner_id, auth_key_id, difference_state_date) WHERE ((acknowledged_at IS NULL) AND (difference_state_date IS NOT NULL));
CREATE INDEX chat_removal_client_state_history_date_idx ON chat_removal_client_state_history (owner_id, auth_key_id, difference_state_date);
CREATE INDEX chats_current_photo_file_id_idx ON chats (current_photo_file_id) WHERE (current_photo_file_id IS NOT NULL);
CREATE INDEX cloud_draft_sync_changed_idx ON cloud_draft_sync (owner_id, changed_at, peer_type, peer_id);
CREATE INDEX dialogs_owner_page_idx ON dialogs (owner_id, top_message DESC, peer_type, peer_id);
CREATE INDEX file_upload_grants_owner_created_idx ON file_upload_grants (owner_id, created_at);
CREATE UNIQUE INDEX files_id_uploader_id_key ON files (id, uploader_id);
CREATE INDEX files_uploader_idx ON files (uploader_id);
CREATE INDEX fleet_process_snapshots_expiry_idx ON fleet_process_snapshots (expires_at, generation);
CREATE INDEX fleet_process_snapshots_replica_started_idx ON fleet_process_snapshots (replica_id, process_started_at DESC) WHERE (replica_id IS NOT NULL);
CREATE INDEX language_catalog_changes_key_idx ON language_catalog_changes (lang_pack, lang_code, key, version DESC);
CREATE INDEX language_catalog_tombstones_key_idx ON language_catalog_tombstones (lang_pack, lang_code, key, version DESC);
CREATE INDEX message_delete_receipts_owner_idx ON message_delete_receipts (owner_id);
CREATE INDEX message_delete_receipts_pending_capture_idx ON message_delete_receipts (operation_key, epoch, stream_id, "position") WHERE (state = 'pending');
CREATE INDEX message_events_new_message_idx ON message_events (owner_id, local_id) WHERE (type = 1);
CREATE INDEX message_reactions_msg_idx ON message_reactions (owner_id, local_id);
CREATE INDEX message_reactions_reactor_idx ON message_reactions (reactor_id);
CREATE INDEX message_search_postings_dialog_page_idx ON message_search_postings (owner_id, peer_type, peer_id, lexeme, local_id DESC);
CREATE INDEX messages_fanout_idx ON messages (fanout_id) WHERE (fanout_id <> 0);
CREATE INDEX messages_file_idx ON messages (file_id) WHERE (file_id <> 0);
CREATE INDEX messages_history_ttl_expiry_idx ON messages (expires_at, owner_id, local_id) WHERE ((deleted = 0) AND (expires_at IS NOT NULL));
CREATE INDEX messages_owner_file_idx ON messages (owner_id, file_id) WHERE (file_id <> 0);
CREATE INDEX messages_owner_peer_date_idx ON messages (owner_id, peer_type, peer_id, date DESC, local_id DESC);
CREATE INDEX messages_owner_peer_idx ON messages (owner_id, peer_type, peer_id, local_id);
CREATE INDEX messages_owner_sticker_document_idx ON messages (owner_id, sticker_document_id) WHERE ((sticker_document_id IS NOT NULL) AND (deleted = 0));
CREATE UNIQUE INDEX messages_random_uniq ON messages (owner_id, random_id) WHERE (random_id <> 0);
CREATE INDEX phone_codes_phone_created_at ON phone_codes (phone, created_at DESC);
CREATE INDEX phone_lookups_caller_time ON phone_lookups (caller_id, looked_up_at);
CREATE INDEX poll_message_copies_poll_idx ON poll_message_copies (poll_id);
CREATE UNIQUE INDEX polls_creator_random_id_idx ON polls (creator_id, random_id) WHERE (random_id <> 0);
CREATE INDEX profile_upload_receipt_file_id_idx ON profile_upload_receipt (file_id) WHERE (file_id IS NOT NULL);
CREATE INDEX public_send_code_ip_calls_expires_at_idx ON public_send_code_ip_calls (expires_at);
CREATE INDEX public_send_code_ip_phones_expires_at_idx ON public_send_code_ip_phones (expires_at);
CREATE INDEX public_sign_in_fail_calls_expires_at_idx ON public_sign_in_fail_calls (expires_at);
CREATE INDEX rate_limits_expires_at_idx ON rate_limits (expires_at);
CREATE INDEX registration_invites_consumed_by_user_id_idx ON registration_invites (consumed_by_user_id) WHERE (consumed_by_user_id IS NOT NULL);
CREATE INDEX registration_invites_handle_idx ON registration_invites (handle, id);
CREATE INDEX registration_invites_inviter_issued_at_idx ON registration_invites (inviter_user_id, issued_at DESC, id DESC);
CREATE INDEX registration_invites_inviter_user_id_idx ON registration_invites (inviter_user_id) WHERE (inviter_user_id IS NOT NULL);
CREATE UNIQUE INDEX registration_invites_live_handle_idx ON registration_invites (handle) WHERE (state = 'issued');
CREATE UNIQUE INDEX registration_invites_secret_digest_idx ON registration_invites (secret_digest);
CREATE INDEX saved_gifs_owner_saved_at_idx ON saved_gifs (owner_id, saved_at DESC, file_id DESC);
CREATE INDEX secret_chats_admin_date_idx ON secret_chats (admin_id, date);
CREATE UNIQUE INDEX secret_chats_admin_random_id_idx ON secret_chats (admin_id, random_id) WHERE ((random_id <> 0) AND (state = 'requested'));
CREATE INDEX secret_chats_admin_state_idx ON secret_chats (admin_id, state);
CREATE INDEX secret_chats_participant_date_idx ON secret_chats (participant_id, date);
CREATE INDEX secret_chats_participant_state_idx ON secret_chats (participant_id, state);
CREATE INDEX send_code_ip_calls_expires_at_idx ON send_code_ip_calls (expires_at);
CREATE INDEX send_code_ip_phones_expires_at_idx ON send_code_ip_phones (expires_at);
CREATE INDEX server_limit_leases_expires_at_idx ON server_limit_leases (expires_at);
CREATE INDEX server_limit_leases_subject_surface_expiry_idx ON server_limit_leases (subject_id, surface, expires_at);
CREATE INDEX sign_in_fail_calls_expires_at_idx ON sign_in_fail_calls (expires_at);
CREATE INDEX srp_challenges_expires_at_idx ON srp_challenges (expires_at);
CREATE INDEX upload_parts_blob_key_idx ON upload_parts (blob_key);
CREATE INDEX upload_parts_date_idx ON upload_parts (date);
CREATE INDEX user_contacts_contact_owner_idx ON user_contacts (contact_id, owner_id);
CREATE INDEX user_created_sticker_set_items_active_position_idx ON user_created_sticker_set_items (set_id, "position") WHERE (is_active = 1);
CREATE INDEX user_created_sticker_set_items_content_sha256_idx ON user_created_sticker_set_items (content_sha256) WHERE (content_sha256 IS NOT NULL);
CREATE INDEX user_created_sticker_sets_creator_idx ON user_created_sticker_sets (creator_id, id);
CREATE UNIQUE INDEX user_created_sticker_sets_short_name_key ON user_created_sticker_sets (lower(short_name));
CREATE UNIQUE INDEX user_created_sticker_sets_thumb_file_key ON user_created_sticker_sets (thumb_file_id) WHERE (thumb_file_id IS NOT NULL);
CREATE INDEX user_dialog_filter_peers_peer_idx ON user_dialog_filter_peers (peer_type, peer_id, owner_id);
CREATE INDEX user_dialog_unread_marks_changed_idx ON user_dialog_unread_marks (owner_id, changed_at, peer_type, peer_id);
CREATE INDEX user_notify_settings_changed_idx ON user_notify_settings (owner_id, changed_at, scope, peer_type, peer_id);
CREATE INDEX user_sticker_set_reports_closed_at_idx ON user_sticker_set_reports (closed_at, id) WHERE (status <> 'open');
CREATE UNIQUE INDEX user_sticker_set_reports_open_identity_idx ON user_sticker_set_reports (reporter_id, set_id, message_peer_type, message_peer_id, message_id, reason, comment) WHERE (status = 'open');
CREATE INDEX user_sticker_set_reports_open_set_created_idx ON user_sticker_set_reports (set_id, created_at, id) WHERE (status = 'open');
CREATE INDEX user_sticker_set_reports_reporter_created_idx ON user_sticker_set_reports (reporter_id, created_at);
CREATE INDEX username_changes_user_time ON username_changes (user_id, changed_at);
CREATE INDEX username_lookups_caller_time ON username_lookups (caller_id, looked_up_at);
CREATE INDEX usernames_owner_idx ON usernames (owner_type, owner_id);
CREATE UNIQUE INDEX users_phone_unique ON users (phone) WHERE (phone IS NOT NULL);

-- PostgreSQL-only index exceptions:
-- channel_messages_channel_custom_emoji_document_ids_gin_idx: gin is not available in SQLite; deferred with search/query porting.
-- channel_messages_message_tsv_idx: gin is not available in SQLite; deferred with search/query porting.
-- channel_messages_visible_channels_custom_emoji_gist_idx: gist is not available in SQLite; deferred with search/query porting.
-- channel_poll_messages_channel_custom_emoji_document_ids_gin_idx: gin is not available in SQLite; deferred with search/query porting.
-- channels_public_title_tsv_idx: gin is not available in SQLite; deferred with search/query porting.
-- messages_message_tsv_idx: gin is not available in SQLite; deferred with search/query porting.
-- messages_owner_custom_emoji_document_ids_gin_idx: gin is not available in SQLite; deferred with search/query porting.
-- poll_message_copies_owner_custom_emoji_document_ids_gin_idx: gin is not available in SQLite; deferred with search/query porting.
-- user_created_sticker_sets_live_short_name_literal_trgm_idx: gin is not available in SQLite; deferred with search/query porting.
-- user_created_sticker_sets_live_short_name_trgm_idx: gin is not available in SQLite; deferred with search/query porting.
-- user_created_sticker_sets_live_title_literal_trgm_idx: gin is not available in SQLite; deferred with search/query porting.
-- user_created_sticker_sets_live_title_trgm_idx: gin is not available in SQLite; deferred with search/query porting.
-- users_name_tsv_idx: gin is not available in SQLite; deferred with search/query porting.

-- PostgreSQL column-list SET NULL is emulated with this trigger; SQLite only supports setting every FK column to NULL.
CREATE TRIGGER profile_upload_receipt_file_owned_by_owner_set_null
AFTER DELETE ON files
FOR EACH ROW
BEGIN
    UPDATE profile_upload_receipt SET file_id = NULL WHERE file_id = OLD.id;
END;

-- SQLite helpers preserve PostgreSQL's initially deferred server-election guard.
CREATE TABLE _sqlite_server_admin_closed (
    singleton_id INTEGER PRIMARY KEY CHECK (singleton_id = 1)
);

CREATE TABLE _sqlite_human_user_guard (
    user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    singleton_id INTEGER NOT NULL DEFAULT 1
        REFERENCES _sqlite_server_admin_closed(singleton_id) DEFERRABLE INITIALLY DEFERRED
);

INSERT INTO _sqlite_server_admin_closed(singleton_id)
SELECT singleton_id FROM server_administration WHERE election_closed = 1;

CREATE TRIGGER server_administration_closed_after_insert
AFTER INSERT ON server_administration
WHEN NEW.election_closed = 1
BEGIN
    INSERT OR IGNORE INTO _sqlite_server_admin_closed(singleton_id) VALUES (NEW.singleton_id);
END;

CREATE TRIGGER server_administration_closed_after_update
AFTER UPDATE OF election_closed ON server_administration
WHEN NEW.election_closed = 1
BEGIN
    INSERT OR IGNORE INTO _sqlite_server_admin_closed(singleton_id) VALUES (NEW.singleton_id);
    DELETE FROM _sqlite_human_user_guard;
END;

CREATE TRIGGER server_administration_open_after_update
AFTER UPDATE OF election_closed ON server_administration
WHEN NEW.election_closed = 0
BEGIN
    DELETE FROM _sqlite_server_admin_closed WHERE singleton_id = NEW.singleton_id;
END;

CREATE TRIGGER server_administration_closed_after_delete
AFTER DELETE ON server_administration
BEGIN
    DELETE FROM _sqlite_server_admin_closed WHERE singleton_id = OLD.singleton_id;
END;

CREATE TRIGGER users_require_closed_server_administration
AFTER INSERT ON users
WHEN NEW.kind <> 'bot'
 AND NOT EXISTS (SELECT 1 FROM _sqlite_server_admin_closed WHERE singleton_id = 1)
BEGIN
    INSERT INTO _sqlite_human_user_guard(user_id) VALUES (NEW.id);
END;

CREATE TRIGGER admin_sticker_set_events_no_update_or_delete
BEFORE UPDATE ON admin_sticker_set_events
BEGIN
    SELECT RAISE(ABORT, 'admin sticker-set audit records are append-only');
END;

CREATE TRIGGER admin_sticker_set_events_no_update_or_delete_delete
BEFORE DELETE ON admin_sticker_set_events
BEGIN
    SELECT RAISE(ABORT, 'admin sticker-set audit records are append-only');
END;

CREATE TRIGGER auth_keys_mark_ever_bound
AFTER INSERT ON auth_keys
WHEN NEW.user_id IS NOT NULL AND NEW.ever_bound_at IS NULL
BEGIN
    UPDATE auth_keys SET ever_bound_at = sqlite_now_unix_micros() WHERE id = NEW.id;
END;

CREATE TRIGGER auth_keys_mark_ever_bound_after_user_update
AFTER UPDATE OF user_id ON auth_keys
WHEN NEW.user_id IS NOT NULL AND NEW.ever_bound_at IS NULL
BEGIN
    UPDATE auth_keys SET ever_bound_at = sqlite_now_unix_micros() WHERE id = NEW.id;
END;

CREATE TRIGGER users_kind_immutable
BEFORE UPDATE OF kind ON users
BEGIN
    SELECT RAISE(ABORT, 'user kind is immutable');
END;

CREATE TRIGGER channel_messages_stamp_history_ttl
AFTER INSERT ON channel_messages
WHEN NEW.action_type = 0
BEGIN
    UPDATE channel_messages
       SET ttl_period = COALESCE((SELECT ttl_period FROM channels WHERE id = NEW.channel_id), 0),
           expires_at = CASE
               WHEN COALESCE((SELECT ttl_period FROM channels WHERE id = NEW.channel_id), 0) > 0
               THEN NEW.date + COALESCE((SELECT ttl_period FROM channels WHERE id = NEW.channel_id), 0) * 1000000
               ELSE NULL
           END
     WHERE channel_id = NEW.channel_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER messages_stamp_history_ttl
AFTER INSERT ON messages
WHEN NEW.action_type = 0
BEGIN
    UPDATE messages
       SET ttl_period = CASE NEW.peer_type
               WHEN 1 THEN COALESCE((SELECT ttl_period FROM user_dialog_history_ttls WHERE user_low_id = min(NEW.owner_id, NEW.peer_id) AND user_high_id = max(NEW.owner_id, NEW.peer_id)), 0)
               WHEN 2 THEN COALESCE((SELECT ttl_period FROM chats WHERE id = NEW.peer_id), 0)
               ELSE 0
           END,
           expires_at = CASE NEW.peer_type
               WHEN 1 THEN CASE
                   WHEN COALESCE((SELECT ttl_period FROM user_dialog_history_ttls WHERE user_low_id = min(NEW.owner_id, NEW.peer_id) AND user_high_id = max(NEW.owner_id, NEW.peer_id)), 0) > 0
                   THEN NEW.date + COALESCE((SELECT ttl_period FROM user_dialog_history_ttls WHERE user_low_id = min(NEW.owner_id, NEW.peer_id) AND user_high_id = max(NEW.owner_id, NEW.peer_id)), 0) * 1000000
                   ELSE NULL END
               WHEN 2 THEN CASE
                   WHEN COALESCE((SELECT ttl_period FROM chats WHERE id = NEW.peer_id), 0) > 0
                   THEN NEW.date + COALESCE((SELECT ttl_period FROM chats WHERE id = NEW.peer_id), 0) * 1000000
                   ELSE NULL END
               ELSE NULL
           END
     WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER channel_messages_summary_validate_ids
BEFORE INSERT ON channel_messages
WHEN NEW.local_id <= 0 OR NEW.from_id <= 0
BEGIN
    SELECT RAISE(ABORT, 'channel post identity IDs must be positive');
END;

CREATE TRIGGER channel_messages_summary_validate_ids_after_update
BEFORE UPDATE ON channel_messages
WHEN NEW.local_id <= 0 OR NEW.from_id <= 0
BEGIN
    SELECT RAISE(ABORT, 'channel post identity IDs must be positive');
END;

CREATE TRIGGER channel_messages_summary_validate_ids_before_delete
BEFORE DELETE ON channel_messages
WHEN OLD.local_id <= 0 OR OLD.from_id <= 0
BEGIN
    SELECT RAISE(ABORT, 'channel post identity IDs must be positive');
END;

CREATE TRIGGER channels_participant_count_after_insert
AFTER INSERT ON channels
BEGIN
    INSERT INTO channel_participant_counts(channel_id, participant_count) VALUES (NEW.id, 0);
END;

CREATE TRIGGER channel_participants_count_after_insert
AFTER INSERT ON channel_participants
BEGIN
    INSERT INTO channel_participant_counts(channel_id, participant_count) VALUES (NEW.channel_id, 1)
    ON CONFLICT(channel_id) DO UPDATE SET participant_count = participant_count + 1;
END;

CREATE TRIGGER channel_participants_count_after_delete
AFTER DELETE ON channel_participants
BEGIN
    SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM channel_participant_counts WHERE channel_id = OLD.channel_id)
        THEN RAISE(ABORT, 'missing participant count for channel') END;
    UPDATE channel_participant_counts
       SET participant_count = participant_count - 1
     WHERE channel_id = OLD.channel_id;
END;

CREATE TRIGGER channel_participants_count_after_channel_change
AFTER UPDATE OF channel_id ON channel_participants
WHEN NEW.channel_id <> OLD.channel_id
BEGIN
    SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM channel_participant_counts WHERE channel_id = OLD.channel_id)
        THEN RAISE(ABORT, 'missing participant count for channel') END;
    UPDATE channel_participant_counts SET participant_count = participant_count - 1 WHERE channel_id = OLD.channel_id;
    INSERT INTO channel_participant_counts(channel_id, participant_count) VALUES (NEW.channel_id, 1)
    ON CONFLICT(channel_id) DO UPDATE SET participant_count = participant_count + 1;
END;

CREATE TRIGGER channel_participants_read_state_after_insert
AFTER INSERT ON channel_participants
BEGIN
    SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM channel_state WHERE channel_id = NEW.channel_id)
        THEN RAISE(ABORT, 'channel has no state row for membership marker') END;
    SELECT CASE WHEN (SELECT next_local_id - 1 FROM channel_state WHERE channel_id = NEW.channel_id) < 0
        THEN RAISE(ABORT, 'channel has an invalid committed post top') END;
    INSERT INTO channel_read_state(channel_id, user_id, read_max_id)
    SELECT NEW.channel_id, NEW.user_id, next_local_id - 1
      FROM channel_state WHERE channel_id = NEW.channel_id
    ON CONFLICT(channel_id, user_id) DO NOTHING;
END;

CREATE TRIGGER chat_removal_client_state_archive
AFTER UPDATE ON chat_removal_client_state
WHEN OLD.difference_state_date IS NOT NULL AND NEW.difference_state_date IS NOT OLD.difference_state_date
BEGIN
    INSERT INTO chat_removal_client_state_history(
        owner_id, auth_key_id, chat_id, difference_state_pts,
        difference_state_qts, difference_state_date, resume_date
    ) VALUES (
        OLD.owner_id, OLD.auth_key_id, OLD.chat_id, OLD.difference_state_pts,
        OLD.difference_state_qts, OLD.difference_state_date, OLD.resume_date
    ) ON CONFLICT(owner_id, auth_key_id, chat_id, difference_state_date) DO NOTHING;
END;

CREATE TRIGGER message_delete_receipts_guard_no_change
BEFORE UPDATE ON message_delete_receipts
WHEN (OLD.state = 'local_no_change' AND
      (NEW.state IS NOT OLD.state OR NEW.local_completed_at IS NOT OLD.local_completed_at))
  OR (OLD.state IN ('confirmed', 'local_no_change') AND
      (NEW.retain_until IS NULL OR NEW.retain_until < OLD.retain_until))
BEGIN
    SELECT RAISE(ABORT, 'terminal message-delete receipt fields are immutable');
END;

CREATE TRIGGER messages_poll_copy_cleanup
AFTER UPDATE OF deleted ON messages
WHEN OLD.deleted = 0 AND NEW.deleted = 1
BEGIN
    DELETE FROM polls
     WHERE id IN (
         SELECT poll_id FROM poll_message_copies
          WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id
     )
       AND NOT EXISTS (
           SELECT 1 FROM poll_message_copies AS remaining
            WHERE remaining.poll_id = polls.id
              AND (remaining.owner_id <> NEW.owner_id OR remaining.local_id <> NEW.local_id)
       );
    DELETE FROM poll_message_copies WHERE owner_id = NEW.owner_id AND local_id = NEW.local_id;
END;

CREATE TRIGGER photo_derivatives_guard_insert
BEFORE INSERT ON photo_derivatives
WHEN NOT EXISTS (SELECT 1 FROM files WHERE id = NEW.file_id AND stored = 0)
BEGIN
    SELECT RAISE(ABORT, 'photo derivatives require an unstored parent file');
END;

CREATE TRIGGER photo_derivatives_guard_update
BEFORE UPDATE ON photo_derivatives
BEGIN
    SELECT RAISE(ABORT, 'photo derivatives cannot be updated');
END;

CREATE TRIGGER photo_derivatives_guard_delete
BEFORE DELETE ON photo_derivatives
WHEN EXISTS (SELECT 1 FROM files WHERE id = OLD.file_id AND stored = 1)
BEGIN
    SELECT RAISE(ABORT, 'published photo derivatives cannot be deleted');
END;

CREATE TRIGGER users_initialize_owner_dialog_count
AFTER INSERT ON users
BEGIN
    INSERT OR IGNORE INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    VALUES (NEW.id, 0, 1, 0, 1);
END;

CREATE TRIGGER dialogs_initialize_owner_count_before_insert
BEFORE INSERT ON dialogs
BEGIN
    INSERT OR IGNORE INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    SELECT id, 0, 0, 0, 0 FROM users WHERE id = NEW.owner_id;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = NEW.owner_id;
END;

CREATE TRIGGER dialogs_initialize_owner_count_before_delete
BEFORE DELETE ON dialogs
BEGIN
    INSERT OR IGNORE INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    SELECT id, 0, 0, 0, 0 FROM users WHERE id = OLD.owner_id;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = OLD.owner_id;
END;

CREATE TRIGGER dialogs_initialize_owner_count_before_update
BEFORE UPDATE OF owner_id, unread_count ON dialogs
BEGIN
    INSERT OR IGNORE INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    SELECT id, 0, 0, 0, 0 FROM users WHERE id IN (OLD.owner_id, NEW.owner_id);
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = OLD.owner_id;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = NEW.owner_id;
END;

CREATE TRIGGER dialogs_track_owner_count_after_insert
AFTER INSERT ON dialogs
BEGIN
    UPDATE owner_dialog_counts SET dialog_count = dialog_count + 1, dialog_unread_total = dialog_unread_total + NEW.unread_count WHERE owner_id = NEW.owner_id;
END;

CREATE TRIGGER dialogs_track_owner_count_after_delete
AFTER DELETE ON dialogs
BEGIN
    UPDATE owner_dialog_counts SET dialog_count = dialog_count - 1, dialog_unread_total = dialog_unread_total - OLD.unread_count WHERE owner_id = OLD.owner_id;
END;

CREATE TRIGGER dialogs_track_owner_count_after_update
AFTER UPDATE OF owner_id, unread_count ON dialogs
BEGIN
    UPDATE owner_dialog_counts SET dialog_count = dialog_count - 1, dialog_unread_total = dialog_unread_total - OLD.unread_count WHERE owner_id = OLD.owner_id;
    UPDATE owner_dialog_counts SET dialog_count = dialog_count + 1, dialog_unread_total = dialog_unread_total + NEW.unread_count WHERE owner_id = NEW.owner_id;
END;
