-- name: SetCodeByHashAndPhone :execrows
UPDATE phone_codes SET code = ?3
WHERE code_hash = ?1 COLLATE BINARY
  AND phone = ?2 COLLATE BINARY
  AND consumed_at IS NULL
  AND expires_at >= sqlite_now_unix_micros()
  AND attempts < 3
  AND code GLOB '[0-9][0-9][0-9][0-9][0-9]'
  AND ?3 NOT GLOB '[0-9][0-9][0-9][0-9][0-9]';
