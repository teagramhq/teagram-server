-- name: GetSendCodeIPPhoneUsage :one
SELECT count(*) AS used, COALESCE(max(phone = ?2), false) AS counted
FROM send_code_ip_phones
WHERE ip_key = ?1;
