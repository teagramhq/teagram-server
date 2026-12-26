-- name: InsertFile :one
INSERT INTO files (uploader_id, access_hash, size, mime_type, file_name, subtype_rights, document_attributes)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: MarkFileStored :execrows
UPDATE files SET stored = true WHERE id = $1 AND stored = false;

-- MarkPhotoFileStored makes the bytes and their validated photo metadata
-- visible together. The database check repeats the dimension boundary so no
-- other writer can publish an incomplete photo row.
-- name: MarkPhotoFileStored :execrows
UPDATE files
SET stored = true,
    media_kind = 'photo',
    width = $2,
    height = $3,
    content_sha256 = $4,
    subtype_rights = ARRAY['send_photos']::TEXT[]
WHERE id = $1 AND stored = false;

-- SetFileContentSHA256 records the digest of a file stored without one. A
-- recorded digest is never replaced.
-- name: SetFileContentSHA256 :exec
UPDATE files SET content_sha256 = $2 WHERE id = $1 AND content_sha256 IS NULL;

-- UserStoredBytes sums original and derivative bytes for retained file rows.
-- Media erasure removes those rows and cascades derivatives, releasing quota.
-- Derivatives are committed with stored=true publication.
-- name: UserStoredBytes :one
SELECT coalesce(sum(f.size + coalesce(octet_length(d.m_bytes), 0) + coalesce(octet_length(d.stripped), 0)), 0)::bigint
FROM files f
LEFT JOIN photo_derivatives d ON d.file_id = f.id
WHERE f.uploader_id = $1;

-- InsertPhotoDerivative runs before the parent file's stored transition, in the
-- same transaction. The caller validates bounded shape and the schema checks
-- it again before publication.
-- name: InsertPhotoDerivative :exec
INSERT INTO photo_derivatives (file_id, m_width, m_height, m_size, m_bytes, stripped)
VALUES ($1, $2, $3, $4, $5, $6);

