-- teagram: foreign-keys=off
-- A document preview keeps its thumbnail's size when that is under 320 px.
-- SQLite cannot alter a CHECK constraint in place, so the table is rebuilt.

CREATE TABLE photo_derivatives_rebuilt (
    file_id INTEGER NOT NULL,
    m_width INTEGER,
    m_height INTEGER,
    m_size INTEGER,
    m_bytes BLOB,
    stripped BLOB NOT NULL,
    CONSTRAINT photo_derivatives_pkey PRIMARY KEY (file_id),
    CONSTRAINT photo_derivatives_file_id_fkey FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE CASCADE,
    CONSTRAINT photo_derivatives_m_dimensions_valid CHECK (((m_width IS NULL) OR (((m_width >= 1) AND (m_width <= 320)) AND ((m_height >= 1) AND (m_height <= 320))))),
    CONSTRAINT photo_derivatives_m_fields_present CHECK ((((m_width IS NULL) AND (m_height IS NULL) AND (m_size IS NULL) AND (m_bytes IS NULL)) OR ((m_width IS NOT NULL) AND (m_height IS NOT NULL) AND (m_size IS NOT NULL) AND (m_bytes IS NOT NULL)))),
    CONSTRAINT photo_derivatives_m_size_valid CHECK (((m_size IS NULL) OR (((m_size >= 1) AND (m_size <= 65536)) AND (m_size = length(CAST(m_bytes AS BLOB)))))),
    CONSTRAINT photo_derivatives_stripped_valid CHECK (
CASE
    WHEN ((length(CAST(stripped AS BLOB)) >= 3) AND (length(CAST(stripped AS BLOB)) <= 2048)) THEN ((sqlite_blob_byte(stripped, 0) = 1) AND ((sqlite_blob_byte(stripped, 1) >= 1) AND (sqlite_blob_byte(stripped, 1) <= 40)) AND ((sqlite_blob_byte(stripped, 2) >= 1) AND (sqlite_blob_byte(stripped, 2) <= 40)))
    ELSE 0
END)
);

INSERT INTO photo_derivatives_rebuilt (file_id, m_width, m_height, m_size, m_bytes, stripped)
SELECT file_id, m_width, m_height, m_size, m_bytes, stripped
FROM photo_derivatives;

DROP TABLE photo_derivatives;

ALTER TABLE photo_derivatives_rebuilt RENAME TO photo_derivatives;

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
