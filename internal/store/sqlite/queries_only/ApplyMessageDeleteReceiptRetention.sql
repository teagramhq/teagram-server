UPDATE message_delete_receipts
SET retain_until = ?5
WHERE owner_id = ?1
  AND auth_key_id = ?2
  AND session_id = ?3
  AND msg_id = ?4
  AND state IN ('confirmed', 'local_no_change')
  AND ?5 > retain_until;