-- FileForDownload is the one-query download authorization gate. Matching (id,
-- access_hash) is wire compatibility and defence in depth. A live user sticker
-- set is a public entitlement; once a file has any set-item reference, ordinary
-- file-message entitlement cannot bypass its live-state check. A caller's own
-- visible message retains removed-item bytes after an owner edit; the latest
-- admin takedown event suppresses that historical entitlement.
-- messages is per-owner — one row per entitled account, and one per member on a
-- chat fan-out — so the set of accounts allowed to read a file is already
-- enumerated on disk and needs no separate membership model. Channels are the
-- exception, and the channel EXISTS is why: a channel post writes ONE
-- channel_messages row and no per-member row at all, so entitlement there has
-- to be computed from membership rather than read off an enumeration.
-- banned_until is part of that computation — a banned member keeps their
-- channel_participants row, and without the predicate that retained row would
-- be an entitlement instead of a record, making a ban cosmetic for exactly the
-- content worth exfiltrating.
--
-- Consequences that follow from putting it here rather than in the handler:
-- deleteMessages soft-deletes both sides, so deleting a media message actually
-- revokes retrieval instead of being cosmetic; and an (id, access_hash) pair
-- pasted to an account that never received the file is inert.
--
-- Every rejection returns pgx.ErrNoRows, which the caller maps to ONE error.
-- files.id is dense BIGSERIAL, so distinguishing "no such file" from "wrong
-- hash" from "not yours" would turn this into an enumeration oracle over every
-- file on the server.
-- The messages file index is partial on file_id <> 0. files.id's positive
-- check makes that predicate redundant for a matching file, but Postgres
-- cannot prove it from file_id = f.id while f is an outer row. Keep the
-- explicit predicate in each message entitlement check below.
-- name: FileForDownload :one
WITH visible_poll_channels AS MATERIALIZED (
    SELECT cp.channel_id, cp.available_min_id
    FROM channel_participants cp
    JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
    JOIN channels c ON c.id = cp.channel_id AND c.deleted_at IS NULL
    WHERE cp.user_id = $3
      AND (cp.banned_until IS NULL OR cp.banned_until <= now())
)
SELECT f.* FROM files f
WHERE f.id = $1 AND f.access_hash = $2 AND f.stored = true
  AND (
      EXISTS (
          SELECT 1 FROM user_created_sticker_set_items i
          JOIN live_user_created_sticker_sets s ON s.id = i.set_id
          WHERE i.file_id = f.id AND i.is_active = true
      )
      OR EXISTS (
          SELECT 1 FROM user_created_sticker_sets s
          WHERE s.thumb_file_id = f.id AND s.is_live = true
      )
      OR (
          NOT EXISTS (
              SELECT 1
              FROM user_created_sticker_set_items i
              JOIN user_created_sticker_sets s ON s.id = i.set_id
              WHERE i.file_id = f.id AND s.is_live = false
                AND (
                    SELECT e.action
                    FROM admin_sticker_set_events e
                    WHERE e.set_id = s.id
                    ORDER BY e.id DESC
                    LIMIT 1
                ) = 'takedown'
          )
          AND (
          EXISTS (
                  SELECT 1 FROM messages m
                  WHERE m.owner_id = $3 AND m.sticker_document_id = f.id
                    AND m.deleted = false
                    AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_participants cp
                    ON cp.channel_id = cm.channel_id AND cp.user_id = $3
                  JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                  WHERE cm.sticker_document_id = f.id
                    AND cm.deleted = false
                    AND cm.local_id > cp.available_min_id
                    AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
                    AND (cp.banned_until IS NULL OR cp.banned_until <= now())
              )
              OR EXISTS (
                  SELECT 1
                  FROM poll_message_copies copy
                  JOIN messages m ON m.owner_id = copy.owner_id AND m.local_id = copy.local_id
                  WHERE copy.owner_id = $3
                    AND cardinality(copy.custom_emoji_document_ids) > 0
                    AND copy.custom_emoji_document_ids && ARRAY[($1::bigint)::text]
                    AND m.deleted = false
                    AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
                    AND EXISTS (
                        SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
                    )
              )
              OR EXISTS (
                  SELECT 1
                  FROM visible_poll_channels cp
                  JOIN channel_poll_messages copy
                    ON copy.channel_id = cp.channel_id
                   AND cardinality(copy.custom_emoji_document_ids) > 0
                   AND copy.custom_emoji_document_ids && ARRAY[($1::bigint)::text]
                  JOIN channel_messages cm
                    ON cm.channel_id = copy.channel_id AND cm.local_id = copy.local_id
                  WHERE cm.local_id > cp.available_min_id
                    AND cm.deleted = false
                    AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
                    AND EXISTS (
                        SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
                    )
              )
              -- Custom emoji references live in message entities or poll
              -- descriptions, not in sticker_document_id. Only caller-visible
              -- history keeps those bytes reachable after set edits.
              OR EXISTS (
                  SELECT 1 FROM messages m
                  WHERE m.owner_id = $3 AND m.deleted = false
                    AND m.entities IS NOT NULL
                    AND EXISTS (
                        SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
                    )
                    AND cardinality(message_custom_emoji_document_ids(m.entities)) > 0
                    AND message_custom_emoji_document_ids(m.entities) && ARRAY[f.id::text]
                    AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_participants cp
                    ON cp.channel_id = cm.channel_id AND cp.user_id = $3
                  JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                  WHERE cm.deleted = false
                    AND cm.entities IS NOT NULL
                    AND EXISTS (
                        SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
                    )
                    AND cardinality(message_custom_emoji_document_ids(cm.entities)) > 0
                    AND message_custom_emoji_document_ids(cm.entities) && ARRAY[f.id::text]
                    AND cm.local_id > cp.available_min_id
                    AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
                    AND (cp.banned_until IS NULL OR cp.banned_until <= now())
          )
          )
      )
      OR (
          NOT EXISTS (
              SELECT 1 FROM user_created_sticker_set_items i WHERE i.file_id = f.id
          )
          AND NOT EXISTS (
              SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
          )
          AND (
              EXISTS (
                  SELECT 1 FROM messages m
                  WHERE m.owner_id = $3 AND m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
                    AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_participants cp
                    ON cp.channel_id = cm.channel_id AND cp.user_id = $3
                  JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
                  WHERE cm.file_id = f.id
                    AND cm.deleted = false
                    AND cm.local_id > cp.available_min_id
                    AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
                    AND (cp.banned_until IS NULL OR cp.banned_until <= now())
              )
              OR EXISTS (
                  SELECT 1 FROM channel_messages cm
                  JOIN channel_public_readers reader
                    ON reader.channel_id = cm.channel_id AND reader.user_id = $3
                  WHERE cm.file_id = f.id
                    AND cm.action_type = 0
                    AND cm.deleted = false
                    AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
              )
          )
      )
  );

