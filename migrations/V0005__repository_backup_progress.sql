-- qits-3653: what a repository's last backup misses. When a backup last
-- succeeded and the main sha it pushed stay through later failures; a
-- failure counts the commits of main after that sha. All null means no
-- backup ever succeeded.
alter table repository
    add column last_backup_succeeded_at timestamptz,
    add column last_backup_sha          varchar(64),
    add column last_backup_unsynced     integer;

-- A row that last backed up fine succeeded then and misses nothing. The sha
-- is unknown, so a later failure cannot count.
update repository
set last_backup_succeeded_at = last_backup_at, last_backup_unsynced = 0
where last_backup_outcome = 'SUCCEEDED';
