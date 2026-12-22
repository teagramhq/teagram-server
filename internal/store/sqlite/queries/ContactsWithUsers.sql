-- name: ContactsWithUsers :many
WITH owned_contacts AS MATERIALIZED (
    SELECT contact_id
    FROM user_contacts
    WHERE owner_id = sqlc.arg(owner_id)
),
mutual_contacts AS MATERIALIZED (
    SELECT reverse.owner_id AS contact_id
    FROM user_contacts AS reverse
    JOIN owned_contacts AS owned ON owned.contact_id = reverse.owner_id
    WHERE reverse.contact_id = sqlc.arg(owner_id)
),
visible_photos AS MATERIALIZED (
    SELECT s.user_id, s.current_file_id
    FROM owned_contacts AS owned
    JOIN profile_photo_state AS s ON s.user_id = owned.contact_id
    JOIN user_photos AS up ON up.user_id = s.user_id AND up.file_id = s.current_file_id
    JOIN files AS f ON f.id = up.file_id AND f.uploader_id = up.user_id
    WHERE s.current_file_id IS NOT NULL
      AND f.stored = true
      AND f.media_kind = 'photo'
      AND NOT EXISTS (
          SELECT 1 FROM blocked_users AS bu
          WHERE bu.blocker_id = up.user_id
            AND bu.blocked_id = sqlc.arg(owner_id)
      )
)
SELECT uc.contact_id,
       mutual_contacts.contact_id IS NOT NULL AS mutual,
       (SELECT COUNT(*) FROM owned_contacts) AS total,
       u.first_name,
       u.last_name,
       u.is_online,
       u.last_seen_at,
       u.deleted_at,
       un.handle AS username,
       u.kind,
       COALESCE(u.emoji_status_document_id, 0) AS emoji_status_document_id,
       visible_photos.current_file_id AS photo_file_id
FROM owned_contacts AS uc
JOIN users AS u ON u.id = uc.contact_id
LEFT JOIN mutual_contacts ON mutual_contacts.contact_id = uc.contact_id
LEFT JOIN usernames AS un ON un.owner_type = 'user' AND un.owner_id = u.id
LEFT JOIN visible_photos ON visible_photos.user_id = u.id;
