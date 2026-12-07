-- name: GetRepository :one
select r.id, r.project_id, p.slug as project_slug, r.name, r.main_branch, r.archetype, r.component,
       r.short_slug, r.archived, r.config_warning, r.backup_url, r.last_backup_at,
       r.last_backup_outcome, r.last_backup_detail, nr.revision as names_revision
from repository r
left join project p on p.project_id = r.project_id
left join repository_names_revision nr on nr.repository_id = r.id
where r.id = $1;

-- name: ListRepositories :many
-- Every row, by project, then name (a row with no name last), then id.
select r.id, r.project_id, p.slug as project_slug, r.name, r.main_branch, r.archetype, r.component,
       r.short_slug, r.archived, r.config_warning, r.backup_url, r.last_backup_at,
       r.last_backup_outcome, r.last_backup_detail, nr.revision as names_revision
from repository r
left join project p on p.project_id = r.project_id
left join repository_names_revision nr on nr.repository_id = r.id
order by r.project_id, r.name nulls last, r.id;

-- name: ListProjectRepositories :many
select r.id, r.project_id, p.slug as project_slug, r.name, r.main_branch, r.archetype, r.component,
       r.short_slug, r.archived, r.config_warning, r.backup_url, r.last_backup_at,
       r.last_backup_outcome, r.last_backup_detail, nr.revision as names_revision
from repository r
left join project p on p.project_id = r.project_id
left join repository_names_revision nr on nr.repository_id = r.id
where r.project_id = $1
order by r.name nulls last, r.id;

-- name: NamesOfRepositories :many
select repository_id, name from repository_name
where repository_id = any(sqlc.arg(repository_ids)::text[])
order by repository_id, name;

-- name: ProjectIDBySlug :one
select project_id from project where slug = $1;

-- name: ProjectExists :one
select exists (select 1 from project where project_id = $1);

-- name: UpsertRepository :one
-- Writes the whole row; the short slug and created_at stay. created is true
-- when the row is new.
insert into repository (id, project_id, name, main_branch, archetype, component, archived,
                        config_warning, backup_url, last_backup_at, last_backup_outcome,
                        last_backup_detail, created_at, updated_at)
values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now(), now())
on conflict (id) do update set
    project_id = excluded.project_id,
    name = excluded.name,
    main_branch = excluded.main_branch,
    archetype = excluded.archetype,
    component = excluded.component,
    archived = excluded.archived,
    config_warning = excluded.config_warning,
    backup_url = excluded.backup_url,
    last_backup_at = excluded.last_backup_at,
    last_backup_outcome = excluded.last_backup_outcome,
    last_backup_detail = excluded.last_backup_detail,
    updated_at = now()
returning (xmax = 0)::boolean as created;

-- name: DeleteRepository :execrows
delete from repository where id = $1;

-- name: ShortSlugHolder :one
select id from repository where short_slug = $1;

-- name: SetShortSlug :execrows
update repository set short_slug = $2, updated_at = now() where id = $1;

-- name: LockProjectRepositories :exec
-- Holds the writes to a project's repositories (create, adopt, rename) one
-- at a time until the transaction ends, so a name is checked and taken in
-- one step.
select pg_advisory_xact_lock(hashtext('qits-githost.repositories'), hashtext(sqlc.arg(project_id)::text));

-- name: SetRepositoryName :execrows
update repository set name = $2, updated_at = now() where id = $1;

-- name: SetRepositoryMainBranch :execrows
update repository set main_branch = $2, updated_at = now() where id = $1;

-- name: SetRepositoryCatalog :execrows
-- What a reconcile of the wrapper's catalog writes on a row.
update repository set component = $2, archetype = $3, archived = $4, backup_url = $5, config_warning = $6,
    updated_at = now()
where id = $1;

-- name: HeldShortSlugs :many
select short_slug::text from repository where short_slug is not null order by short_slug;
