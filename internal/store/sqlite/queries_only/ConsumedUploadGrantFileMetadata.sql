SELECT id, media_kind, subtype_rights
FROM files
WHERE id IN (
    SELECT CAST(value AS INTEGER)
    FROM json_each(?)
);
