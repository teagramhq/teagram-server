-- name: LockServerAdministration :many
-- Lock every row while validating the singleton before an account commit.
SELECT singleton_id, election_closed, administrator_user_id
FROM server_administration
ORDER BY singleton_id
FOR UPDATE;

-- name: ElectServerAdministrator :one
-- The conditional update is the durable concurrency arbiter for the first
-- user. It must never be replaced by an application-side count or mutex.
UPDATE server_administration
SET election_closed = TRUE,
    administrator_user_id = sqlc.arg(user_id)
WHERE singleton_id = 1
  AND election_closed = FALSE
  AND administrator_user_id IS NULL
RETURNING singleton_id, election_closed, administrator_user_id;

-- name: CloseServerAdministratorElection :one
-- A locally provisioned ordinary account must close an open election without
-- assigning administrator authority to itself.
UPDATE server_administration
SET election_closed = TRUE
WHERE singleton_id = 1
  AND election_closed = FALSE
  AND administrator_user_id IS NULL
RETURNING singleton_id, election_closed, administrator_user_id;

-- name: IsServerAdministrator :one
SELECT CASE WHEN
    count(*) = 1
    AND sum(CASE WHEN singleton_id = 1 THEN 1 ELSE 0 END) = 1
    AND sum(CASE WHEN election_closed THEN 1 ELSE 0 END) = 1
    AND sum(CASE WHEN administrator_user_id = sqlc.arg(user_id) THEN 1 ELSE 0 END) = 1
    THEN TRUE ELSE FALSE END
FROM server_administration;