-- LockFilesForReference is the M17 interlock. messages.file_id has no foreign
-- key and the pool runs at READ COMMITTED, so a reference insert is invisible
-- to a concurrent reader and no re-read of the reference set can see one in
-- flight. The files row is therefore the lock object: every path that writes a
-- non-zero messages.file_id takes this inside the transaction that inserts the
-- referencing row(s), and an eraser takes the same row FOR UPDATE before
-- deleting it, so the two orders are the only two possible and each is correct.
-- A batch takes all its rows in one statement, in ascending id order.
--
-- Shared, not exclusive: concurrent references to one file are ordinary traffic
-- and must not serialize behind each other. A missing row is the fail-closed
-- branch — the caller aborts rather than writing a reference to a file that is
-- not there to lock.
-- name: LockFilesForReference :many
SELECT id FROM files WHERE id = ANY(sqlc.arg(ids)::bigint[]) ORDER BY id FOR SHARE;

-- LockPhotoFileForAttach serializes fresh-only photo references across chats
-- and channels. The owning peer row is already held; this must be the terminal
-- lock class. Eligibility is checked in the following statement so a waiter
-- observes references committed by the lock holder.
-- name: LockPhotoFileForAttach :one
SELECT id
FROM files
WHERE id = sqlc.arg(file_id)::bigint
  AND uploader_id = sqlc.arg(uploader_id)::bigint
FOR NO KEY UPDATE;

-- FreshPhotoFileForAttach checks ownership, publication, validated photo
-- dimensions and every prior reference after the caller owns the file row.
-- name: FreshPhotoFileForAttach :one
SELECT f.id
FROM files f
WHERE f.id = sqlc.arg(file_id)::bigint
  AND f.uploader_id = sqlc.arg(uploader_id)::bigint
  AND f.stored = true
  AND f.media_kind = 'photo'
  AND f.width BETWEEN 1 AND 10000
  AND f.height BETWEEN 1 AND 10000
  AND NOT EXISTS (
      SELECT 1 FROM messages m WHERE m.file_id = f.id AND m.file_id <> 0
  )
  AND NOT EXISTS (
      SELECT 1 FROM channel_messages cm WHERE cm.file_id = f.id AND cm.file_id IS NOT NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_photos up WHERE up.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM profile_upload_receipt receipt WHERE receipt.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM file_upload_grants grant_row WHERE grant_row.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM chats c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM channels c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  );

-- LockFileForUploadGrantCleanup takes the candidate's row exclusively after a
-- cap refusal. Unlike the eraser's SKIP LOCKED form, cleanup waits for any
-- in-flight reference writer before deleting its unreturned file.
-- name: LockFileForUploadGrantCleanup :one
SELECT id FROM files WHERE id = $1 FOR UPDATE;

-- FileMediaRightsForPost reads the persisted media kind and subtype rights of
-- one file a channel post is about to reference. The post transaction decides
-- megagroup default restrictions from these stored columns rather than from
-- what the current request restates: a photo's rights are fixed at assembly,
-- and a retry of a committed post must be judged on the row that exists, after
-- a restart, exactly as the send that created it was.
--
-- stored is deliberately not in the predicate. The caller takes
-- LockFilesForReference right after this read, and a row that disappears in
-- between is reported by that lock as a missing file rather than by a missing
-- rights row, so the two races answer identically.
-- name: FileMediaRightsForPost :one
SELECT id, media_kind, subtype_rights FROM files WHERE id = $1;

-- name: FilesByIDs :many
SELECT * FROM files WHERE id = ANY(sqlc.arg(ids)::bigint[]) AND stored = true;

-- PhotoDerivativesByFileIDs is the message-hydration projection. m_bytes is
-- deliberately omitted: rendering needs only the dimensions, size and stripped
-- preview, while thumbnail bodies are read through the authorized download
-- path below.
-- name: PhotoDerivativesByFileIDs :many
SELECT file_id, m_width, m_height, m_size, stripped
FROM photo_derivatives
WHERE file_id = ANY(sqlc.arg(ids)::bigint[]);

-- DocumentPreviewChunk reads one slice of a document's preview. It carries no
-- entitlement predicate on purpose: the caller runs FileForDownload for the
-- same request first, so a preview is readable exactly when its document is,
-- including the sticker-set rules.
-- name: DocumentPreviewChunk :one
SELECT substring(m_bytes FROM sqlc.arg(byte_offset)::integer + 1 FOR sqlc.arg(lim)::integer)::bytea AS bytes
FROM photo_derivatives
WHERE file_id = sqlc.arg(file_id)::bigint
  AND m_size IS NOT NULL;

