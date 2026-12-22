-- VALIDATE CONSTRAINT uses a lock mode compatible with ordinary reads and writes.
ALTER TABLE usernames VALIDATE CONSTRAINT usernames_owner_type_check;
ALTER TABLE usernames VALIDATE CONSTRAINT usernames_channel_hold_fields_check;
