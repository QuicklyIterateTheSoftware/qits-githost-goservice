-- name: ProtectionOverride :one
select protect_default_branch from repository_protection where repository_id = $1;

-- name: ProtectionOverrides :many
select repository_id, protect_default_branch from repository_protection;

-- name: DeleteProtection :exec
delete from repository_protection where repository_id = $1;

-- name: DeleteLoc :exec
delete from repository_loc where repository_id = $1;