-- CurrentChatPhotoForDownload is the live basic-group photo entitlement for
-- InputPhotoFileLocation, which carries the file id and access hash but no peer.
-- Membership and current selection are checked in this one statement so the
-- decision is admitted at one committed database snapshot.
-- name: CurrentChatPhotoForDownload :one
SELECT f.*
FROM chats c
JOIN chat_participants cp ON cp.chat_id = c.id AND cp.user_id = sqlc.arg(viewer_id)::bigint
JOIN files f ON f.id = c.current_photo_file_id AND f.uploader_id = c.current_photo_uploader_id
WHERE c.current_photo_file_id = sqlc.arg(file_id)::bigint
  AND f.access_hash = sqlc.arg(access_hash)::bigint
  AND f.stored = true
  AND f.media_kind = 'photo';

-- CurrentChatPeerPhotoForDownload serves the identity carried by
-- InputPeerPhotoFileLocation. It requires the exact current photo and a live
-- membership row for the peer named in the request.
-- name: CurrentChatPeerPhotoForDownload :one
SELECT f.*
FROM chats c
JOIN chat_participants cp ON cp.chat_id = c.id AND cp.user_id = sqlc.arg(viewer_id)::bigint
JOIN files f ON f.id = c.current_photo_file_id AND f.uploader_id = c.current_photo_uploader_id
WHERE c.id = sqlc.arg(chat_id)::bigint
  AND c.current_photo_file_id = sqlc.arg(file_id)::bigint
  AND f.stored = true
  AND f.media_kind = 'photo';

-- CurrentChannelPhotoForDownload admits the exact current avatar to an
-- unbanned member, including a new member whose history floor predates the
-- photo service message.
-- name: CurrentChannelPhotoForDownload :one
SELECT f.*
FROM channels c
JOIN channel_participants cp ON cp.channel_id = c.id AND cp.user_id = sqlc.arg(viewer_id)::bigint
JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
JOIN files f ON f.id = c.current_photo_file_id AND f.uploader_id = c.current_photo_uploader_id
WHERE c.deleted_at IS NULL
  AND (cp.banned_until IS NULL OR cp.banned_until <= now())
  AND c.current_photo_file_id = sqlc.arg(file_id)::bigint
  AND f.access_hash = sqlc.arg(access_hash)::bigint
  AND f.stored = true
  AND f.media_kind = 'photo';

-- name: CurrentChannelPeerPhotoForDownload :one
SELECT f.*
FROM channels c
JOIN channel_participants cp ON cp.channel_id = c.id AND cp.user_id = sqlc.arg(viewer_id)::bigint
JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
JOIN files f ON f.id = c.current_photo_file_id AND f.uploader_id = c.current_photo_uploader_id
WHERE c.id = sqlc.arg(channel_id)::bigint
  AND c.deleted_at IS NULL
  AND (cp.banned_until IS NULL OR cp.banned_until <= now())
  AND c.current_photo_file_id = sqlc.arg(file_id)::bigint
  AND f.stored = true
  AND f.media_kind = 'photo';

