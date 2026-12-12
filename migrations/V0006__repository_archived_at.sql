-- epic qits-3743: record when a repository was archived in the catalog.
alter table repository add column if not exists archived_at timestamptz;
