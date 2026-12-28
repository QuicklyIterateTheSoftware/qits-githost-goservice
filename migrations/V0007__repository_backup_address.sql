-- qits-5776: who decided where a project's wrapper is backed up, when and why.
-- One row per repository whose address the decision itself changed: the wrapper
-- alone when it gets one (the others follow from its .gitmodules), and every
-- repository that had one when the project's copies end. No foreign key: a
-- decision outlives the repository row it was made for.
create table repository_backup_address (
    id                  varchar(64)   primary key,
    project_id          varchar(64)   not null,
    repository_id       varchar(64)   not null,
    -- Null: the repository is not copied any more.
    backup_url          varchar(1000),
    previous_backup_url varchar(1000),
    decided_by          varchar(255)  not null,
    decided_at          timestamptz   not null,
    reason              varchar(4000) not null
);

create index ix_repository_backup_address_project on repository_backup_address (project_id, decided_at desc);