-- PhotoDerivativeForDownload resolves the advertised m size after the normal
-- file identity and message authorization gate. It returns no thumbnail body.
-- name: PhotoDerivativeForDownload :one
SELECT d.m_width, d.m_height, d.m_size, d.stripped
FROM files f
JOIN photo_derivatives d ON d.file_id = f.id
WHERE f.id = sqlc.arg(id)
  AND f.access_hash = sqlc.arg(access_hash)
  AND f.stored = true
  AND f.media_kind = 'photo'
  AND d.m_size IS NOT NULL
  AND (
      EXISTS (
          SELECT 1 FROM messages m
          WHERE m.owner_id = sqlc.arg(owner_id) AND m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
            AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      )
      OR EXISTS (
          SELECT 1 FROM channel_messages cm
          JOIN channel_participants cp
            ON cp.channel_id = cm.channel_id AND cp.user_id = sqlc.arg(owner_id)
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
          WHERE cm.file_id = f.id
            AND cm.deleted = false
            AND cm.local_id > cp.available_min_id
            AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
            AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
      OR EXISTS (
          SELECT 1 FROM channel_messages cm
          JOIN channel_public_readers reader
            ON reader.channel_id = cm.channel_id AND reader.user_id = sqlc.arg(owner_id)::bigint
          WHERE cm.file_id = f.id
            AND cm.action_type = 0
            AND cm.deleted = false
            AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
      )
      OR EXISTS (
          SELECT 1 FROM chats c
          JOIN chat_participants cp ON cp.chat_id = c.id AND cp.user_id = sqlc.arg(owner_id)::bigint
          WHERE c.current_photo_file_id = f.id
            AND c.current_photo_uploader_id = f.uploader_id
      )
      OR EXISTS (
          SELECT 1 FROM channels c
          JOIN channel_participants cp ON cp.channel_id = c.id
            AND cp.user_id = sqlc.arg(owner_id)::bigint
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
          WHERE c.current_photo_file_id = f.id
            AND c.current_photo_uploader_id = f.uploader_id
            AND c.deleted_at IS NULL
            AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
  );

-- PhotoDerivativeChunkForDownload is the authorization boundary for m payload
-- bytes. Keep the live message/current channel membership predicate in this
-- statement so revocation is checked at the same snapshot as the byte slice.
-- name: PhotoDerivativeChunkForDownload :one
SELECT substring(d.m_bytes FROM sqlc.arg(byte_offset)::integer + 1 FOR sqlc.arg(lim)::integer)::bytea AS bytes
FROM files f
JOIN photo_derivatives d ON d.file_id = f.id
WHERE f.id = sqlc.arg(id)
  AND f.access_hash = sqlc.arg(access_hash)
  AND f.stored = true
  AND f.media_kind = 'photo'
  AND d.m_size IS NOT NULL
  AND sqlc.arg(byte_offset)::integer <= d.m_size
  AND (
      EXISTS (
          SELECT 1 FROM messages m
          WHERE m.owner_id = sqlc.arg(owner_id) AND m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
            AND (m.expires_at IS NULL OR m.expires_at > statement_timestamp())
      )
      OR EXISTS (
          SELECT 1 FROM channel_messages cm
          JOIN channel_participants cp
            ON cp.channel_id = cm.channel_id AND cp.user_id = sqlc.arg(owner_id)
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
          WHERE cm.file_id = f.id
            AND cm.deleted = false
            AND cm.local_id > cp.available_min_id
            AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
            AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
      OR EXISTS (
          SELECT 1 FROM channel_messages cm
          JOIN channel_public_readers reader
            ON reader.channel_id = cm.channel_id AND reader.user_id = sqlc.arg(owner_id)::bigint
          WHERE cm.file_id = f.id
            AND cm.action_type = 0
            AND cm.deleted = false
            AND (cm.expires_at IS NULL OR cm.expires_at > statement_timestamp())
      )
      OR EXISTS (
          SELECT 1 FROM chats c
          JOIN chat_participants cp ON cp.chat_id = c.id AND cp.user_id = sqlc.arg(owner_id)::bigint
          WHERE c.current_photo_file_id = f.id
            AND c.current_photo_uploader_id = f.uploader_id
      )
      OR EXISTS (
          SELECT 1 FROM channels c
          JOIN channel_participants cp ON cp.channel_id = c.id
            AND cp.user_id = sqlc.arg(owner_id)::bigint
          JOIN users AS viewer ON viewer.id = cp.user_id AND viewer.deleted_at IS NULL
          WHERE c.current_photo_file_id = f.id
            AND c.current_photo_uploader_id = f.uploader_id
            AND c.deleted_at IS NULL
            AND (cp.banned_until IS NULL OR cp.banned_until <= now())
      )
  );

-- name: MaxFileID :one
SELECT coalesce(max(id), 0)::bigint FROM files;

-- AllocatedFileIDCeiling is the highest id the files sequence has ever
-- handed out, read from the sequence itself rather than from the rows.
--
-- The two differ once a row is deleted: max(id) falls below the erased ids
-- while the sequence does not, and the sequence is the bound a pass over the
-- blob store's disk needs. A committed row delete whose unlink was lost
-- leaves its blob at the top of the id space, and a bound that has shrunk
-- below it puts that blob above the snapshot, where nothing names it until a
-- later upload allocates past it. The sequence is an upper bound on every id
-- allocated before the read and never falls below an id whose row was once
-- committed, which is what the classification's snapshot argument requires.
--
-- pg_sequence_last_value is NULL on a sequence that never advanced, and the
-- coalesce makes the empty table the same zero the row-based query returns.
-- name: AllocatedFileIDCeiling :one
SELECT coalesce(pg_sequence_last_value('files_id_seq'), 0)::bigint;

-- DeleteExpiredFileUploadGrants removes inert capabilities after their
-- configured lifetime. Expiry never keeps a file alive and the eraser may
-- independently remove the file row first, cascading this row.
-- name: DeleteExpiredFileUploadGrants :exec
DELETE FROM file_upload_grants
WHERE owner_id = $1 AND created_at < $2;

-- FileUploadGrantCount counts grants that are still inside the configured TTL.
-- The caller serializes this count and the insert with the owner's advisory
-- lock, so concurrent uploadMedia calls cannot exceed the account cap.
-- name: FileUploadGrantCount :one
SELECT count(*)::bigint FROM file_upload_grants
WHERE owner_id = $1 AND created_at >= $2;

-- InsertFileUploadGrant records one caller-owned capability. The file row and
-- grant commit with stored=true in the same transaction.
-- name: InsertFileUploadGrant :exec
INSERT INTO file_upload_grants (file_id, owner_id) VALUES ($1, $2);

-- ExistingFileIDs answers "which of these ids does the database still account
-- for", for a pass classifying what is on the blob store's disk.
--
-- stored is deliberately not in the predicate, unlike FilesByIDs. A row with
-- stored = false is an assembly that crashed or one running right now, and its
-- bytes are on their way to that exact key: treating it as unaccounted for
-- would name a live upload's blob, which is the one mistake this classification
-- exists to avoid. Whether an unstored row is itself reclaimable is the files
-- table's question and MediaErasureScan already answers it.
--
-- No lock and no join. It is one indexed probe per id over the primary key, so
-- a background walk of the tree never puts a send or a download behind it.
-- name: ExistingFileIDs :many
SELECT id FROM files WHERE id = ANY(sqlc.arg(ids)::bigint[]);

-- FileExistsForBlob is the final database check before an assembled blob with
-- no row may be reclaimed. It deliberately sees stored and not-stored rows:
-- the latter are live upload assemblies and are a different class only in the
-- row-driven pass. A plain existence probe does not wait on a row lock, so an
-- eraser never parks upload, send or download traffic behind this check.
-- name: FileExistsForBlob :one
SELECT EXISTS (SELECT 1 FROM files WHERE id = $1);

-- MediaErasureScan classifies one bounded window of files rows: for each row it
-- reports whether anything live references it, and whether it is past the age
-- cutoff. It names nothing for deletion; it deletes nothing.
--
-- It takes no lock of any kind, and that is a requirement rather than an
-- omission. files is the terminal lock class — a reference insert takes that
-- row FOR SHARE and waits for nothing afterwards — so a scan holding one would
-- put a send, a forward or a download behind a background pass. Naming a
-- candidate does not require holding it; deciding what an eraser holds, and in
-- what order, is stage 3's design.
--
-- The window is the whole table paged by id rather than a pre-filtered
-- candidate set, because the caller has to report why each file it did NOT name
-- was held back. Filtering those out here would make that count unobservable.
--
-- The reference predicate covers non-deleted messages, non-deleted
-- channel_messages, live profile gallery entries, and current basic-group
-- photos. channel_messages is in
-- it even though no handler can currently post channel media — omitting it
-- passes every test that can be written today and starts destroying live
-- channel media the day channel posts carry a file id. user_photos' unique
-- file_id index is the reverse-reference path; profile_photo_state points only
-- at a gallery entry and therefore adds no separate file reference. The chat
-- pointer has its own indexed reverse lookup and is also backed by a RESTRICT
-- foreign key.
-- Keep that probe as a parameterized lateral lookup with LIMIT 1. A correlated
-- EXISTS was planned as one full user_photos scan at 200k entries, while this
-- shape gives the bounded files walk one user_photos_file_id_key probe per row.
--
-- access_hash is deliberately not selected. It is the unguessable half of a
-- download credential, and a candidate report is exactly the kind of record
-- that ends up in log aggregation.
--
-- m.file_id <> 0 in the messages arm is redundant against m.file_id = f.id and
-- must not be removed. The files_id_positive CHECK constraint holds files.id
-- above 0, so no files row can carry the sentinel and the conjunct selects no
-- row differently. The constraint is what makes that true — BIGSERIAL only
-- supplies a default and an explicit insert can still name a 0 — so the two
-- travel together and neither is removable on its own. The conjunct is here
-- because it is the only qual that makes messages_file_idx usable: that index
-- is partial on file_id <> 0, and Postgres uses a partial index only where it
-- can prove the index predicate from the query's own quals — a proof that needs
-- a Const on both sides. f.id is a runtime value from the outer scan, so
-- file_id = f.id proves nothing and the index is discarded in silence:
-- measured, the SubPlan degrades to a per-row Seq Scan of messages, 3.41M
-- buffers for one 1000-row batch against 5.4k. The channel_messages arm needs
-- no counterpart because its index is partial on file_id IS NOT NULL, which a
-- strict equality does prove.
-- name: MediaErasureScan :many
SELECT f.id, f.size, f.stored,
       (f.date < sqlc.arg(older_than)::timestamptz) AS aged,
       EXISTS (
           SELECT 1 FROM messages m
           WHERE m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
       ) AS message_ref,
       EXISTS (
           SELECT 1 FROM channel_messages cm
           WHERE cm.file_id = f.id AND cm.deleted = false
       ) AS channel_ref,
       COALESCE(
           EXISTS (
               SELECT 1 FROM user_created_sticker_set_items i
               WHERE i.file_id = f.id
           ) OR EXISTS (
               SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
           ), false
       )::bool AS sticker_set_ref,
       coalesce(gallery.found, false) AS gallery_ref,
       coalesce(chat_photo.found, false) AS chat_ref,
       coalesce(channel_photo.found, false) AS channel_photo_ref
FROM files f
LEFT JOIN LATERAL (
    SELECT true AS found
    FROM user_photos up
    WHERE up.file_id = f.id
    LIMIT 1
) gallery ON true
LEFT JOIN LATERAL (
    SELECT true AS found
    FROM chats c
    WHERE c.current_photo_file_id = f.id
      AND c.current_photo_file_id IS NOT NULL
    LIMIT 1
) chat_photo ON true
LEFT JOIN LATERAL (
    SELECT true AS found
    FROM channels c
    WHERE c.current_photo_file_id = f.id
      AND c.current_photo_file_id IS NOT NULL
    LIMIT 1
) channel_photo ON true
WHERE f.id > sqlc.arg(after_id) AND f.id <= sqlc.arg(through_id)
ORDER BY f.id
LIMIT sqlc.arg(lim)::int;

-- LockFileForErase takes one files row exclusively, or reports nothing when
-- another transaction holds it. It is the eraser's half of the M17 interlock:
-- LockFilesForReference above takes the same row FOR SHARE on every path that
-- writes a reference, so the two modes conflict and the orders are the only
-- two possible.
--
-- It carries no predicate, and that omission is the safety argument rather than
-- an oversight. Under READ COMMITTED a statement evaluates its qual and takes
-- its row locks against one snapshot, so a `WHERE <no live reference> FOR
-- UPDATE` would decide erasability against a snapshot taken BEFORE the lock was
-- held — and a forward that committed in between is invisible to it while its
-- own share lock is already released, so nothing blocks and nothing refuses.
-- Locking in a statement of its own puts the reference predicate in a later
-- statement, whose fresh snapshot sees every reference committed before the
-- lock was taken; every reference not yet committed blocks on the lock and
-- then fails closed on the missing row. Those two cases are exhaustive.
--
-- SKIP LOCKED, not NOWAIT and not a wait: a files row is a terminal lock class
-- that a forward reaches while already holding the destination chat's row lock
-- and up to 200 per-owner advisory locks, so an eraser that queued behind a
-- contended row would hold nothing but would leave itself parked, and an
-- eraser that waited would be the one parking the chat. A row someone else
-- holds is somebody's live reference being written; it is not a candidate this
-- second, and the next sweep will read it again.
--
-- Assembly has one additional interlock because the row is not visible until
-- allocation commits: it holds a session advisory claim before that commit,
-- then takes this row FOR SHARE before Put and holds it through
-- MarkFileStored's commit. The eraser tests that claim with a nonblocking
-- transaction advisory try-lock after this row lock. If it got the row first,
-- the failed try-lock makes it commit a no-op and retain the row; it never
-- waits on the connection carrying the blob Put.
-- name: LockFileForErase :one
SELECT id, size FROM files WHERE id = $1 FOR UPDATE SKIP LOCKED;

-- ClearDeletedChannelFileRefs releases the file reference held by channel posts
-- that are already soft-deleted, and only those.
--
-- It exists because the foreign key at channel_messages.file_id is RESTRICT and
-- counts soft-deleted rows: while any channel_messages row names a file, live
-- or deleted, DELETE FROM files is refused. Measured, not assumed — a file
-- posted once to a channel and then deleted is unerasable forever without this
-- statement, and the refusal is raised by the constraint rather than by any
-- code here.
--
-- The `deleted = true` condition is what keeps the constraint a backstop rather
-- than removing it. Cascade would delete live channel posts and set-null would
-- turn a live media post into a text post; this clears only rows that are
-- already tombstones, so a post created in the race window is still named by a
-- row this statement did not touch, and the DELETE that follows aborts the
-- whole transaction on the constraint even if every predicate above it missed.
--
-- Taken after the files row and never before: files first, then
-- channel_messages, the same direction a channel media send must take once one
-- exists (lock the file row, then insert the post). The reverse order is a
-- deadlock between the eraser and channel media the day channel media ships.
-- name: ClearDeletedChannelFileRefs :execrows
UPDATE channel_messages SET file_id = NULL WHERE file_id = $1 AND deleted = true;

-- DeleteUnreferencedFile removes one files row, and only if every condition
-- that made it a candidate still holds. It is the decision; the scan that named
-- the file only proposed it.
--
-- Every condition is re-evaluated by this statement rather than trusted from
-- the earlier scan, for the reason finding 2 of the M17 threat model gives:
-- between naming a candidate and acting on it, a file can gain a reference, and
-- a SELECT that decided otherwise is a statement about a moment that has
-- passed. Under READ COMMITTED this statement takes a fresh snapshot, and the
-- caller already holds the row exclusively, so what it cannot see cannot yet
-- exist: a reference writer is either committed and visible here, or blocked on
-- the row lock and about to fail closed on the row being gone.
--
-- The age cutoff is repeated here for the same reason and not because the scan
-- forgot it. It is defence in depth either way — every media file on the server
-- is stored with zero live references for the length of one send, so the age
-- gate narrows that window but does not close it, and what actually keeps a
-- live file safe is the row lock this runs under.
--
-- stored = true keeps this statement off not-stored rows entirely: an
-- unassembled file is a crashed upload or one running right now, it has no
-- bytes at this key to unlink, and reclaiming it is a different mechanism.
-- name: DeleteUnreferencedFile :execrows
DELETE FROM files f
WHERE f.id = sqlc.arg(id)
  AND f.stored = true
  AND f.date < sqlc.arg(older_than)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM messages m
      WHERE m.file_id = f.id AND m.deleted = false
  )
  AND NOT EXISTS (
      SELECT 1 FROM channel_messages cm
      WHERE cm.file_id = f.id AND cm.deleted = false
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_created_sticker_set_items i
      WHERE i.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_photos up WHERE up.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM chats c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM channels c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  );

-- DeleteUnassembledFile is the crashed-assembly half of the row-driven
-- reclaim. The caller takes the files row FOR UPDATE SKIP LOCKED first and
-- tests the assembly claim without waiting, so a live assembly holding the
-- claim and the same row FOR SHARE from before Put through MarkFileStored's
-- commit is retained whether it arrived before or after the eraser's row lock.
-- This statement repeats every reclaim condition under that exclusive hold: a
-- completed assembly or a new live message, channel, or gallery reference
-- retains the row. Age is an
-- additional gate, not the safety control. The caller unlinks the exact key
-- only after this row deletion commits.
-- name: DeleteUnassembledFile :execrows
DELETE FROM files f
WHERE f.id = sqlc.arg(id)
  AND f.stored = false
  AND f.date < sqlc.arg(older_than)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM messages m
      WHERE m.file_id = f.id AND m.file_id <> 0 AND m.deleted = false
  )
  AND NOT EXISTS (
      SELECT 1 FROM channel_messages cm
      WHERE cm.file_id = f.id AND cm.deleted = false
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_created_sticker_set_items i
      WHERE i.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_created_sticker_sets s WHERE s.thumb_file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_photos up WHERE up.file_id = f.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM chats c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM channels c
      WHERE c.current_photo_file_id = f.id
        AND c.current_photo_file_id IS NOT NULL
  );
