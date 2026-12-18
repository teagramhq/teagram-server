-- name: ChannelPostSummarySchemaInstalled :one
SELECT
    EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'channel_read_state')
    AND EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'channel_post_summary_state')
    AND EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'channel_post_summaries')
    AND (
        SELECT count(*)
        FROM sqlite_schema
        WHERE type = 'trigger'
          AND name IN (
              'channels_post_summary_ready_after_insert',
              'channel_messages_post_summary_insert',
              'channel_messages_post_summary_update',
              'channel_messages_post_summary_delete',
              'channel_post_summary_rebuild_after_ready',
              'channel_post_summary_rebuild_expiring_after_ready'
          )
    ) = 6;
