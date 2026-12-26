-- A reply keeps the part of the message it quotes, on the reply's own row. The
-- columns are additive and nullable, so the previous binary keeps working. The
-- length checks are added NOT VALID and validated in the next migration so no
-- scan runs under an exclusive lock.

ALTER TABLE messages
    ADD COLUMN quote_text TEXT,
    ADD COLUMN quote_entities JSONB,
    ADD COLUMN quote_offset INTEGER,
    ADD CONSTRAINT messages_quote_text_length CHECK (char_length(quote_text) <= 1024) NOT VALID;

ALTER TABLE channel_messages
    ADD COLUMN quote_text TEXT,
    ADD COLUMN quote_entities JSONB,
    ADD COLUMN quote_offset INTEGER,
    ADD CONSTRAINT channel_messages_quote_text_length CHECK (char_length(quote_text) <= 1024) NOT VALID;
