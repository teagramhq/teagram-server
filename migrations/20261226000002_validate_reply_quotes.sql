-- VALIDATE CONSTRAINT uses a lock mode compatible with ordinary reads and writes.
ALTER TABLE messages VALIDATE CONSTRAINT messages_quote_text_length;
ALTER TABLE channel_messages VALIDATE CONSTRAINT channel_messages_quote_text_length;
