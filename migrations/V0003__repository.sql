-- qits-3383: the repository row moves from qits-projects to the githost
-- (epic qits-3368). Until the cutover qits-projects is the writer and this
-- table follows it (qits-3384), so it holds every column of the Java row
-- that stays with a repository, the ones only later features use included
-- (backup, archive).
--
-- The id is the storage id: the bare at <data dir>/repositories/<id>.git.
-- The project lives in qits-projects: project_id is no foreign key, and the
-- project's slug is in the project table the name index keeps. The names
-- are the name index's (repository_name, ordered by
-- repository_names_revision); name is the one the answers show.
create table repository (
    id                  varchar(64)   primary key,
    project_id          varchar(64)   not null,
    name                varchar(255),
    main_branch         varchar(255),
    -- The Java enum's names: PROJECT, SERVICE, DAEMON, LIBRARY, FRONTEND,
    -- APP, CLI, IMAGE, SERVICE_TEMPLATE, FORK, AGENT_CONFIG. Null: nobody
    -- stated a kind.
    archetype           varchar(32),
    -- The second segment of the wrapper path (components/<component>/<repo>).
    component           varchar(255),
    -- Unique on the platform; null until set. The release service names its
    -- requests <short slug>-rr-<n>.
    short_slug          varchar(6),
    archived            boolean       not null default false,
    -- The last problem with the repository's committed configuration.
    config_warning      varchar(4000),
    -- Where the repository is backed up to, and how the last backup went.
    -- All null means never attempted.
    backup_url          varchar(1000),
    last_backup_at      timestamptz,
    last_backup_outcome varchar(32),
    last_backup_detail  varchar(1000),
    created_at          timestamptz   not null,
    updated_at          timestamptz   not null,
    constraint uk_repository_short_slug unique (short_slug),
    constraint ck_repository_short_slug check (short_slug ~ '^[a-z]{4,6}$')
);

create index ix_repository_project on repository (project_id);
