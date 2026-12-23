-- name: UserCreatedStickerSetsBySearchCandidates :many
WITH requested AS MATERIALIZED (
    -- One grouping pass pairs the arrays by position. Joining two json_each
    -- scans is quadratic because their keys are not indexed.
    SELECT position,
           max(CASE WHEN field = 1 THEN value END) AS id,
           max(CASE WHEN field = 2 THEN value END) AS access_hash
    FROM (
        SELECT key AS position, 1 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(set_ids))
        UNION ALL
        SELECT key AS position, 2 AS field, CAST(value AS INTEGER) AS value
        FROM json_each(sqlc.arg(access_hashes))
    )
    GROUP BY position
)
SELECT s.id, s.access_hash, s.creator_id, s.title, s.short_name, s.software,
       s.kind, s.text_color, s.item_count, s.set_hash, s.is_live, s.created_at,
       s.thumb_file_id, s.thumb_format, s.thumb_size, s.thumb_width,
       s.thumb_height, s.thumb_duration_ns, s.thumb_version, s.thumb_document_id,
       i.position, i.file_id, f.access_hash AS item_access_hash, f.size, f.date,
       i.emoji, i.keywords, i.format, i.width, i.height, i.duration_ns,
       COALESCE(i.mask_coords, '') AS mask_coords
FROM requested AS c
CROSS JOIN user_created_sticker_sets AS s
  ON s.id = c.id AND s.access_hash = c.access_hash AND s.is_live = true
CROSS JOIN user_created_sticker_set_items AS i ON i.set_id = s.id AND i.is_active = true
CROSS JOIN files AS f ON f.id = i.file_id AND f.stored = true
ORDER BY s.id, i.position;
