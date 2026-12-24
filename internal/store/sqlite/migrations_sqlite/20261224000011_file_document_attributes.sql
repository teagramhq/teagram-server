-- What the sender declared about a sent document, as on Postgres. NULL means
-- nothing was declared, including every earlier file.
ALTER TABLE files
    ADD COLUMN document_attributes TEXT;
