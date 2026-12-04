-- The Go githost's own metadata. Nothing of a repository is here: its refs and
-- objects are only on disk, under <data dir>/repositories/<id>.git. This
-- database is new and owes nothing to the Java githost's (owner ruling,
-- epic qits-3133).

-- The name index: which repository a project-scoped name resolves to.
-- qits-projects owns the names and states a repository's whole name set
-- through PUT /git/<repoId>/names, ordered by its revision. A name moves, it
-- is never shared: (project_id, name) is the key.
create table repository_name (
    project_id    varchar(64)  not null,
    name          varchar(255) not null,
    repository_id varchar(64)  not null,
    primary key (project_id, name)
);

create index ix_repository_name_repository on repository_name (repository_id);

-- One row per repository that was ever stated, an empty set included. The
-- revision orders the statements; a write locks this row.
create table repository_names_revision (
    repository_id varchar(64) primary key,
    project_id    varchar(64) not null,
    revision      bigint      not null,
    updated_at    timestamptz not null
);

-- The slug a project is also addressed by (/git/qits/<name>). A slug is held
-- by one project at a time.
create table project (
    project_id varchar(64)  primary key,
    slug       varchar(255) not null,
    constraint uk_project_slug unique (slug)
);

-- A repository's own answer to the default branch's seatbelt, overriding the
-- platform switch. Rows are written by hand, as in the Java githost.
create table repository_protection (
    repository_id          varchar(64) primary key,
    protect_default_branch boolean     not null,
    updated_at             timestamptz not null
);

-- The lines of code counted at a commit of a repository's default branch.
-- payload is the JSON GET /githost/api/repositories/{id}/loc answers.
create table repository_loc (
    repository_id varchar(64) not null,
    commit_sha    varchar(64) not null,
    payload       text        not null,
    computed_at   timestamptz not null,
    primary key (repository_id, commit_sha)
);
