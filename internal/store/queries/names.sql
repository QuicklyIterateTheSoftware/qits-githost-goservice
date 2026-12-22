-- name: EnsureNamesRevision :exec
insert into repository_names_revision (repository_id, project_id, revision, updated_at)
values ($1, $2, -1, now())
on conflict (repository_id) do nothing;

-- name: LockNamesRevision :one
select repository_id, project_id, revision from repository_names_revision
where repository_id = $1
for update;

-- name: GetNamesRevision :one
select repository_id, project_id, revision from repository_names_revision
where repository_id = $1;

-- name: SetNamesRevision :exec
update repository_names_revision set project_id = $2, revision = $3, updated_at = now()
where repository_id = $1;

-- name: DeleteNamesOfRepository :exec
delete from repository_name where repository_id = $1;

-- name: DeleteProjectNames :exec
delete from repository_name where project_id = $1 and name = any(sqlc.arg(names)::text[]);

-- name: InsertName :exec
insert into repository_name (project_id, name, repository_id) values ($1, $2, $3);

-- name: NamesOfRepository :many
select name from repository_name where repository_id = $1 order by name;

-- name: ReleaseSlug :exec
delete from project where slug = $1 and project_id <> $2;

-- name: UpsertProject :exec
insert into project (project_id, slug) values ($1, $2)
on conflict (project_id) do update set slug = excluded.slug;

-- name: ProjectSlug :one
select slug from project where project_id = $1;

-- name: ResolveByProjectID :one
select repository_id from repository_name where project_id = $1 and name = $2;

-- name: ResolveBySlug :one
select n.repository_id from repository_name n join project p on p.project_id = n.project_id
where p.slug = $1 and n.name = $2;

-- name: RepositoriesNamed :many
-- The first repositories of any project that answer to a name.
select n.repository_id, coalesce(p.slug, n.project_id)::text as project
from repository_name n left join project p on p.project_id = n.project_id
where n.name = $1
order by project
limit 6;

-- name: DeleteNamesRevision :exec
delete from repository_names_revision where repository_id = $1;
