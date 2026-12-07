-- qits-3386: the resets of a repository's backup twin move from qits-projects
-- (its V75 repository_backup_reset) to the githost. One row per reset that
-- pushed: who decided, why, and what moved. No foreign key: a reset outlives
-- the repository row it was made for.
create table repository_backup_reset (
    id              varchar(64)   primary key,
    repository_id   varchar(64)   not null,
    -- FAST_FORWARD or UNRELATED_RESET.
    kind            varchar(32)   not null,
    twin_sha_before varchar(64),
    pushed_sha      varchar(64)   not null,
    decided_by      varchar(255)  not null,
    decided_at      timestamptz   not null,
    reason          varchar(4000) not null
);

create index ix_repository_backup_reset_repository on repository_backup_reset (repository_id, decided_at desc);
