-- A reply keeps the part of the message it quotes, on the reply's own row.
ALTER TABLE messages ADD COLUMN quote_text TEXT
    CONSTRAINT messages_quote_text_length CHECK (length(quote_text) <= 1024);
ALTER TABLE messages ADD COLUMN quote_entities TEXT;
ALTER TABLE messages ADD COLUMN quote_offset INTEGER;

ALTER TABLE channel_messages ADD COLUMN quote_text TEXT
    CONSTRAINT channel_messages_quote_text_length CHECK (length(quote_text) <= 1024);
ALTER TABLE channel_messages ADD COLUMN quote_entities TEXT;
ALTER TABLE channel_messages ADD COLUMN quote_offset INTEGER;
