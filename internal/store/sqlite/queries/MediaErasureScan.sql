-- name: MediaErasureScan :many
SELECT f.id, f.size, f.stored,
       (f.date < sqlc.arg(older_than)) AS aged,
       EXISTS (
           SELECT 1 FROM messages m
           WHERE m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
       ) AS message_ref,
       EXISTS (
           SELECT 1 FROM channel_messages cm
           WHERE cm.file_id = f.id AND cm.deleted = false
       ) AS channel_ref,
       EXISTS (
           SELECT 1 FROM user_created_sticker_set_items i
           WHERE i.file_id = f.id
       ) OR EXISTS (
           SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
       ) AS sticker_set_ref,
       EXISTS (
           SELECT 1 FROM user_photos up
           WHERE up.file_id = f.id
           LIMIT 1
       ) AS gallery_ref,
       EXISTS (
           SELECT 1 FROM chats c
           WHERE c.current_photo_file_id = f.id
           LIMIT 1
       ) AS chat_ref,
       EXISTS (
           SELECT 1 FROM channels c
           WHERE c.current_photo_file_id = f.id
           LIMIT 1
       ) AS channel_photo_ref
FROM files f
WHERE f.id > sqlc.arg(after_id) AND f.id <= sqlc.arg(through_id)
ORDER BY f.id
LIMIT sqlc.arg(lim);
