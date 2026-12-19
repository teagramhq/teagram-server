ALTER TABLE users
    ADD COLUMN last_activity_at INTEGER NOT NULL DEFAULT 0
    CONSTRAINT users_last_activity_at_integer
    CHECK (typeof(last_activity_at) = 'integer');

WITH migration_clock AS MATERIALIZED (
    SELECT sqlite_now_unix_micros() AS at
)
UPDATE users
SET last_activity_at = (SELECT at FROM migration_clock);

CREATE TRIGGER users_last_activity_at_from_created_at
AFTER INSERT ON users
BEGIN
    UPDATE users
    SET last_activity_at = NEW.created_at
    WHERE id = NEW.id;
END;
