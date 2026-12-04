-- name: FindLoc :one
select payload from repository_loc where repository_id = $1 and commit_sha = $2;

-- name: FindLocs :many
-- Every row of the given repositories at any of the given commits; the
-- caller keeps only the pairs it asked for.
select repository_id, commit_sha, payload from repository_loc
where repository_id = any(sqlc.arg(repository_ids)::text[])
  and commit_sha = any(sqlc.arg(commit_shas)::text[]);

-- name: NewestLocs :many
-- The newest stored count of each given repository.
select distinct on (repository_id) repository_id, commit_sha, payload from repository_loc
where repository_id = any(sqlc.arg(repository_ids)::text[])
order by repository_id, computed_at desc, commit_sha;

-- name: InsertLoc :execrows
insert into repository_loc (repository_id, commit_sha, payload, computed_at)
values ($1, $2, $3, now())
on conflict (repository_id, commit_sha) do nothing;

-- name: PruneLoc :exec
-- Keeps the newest kept rows of a repository and deletes the rest.
delete from repository_loc
where repository_loc.repository_id = sqlc.arg(repository_id)
  and repository_loc.commit_sha not in (
    select k.commit_sha from repository_loc k
    where k.repository_id = sqlc.arg(repository_id)
    order by k.computed_at desc, k.commit_sha
    limit sqlc.arg(kept)::int
  );
