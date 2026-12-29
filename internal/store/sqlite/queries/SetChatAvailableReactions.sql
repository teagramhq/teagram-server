-- name: SetChatAvailableReactions :exec
INSERT INTO chat_available_reactions (chat_id, mode, reactions, allow_custom, custom_emoji_ids)
VALUES (sqlc.arg(chat_id), sqlc.arg(mode), sqlc.arg(reactions),
        sqlc.arg(allow_custom), sqlc.arg(custom_emoji_ids))
ON CONFLICT (chat_id)
DO UPDATE SET mode = EXCLUDED.mode, reactions = EXCLUDED.reactions,
              allow_custom = EXCLUDED.allow_custom, custom_emoji_ids = EXCLUDED.custom_emoji_ids;
