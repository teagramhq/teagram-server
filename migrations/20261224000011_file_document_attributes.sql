-- What the sender declared about a sent document: image size, video and audio
-- attributes. NULL means nothing was declared, including every earlier file.
-- A nullable column with no default rewrites no rows, needs no backfill, and
-- the previous binary keeps inserting and reading files.
ALTER TABLE files
    ADD COLUMN document_attributes JSONB NULL;
