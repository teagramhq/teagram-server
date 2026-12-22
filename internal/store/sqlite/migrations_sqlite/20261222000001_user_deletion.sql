ALTER TABLE users
    ADD COLUMN deleted_at INTEGER CONSTRAINT users_deleted_at_integer CHECK (
        deleted_at IS NULL OR typeof(deleted_at) = 'integer'
    );
