DROP TRIGGER dialogs_initialize_owner_count_before_insert;
CREATE TRIGGER dialogs_initialize_owner_count_before_insert
BEFORE INSERT ON dialogs
BEGIN
    INSERT INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    SELECT id, 0, 0, 0, 0 FROM users WHERE id = NEW.owner_id
    ON CONFLICT(owner_id) DO NOTHING;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = NEW.owner_id;
END;

DROP TRIGGER dialogs_initialize_owner_count_before_update;
CREATE TRIGGER dialogs_initialize_owner_count_before_update
BEFORE UPDATE OF owner_id, unread_count ON dialogs
BEGIN
    INSERT INTO owner_dialog_counts(owner_id, dialog_count, initialized, dialog_unread_total, dialog_unread_initialized)
    SELECT id, 0, 0, 0, 0 FROM users WHERE id IN (OLD.owner_id, NEW.owner_id)
    ON CONFLICT(owner_id) DO NOTHING;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = OLD.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = OLD.owner_id;
    UPDATE owner_dialog_counts
       SET dialog_count = CASE WHEN initialized THEN dialog_count ELSE (SELECT count(*) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           initialized = 1,
           dialog_unread_total = CASE WHEN dialog_unread_initialized THEN dialog_unread_total ELSE (SELECT COALESCE(sum(unread_count), 0) FROM dialogs WHERE owner_id = NEW.owner_id) END,
           dialog_unread_initialized = 1
     WHERE owner_id = NEW.owner_id;
END;
