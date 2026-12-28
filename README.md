# qits-githost-goservice

The platform's git host, rewritten in Go (epic qits-3133). It keeps every repository as a plain bare
repository on a volume and serves it with `git http-backend`: clone, fetch and push over smart HTTP,
protocol v2 included. Its own database holds only metadata (the repository rows, the name index,
protection overrides, line counts); nothing of a repository's content is in Postgres.

It serves `githost.qits.<domain>`, the Java githost's (`qits-githost-service`) name, since the cutover
(qits-3156). The public repository url is `/git/<project>/<name>`.

## Routes

| Route | What it does |
|---|---|
| `GET /git/<project>/<name>/info/refs?service=…`, `POST …/git-upload-pack`, `POST …/git-receive-pack` | Smart HTTP, name-addressed (the public scheme). `<project>` is a project id or slug; a `.git` suffix on the name is allowed. |
| `GET /git/<project>/<name>/blob/<rev>/<path>` | The bytes at that path; `Git-Commit-Sha` names the resolved commit. 413 above 8 MiB. |
| `GET /git/<project>/<name>/tree/<rev>[/<path>][?recursive=true]` | `{"entries":[{"name","type"[,"sha","mode"][,"path"]}]}`. A gitlink is `type: commit` with `sha` and `mode: "160000"`. |
| `GET /git` | `{"repositories":[ids]}`, and `"unreadable":[ids]` when some of them cannot be read (below). |
| `PUT /git/<id>` | Create, idempotent. Body `{"defaultBranch":"main"}`. 201 or 200. |
| `GET`, `HEAD`, `DELETE /git/<id>` | Describe, exists, delete (204/404). |
| `PUT`, `GET /git/<id>/names` | qits-projects states a repository's whole name set, ordered by `revision`. |
| `/git/<id>/info/refs`, `…/git-upload-pack`, `…/git-receive-pack`, `…/blob/…`, `…/tree/…` | The same on the id-addressed storage scheme. |
| `/githost/api/…` | The REST API: repositories, browse, lines of code and the git primitives (merges, tags, commits, branches, contains). |
| `/githost/api/repositories/<id>/branches`, `…/commits`, `…/commits/<commit>/…`, `…/commit-subjects`, `…/introductions` | The history reads (below). |
| `/githost/api/repository-records[/<id>]`, `/githost/api/projects/<project>/repositories[/<name>]` | The repository rows (below). |
| `POST /githost/api/projects/<project>/repositories[/adopt\|/reconcile]`, `POST …/<project>/agent-config-repository\|wrapper-repository`, `DELETE …/<project>/repositories`, `PATCH`, `DELETE /githost/api/repositories/<id>[/branches?branch=]`, `PUT …/<id>/main-branch` | The githost's own writes of repositories and the wrapper catalog (below). |
| `POST …/<id>/backup-sync`, `POST /githost/api/projects/<project>/repositories/backup-sync`, `POST …/<id>/backup-reset`, `GET …/<id>/backup-resets`, `GET …/<id>/sync-status`, `GET …/<id>/remote-login` | The backups to the twins on the outside forge (below). |
| `POST /githost/api/repositories/<id>/archive`, `…/unarchive` | Archive and unarchive through a release request (below). |
| `POST /githost/api/projects/<project>/repositories/restore` | Restore a deleted repository from its backup twin into the archive (below). |
| `POST /githost/api/gc/tags` | The collection of release tags nothing keeps (below). |
| `POST /githost/api/gc/baseline-pins` | The test baselines the kept releases and the branches name (below). |
| `GET /githost/q/health/ready`, `…/live`, `…/started` | Health. Ready checks both databases and the volume; started answers once both databases are migrated and the crash recovery has run. |
| `/bootstrap-git/<id>/…` | The cold boot's ingress; off unless `QITS_BOOTSTRAP_INGRESS_GIT_ENABLED=true`. |

The behaviour of each route is the Java githost's; its README is the long form.

**Missing or unreadable** (qits-4667). 404 `no-such-repository` means that this host knows it has no
such repository: no row, or no `<id>.git` in a storage root that is there. Consumers act on it. A
directory that cannot be read (an I/O or permission error, no storage root, a directory that is no
git repository) is 500 with an empty body on every route that opens it; the log names the repository
and the cause (`gitrepo.Store.Open`, `ErrUnreadable`).

**A listing never leaves out what it cannot read** (qits-4760), since a missing entry reads as a
deletion. Everything named `<id>.git` in the storage root is listed, and one damaged repository does
not fail the list:

| Listing | An unreadable repository |
|---|---|
| `GET /git` | its id in `repositories`, and in `unreadable` |
| `GET /githost/api/repositories` | its entry, with `"unreadable":true` |
| `GET /githost/api/loc` | its entry, with status `UNREADABLE` and the newest stored count, if any |

The mark is left out when there is nothing to mark. A storage root that cannot be listed is a 500. The
listings log each unreadable repository with its cause at ERROR, once an hour at most
(`app.Deps.LogUnreadable`); the repack sweep logs each one it skips, every time. In the code
`gitrepo.Store.List` returns the unreadable ones apart, so a caller has to decide about them.

## Start without the repositories

The service does not start when its database has repository rows and none of them opens on disk
(`checkStorage` in `main.go`, qits-4759): without its volume, or with an empty one, it would answer
404 `no-such-repository` for every repository. It logs the storage path and the number of rows, on
stderr too, and exits 1 before it listens. One repository that opens is enough; the others that are
missing stay a 404. A directory that cannot be read counts as not opened. No rows, a new platform,
starts.

In a start-first update (`.config/qits/deployments.yml`) the new task never gets healthy, so swarm
rolls the update back and the running task keeps serving. The deployer replaces the service instead
of updating it when the live one lacks a network, volume or alias the deployment needs; then no old
task is left.

**Restoring into empty storage.** With the database back and the repositories gone, put the
repositories into the volume before the service runs. No switch turns the check off: a service
without them would tell qits-projects that no project has a configuration.

1. Stop the service (scale it to 0), so that it does not start on the first repository of many.
2. Read what to restore from this service's database: `select id, backup_url from repository`.
3. For each row, clone the backup twin to `<QITS_GITHOST_DATA_DIR>/repositories/<id>.git`, as uid
   1001, the service's user. The service's image has git:

       docker run --rm -it --user 1001 -v qits-githost-goservice-data:/data --entrypoint git \
         <image> clone --bare <backup_url> /data/repositories/<id>.git

4. Start the service. A repository not restored answers 404.

A twin holds the main branch and the tags only; other branches are lost. The forge credential was on
the volume too: sign in again (`qits repositories remote-login`). When no repository can be restored,
or the last one's deletion stopped before its row was gone, make one row's repository empty
(`git init --bare --initial-branch=main` in place of the clone) and start; then restore or delete the
rest over the API.

## Repository rows

Everything qits-projects kept about a repository moved here (epic qits-3368). The row
(`repository`) holds the project, the name it is shown by, the main branch, the archetype, the
component, the archived flag, the configuration warning, the backup state and the **short slug**.
Its names are the name index's. Since the cutover (qits-3388) the githost is the only writer of
the rows (qits-3385, below).

| API | Roles | What it does |
|---|---|---|
| `GET /githost/api/repository-records` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:system`, `qits:agent` | Every row, by project, then name, each with `declared`: whether its project's wrapper declares it (below), as qits-projects' `listRepositories` says. Each project's catalog is read once. |
| `GET /githost/api/repository-records/<id>` | the same | One row; 404 `no-such-repository`. Here, in the `DELETE` and in the short slug, `<id>` is also the repository's name, with `?project=<slug or id>` for a name that several projects have (409 `ambiguous-repository` otherwise). |
| `GET /githost/api/projects/<project>/repositories` | the same | A project's rows, by name. `<project>` is an id or a slug. Then, as qits-projects' list answers them, `entries` (each row with `declared`) and `wrapper` (the catalog, below; null without a wrapper). The wrapper and each of its entries that leads to a repository say which one with `repositoryName`, its row's name; an entry's `name` is the one `.gitmodules` has. |
| `GET /githost/api/projects/<project>/repositories/<name>` | `qits:system`, `qits:agent` | The row a name addresses; a `.git` suffix is dropped. 404 `no-such-repository` when none does, also in a project this host does not know. |
| `PUT /githost/api/repository-records/<id>` | `qits:system` | Writes the whole row: 201 new, 200 replaced. The short slug stays. `names` with `namesRevision` states the whole name set, as `PUT /git/<id>/names` does. It takes the id alone: the row may be a new one. |
| `DELETE /githost/api/repository-records/<id>` | `qits:system` | Deletes the row (204). The bare and the names stay. |
| `PUT /githost/api/repository-records/<id>/short-slug` | `qits:admin`, `qits:admin-agent`, `qits:system` | `{"shortSlug":"qrels"}`: 4 to 6 lowercase letters (400), unique on the platform (409). |

Each row answers qits-projects' `RepositoryDto` (`id`, `name`, `backupUrl`, `mainBranch`,
`archetype`, `component`, `lastBackup`, `cloneUrl`), then `projectSlug`, `shortSlug`,
`archived`, `configWarning`, `names` and `namesRevision`. The clone URL is
`<QITS_GITHOST_PUBLIC_URL>/git/<project slug>/<name>`.

**The short slug** is what the release service names its requests and branches with
(`qrels-rr-1`). `internal/shortslug` proposes one: the project's first letter, 2 to 4 letters of
the component, the role's first letter. The component letters come from every name segment before
the role; a name with no component takes them from the project's slug (`nodes-goservice` in project
`nodes` is `nnods`). When the plain slug is taken, a modifier's or a language prefix's first letter replaces
the third (or fourth) letter: `qits-githost-service` is `qgits`, `qits-githost-goservice` `qgigs`.
`shortslug_test.go` holds the slug of every repository the wrapper declares. A new row gets its
slug when it is written; a slug once set stays, and the admin API keeps the last word.

## The wrapper catalog and the githost's own writes

A project's catalog is its wrapper repository (the row with archetype `PROJECT`): the
`.gitmodules` at the wrapper's main branch, read from the bare (`internal/wrapper`). Each entry
has a name, a path, a url and a branch; the component is `<component>` of
`components/<component>/<name>`. A row is declared when an entry's name, or its path's last
segment, is one of the row's names. Forks, service templates and agent configurations are never
part of the catalog, and are always "declared".

These APIs make the githost the writer of repositories (qits-3385). Each refusal names its code in `error` (`fail` in `internal/api/catalog`).
Bodies are capped at 64 KiB.

| API | Roles | What it does |
|---|---|---|
| `POST /githost/api/projects/<project>/repositories` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:agent` | `{"name", "component"?, "archetype"?}`: a blank repository. Makes the bare, seeds it with the repository template (`internal/wrapper/template/repository`, qits-projects' own, subject `chore(platform): initialize the repository template skeleton`), writes the row with a proposed short slug, and mounts it in the wrapper: one commit on the wrapper's main adds the gitlink and the entry (`chore(platform): add components/<component>/<name> to the project`). Answers `{repository, wrapperPath}`. A `url` (attach an existing remote) is refused. |
| `POST /githost/api/projects/<project>/repositories/adopt` | `qits:system` | `{"repositoryId", "name", "url"?, "archetype"?}`: a row for a bare this host holds; again, the row unchanged. |
| `POST /githost/api/projects/<project>/repositories/reconcile` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:desk` | Rows against the catalog: adopts a row for each declared repository whose bare this project's names index names (`ADOPTED`; a bare is never claimed because its storage id equals the name), gives each declared row its component, its backup url and the `archetype` and `archived` of its `.config/qits/repository.yml` (`KEPT`, `COMPONENT_UPDATED`, `SYNC_TARGET_UPDATED`, with a warning when they changed), reports rows no entry declares (`UNDECLARED`) and entries it cannot act on (`SKIPPED`, with why). qits-projects' answer without its configuration part. |
| `POST /githost/api/projects/<project>/agent-config-repository` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:agent` | No body. The project's `qits-agent-config` (archetype `AGENT_CONFIG`), as qits-projects' `ensureAgentConfigRepository`: 201 with the bare row when this call made it, 200 with the row as it stands when a repository of the project already answers to the name. A new one is a bare seeded from the agent configuration template (`internal/wrapper/template/agent-config`, subject `chore(platform): initialize the agent configuration template skeleton`) and its row; no wrapper entry, no backup twin. |
| `POST /githost/api/projects/<project-id>/wrapper-repository` | `qits:admin`, `qits:admin-agent` | `{"slug"}`: a new project's wrapper, the last step of a project's creation (qits-projects' `createWrapperRepository`, greenfield). A bare `<slug>-<slug>` whose main holds qits-projects' project template (`internal/wrapper/template/project`, `CLAUDE.md` committed as a link to `AGENTS.md`, subject `chore(platform): initialize the project template skeleton`), and its row, archetype `PROJECT`, no backup twin. 201 with the bare row; 200 with the row when the project already has that wrapper, so a retry is safe. Refused: an `upstream` (400: the brownfield clone is not ported), a project this host knows under another slug (409 `slug-mismatch`), a slug another project with repositories holds (409 `slug-taken`: taking it would move their clone urls), a wrapper of another name (409 `wrapper-exists`), a repository already named `<slug>-<slug>` (409 `name-taken`). |
| `GET /githost/api/projects/<project>/backup-address` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:desk`, `qits:agent` | Where the project's wrapper is backed up, with which sign-in, and who set or removed that, newest first (qits-5776). |
| `PUT /githost/api/projects/<project>/backup-address` | a verified person, an admin agent, the platform's delivery desk, `qits:system` | `{"backupUrl", "reason", "confirm"?}`: where the wrapper is backed up, and so the project's other repositories. See "The address of a project's copies". |
| `DELETE /githost/api/projects/<project>/backup-address` | the same | `{"reason", "confirm"?}`: ends the project's copies. |
| `DELETE /githost/api/projects/<project>/repositories` | `qits:admin`, `qits:admin-agent` | `{"confirm": "<slug>"}`: every repository of the project goes, bare, names and row, the wrapper last; what qits-projects' project delete does to them (`deleteInternal` on each). Each one publishes `RepositoryDeleted`, the same event as deleting it alone; qits-projects' `ProjectDeleted` follows when all are gone (qits-5139). Answers `{"repositories": [names]}`, null for one without a name. `confirm` must be the project's slug (400 `confirmation-mismatch`). Refused with nothing deleted (409 `still-referenced`) while this host sees something using one of them: an open remote sign-in terminal, or an entry of another project's wrapper `.gitmodules` whose url, folded against that wrapper's clone url, is `/git/<slug>/<name>` or `/git/<id>` on a qits git host (a wrapper whose `.gitmodules` cannot be read refers to nothing). No other project's repository is touched. A delete cut short has announced what it deleted; the next call deletes and announces the rest. |
| `PATCH /githost/api/repositories/<id>` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:desk` | `{"name"}`: the repository answers to the new name alone; the entry and its gitlink move to the new path in one commit; publishes `RepositoryRenamed` with qits-projects' payload. Refused while a release request of the repository is open (below); its own name again changes nothing. |
| `PUT /githost/api/repositories/<id>/main-branch` | the same | `{"branch"}`: the branch must exist (400 `unknown-branch`). |
| `DELETE /githost/api/repositories/<id>` | `qits:admin`, `qits:admin-agent` | Deletes the row, its names and its bare and publishes `RepositoryDeleted` (`projectId` the slug, `repositoryId`, `name` when it has one, `deletedAt`). Only for a repository nobody needs to read again: an archived one, or one with no history (no ref, or no bare). One that is not archived and holds any ref is refused first, with nothing written (409 `archive-first`, qits-4315): retire it with `qits repositories archive`, which keeps it readable as `archived_<name>`. One the wrapper still declares is refused (409 `still-declared`) unless `?removeFromWrapper=true`, which first takes its entry and gitlink out in one commit. The project teardown (`DELETE …/<project>/repositories`) is not bound by the history rule. |
| `DELETE /githost/api/repositories/<id>/branches?branch=` | `qits:admin`, `qits:admin-agent` | A person deletes a branch (qits-projects' `deleteBranch`). Refuses, in this order: a component its project's wrapper does not declare (400 `bad-request`; a wrapper that declares nothing or cannot be read lets it through, as qits-projects), a name that is not a branch name (400 `bad-request`), a branch a workspace forks from (400 `has-child-workspaces`; 503 `workspaces-unavailable` while this host cannot ask qits-workspaces, so today every call ends here), no bare (404), the main branch, HEAD's or the row's (400 `protected-branch`), a branch that does not exist (404 `no-such-branch`). The ref is removed as a compare-and-swap (409 `ref-moved`) and `SCMDeleteBranch` is published. Answers `{"success": true}`. The machine primitive `DELETE …/branches/<name>` is another door ("Giving up a branch"). |

**The backup url** of a repository is where its content is pushed, so it fails closed. A
`.gitmodules` entry's url, or adopt's `url`, is relative (`../<name>.git`), folded against the
wrapper's backup url and kept in that url's directory (the forge organisation); or absolute on the
wrapper's own https scheme and host. No credentials, query, fragment, percent-encoding or `.`/`..`
segments; no other host, port, scheme, local path or scp-style `host:path`. Without a wrapper backup
url a relative entry gives none and an absolute one is refused. A refused entry is `SKIPPED` by the
reconcile; adopt answers 400 `backup-url-refused`. Before any new backup url is stored (create,
adopt, the reconcile) the backup twin check is asked; its refusal is the same SKIPPED line or 400
(create: `backup-twin-refused`). The check is the backup feature's (below).

**The address of a project's copies** (qits-5776, `internal/api/catalog/backupaddress.go`). The
wrapper is declared nowhere, so a person states its address, and the others follow from the
`.gitmodules`. This publishes a project's code, so it fails closed:

- **Who.** Those who may reset a backup twin (`app.Deps.Decider`); a plain agent gets 403. Who
  decided, when and why is in `repository_backup_address`: a row for the wrapper when it is set, one
  for each repository that had an address when it is removed.
- **Nothing without `confirm`.** Without it the answer is a preview: every repository of the project
  with `COPIED` and its address, or `NOT_COPIED` and why. It asks the forge the same questions.
- **The address** is a plain https url of `<organisation>/<repository>` (as above) on the forge of the
  wrapper's present address. A wrapper without one is held to `QITS_GITHOST_BACKUP_FORGE`. No other
  repository may have it as its copy (409 `backup-address-taken`).
- **The copy** (`backup.Service.CheckCopy`) answers `ls-remote`, is empty, or its main is ours or
  behind ours, and takes a push: `git push --dry-run`, which sends nothing, because a public
  repository answers every reader. The refusals are 409 with git's words, and with what to do when a
  sign-in is missing. With backups off nothing can be checked: 409 `backups-disabled`.
- **With `confirm`** the wrapper's address is stored, a reconcile gives the declared repositories
  theirs, and a first backup of each is queued. A repository whose copy fails the check gets no
  address; once its copy is right, set the address again.
- **Removing** takes the address of every repository of the project, archived ones too, in one
  transaction. Nothing on the forge is deleted. A push that runs already ends.
- **The sign-in** is the project's route in its wrapper's `.config/qits/egress.yml`
  (`PROJECT_TOKEN`), else the git host's own sign-in for the forge, which every such project shares
  (`SHARED`), else `NONE`. Each answer says which, and how to give the project a token.

`qits:system` may call each of them. A desk (`qits:desk` without an admin role) acts only in the
project of its `project` claim (403), except the platform's one delivery desk: that of the project
with the slug `qits` acts in every project (qits-5058, `app.IsPlatformDesk`). While the project with
that slug cannot be read, it is held to its own like any other. A desk whose token has no `project`
claim and the `context_kind` `desk-delivery` is the platform's too, whether or not that project can
be read (qits-5426). The wrapper repository itself cannot be renamed or deleted.

**No rename while a release request is open** (qits-5161, `archive.RenameCheck`). The old name's address
answers 404 at once, and the steps of a release hold that name. So before anything is written the githost asks
qits-release for the repository's requests, as an archive does, and refuses with 409 `rename-blocked`, naming
each open one with its state; 502 or 503 `release-requests-failed` when qits-release cannot be asked. It holds
for every write that takes away the name the row shows: `PATCH /githost/api/repositories/<id>`,
`PUT /githost/api/repository-records/<id>`, `PUT /git/<id>/names` (both also for a repository the name moves
away from) and an adopt of a bare that still answers to another name. A write that keeps the name asks nobody,
and neither do a new repository, a reconcile, an unarchive and a restore.

Two names are reserved: the wrapper's, `<slug>-<slug>`, and the agent configuration's,
`qits-agent-config`. Create, adopt and rename refuse them (400 `reserved-name`), the reconcile skips
an entry under one, and no path but their own APIs gives a row the archetype `PROJECT` or
`AGENT_CONFIG` (a committed `.config/qits/repository.yml` stating either is a configuration warning).
The agent configuration repository keeps its name. `POST …/agent-config-repository` answers an
existing repository only when its archetype is `AGENT_CONFIG`; any other under the name is 409
`agent-config-name-taken`, so nobody can hand the platform an agent configuration of their own.
qits-projects has none of these guards.

**The wrapper commit** is git plumbing on the bare, with no working tree: a private index from the
tip's tree, the new `.gitmodules` blob and the gitlinks, `write-tree`, `commit-tree`, then
`update-ref refs/heads/<main> <new> <old>`, which fails if main moved since it was read. Then the
whole commit is built again on the new tip, up to three times (409 `wrapper-moved` after that). A
`.gitmodules` that does not parse is 422 `malformed-gitmodules`; every name, component, path and
url that reaches git is checked first (`wrapper.Segment`, `SafePath`, `SafeURL`, `BranchName`). The
commit is announced as a push is (`SCMPublishCommit`). A create whose wrapper commit fails removes
its bare and row again. Rows of one project are written one at a time (a Postgres advisory lock),
so a name is checked and taken in one step.

**The backup twin** must admit a create (`catalog.Twins`, `forge.TwinCheck`): an `ls-remote` of
the url with the stored credential must answer within `QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT`.
With backups off every twin is admitted (qits-projects' `BackupTwinCheck`).

## Backups, archive and tag collection

qits-projects' backup, archive and tag-collection APIs, moved here (qits-3386). `qits:system` may
call each of them.

| API | Roles | What it does |
|---|---|---|
| `POST /githost/api/repositories/<id>/backup-sync` | `qits:admin`, `qits:admin-agent` | Queues a backup of the repository: 202 `{scheduled}`. |
| `POST /githost/api/projects/<project>/repositories/backup-sync` | the same | Queues every repository of the project with a twin: 202 `{scheduled}` (a count). |
| `POST /githost/api/repositories/<id>/backup-reset` | a verified person, an admin agent (recorded as `agent:<its id>`), the platform's delivery desk, `qits:system` | `{"reason"?}`: pushes our main over a twin the backup cannot push to. A twin behind, absent or equal is fast-forwarded; one with no common history is overwritten under a lease (`UNRELATED_RESET`); a twin ahead or diverged is 409 (`twin-ahead`, `twin-diverged`), never overwritten. Recorded in `repository_backup_reset`. |
| `GET /githost/api/repositories/<id>/backup-resets` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:agent` | The resets, newest first. |
| `GET /githost/api/repositories/<id>/sync-status` | the same | Main against the twin's main: `{branch, remoteReachable, remoteExists, ahead, behind}`. |
| `GET /githost/api/repositories/<id>/remote-login` | a verified person, an admin agent, `qits:system` | The sign-in terminal, a websocket: an interactive push to the twin, so a person types the forge's login once and git's `store` helper keeps it. Not in the OpenAPI document. Its contract is below. |
| `POST /githost/api/repositories/<id>/archive`, `…/unarchive` | `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:desk` | Edits `repository.archived` in `.config/qits/repository.yml` as text (refused with 422 `ARCHIVE_EDIT_REFUSED` when anything else would change), commits it on `archive/<name>` or `unarchive/<name>` and asks for that branch's release: 202 `requested`, or 200 `unchanged` when main already says so. **Until qits-3388 this host cannot ask for release requests: an edit answers 503 `release-requests-unavailable` and writes nothing** (`unchanged` still answers). |
| `POST /githost/api/projects/<project>/repositories/restore` | the same | `{"name", "url"?, "component"?, "archetype"?}`: brings a deleted repository back from its backup twin straight into the archive (qits-4315). The twin is `url` (checked as adopt checks one: on the wrapper's forge, plain) or `../<name>.git` folded against the wrapper's backup url, then its `archived_<name>` sibling (a twin an archive already renamed). Every branch and tag is fetched into a new bare with a fresh id, through the backup's own plumbing (`forge.Git`: the stored forge credential, or the project's egress route) and as an import: no receive hook, no commit-subject check, no `SCMPublish*`. Main is the twin's HEAD branch. The twin is renamed to `archived_<name>` (the archive's renamer; skipped when it already is), then the row is written archived as `archived_<name>` in one transaction and `RepositoryArchived` goes out; no wrapper entry, no release request. A failure before the row removes the bare again. 201 `{repository}`; 200 with the row already at `archived_<name>`. Refused with nothing written: a name that is not a plain repository name or starts with `archived_` (400 `bad-request`), a reserved name (400 `reserved-name`), a url off the wrapper's forge (400 `backup-url-refused`), a name a repository of the project still answers to (409 `still-present`: archive it instead), backups off (409 `backups-disabled`), no wrapper backup url to derive from (409 `no-backup-url`), no twin answering with a branch (404 `no-twin`, naming the urls tried). A failed fetch or rename is 502 (`twin-fetch-failed`, `backup-twin-rename-failed`). |
| `POST /githost/api/gc/tags` | `qits:admin`, `qits:admin-agent` | `{"dryRun"?, "pins"}`: judges every repository's release tags and deletes the ones nothing keeps (below). `dryRun` is true unless the body says false. |
| `POST /githost/api/gc/baseline-pins` | the same | `{"pins"}`, as for `gc/tags`: answers `{"generatedAt", "refs", "blobs"}`, the SHA-256 of every test baseline to keep (below). Changes nothing. |

**The sign-in websocket** (`internal/api/backups/signin.go`, `internal/signin`; qits-projects'
`RemoteLoginTerminalSocket`, which is outside its OpenAPI document too). This is the contract the CLI
and the SPA build on:

- **Path.** `GET /githost/api/repositories/<id>/remote-login` with a websocket upgrade (`ws://` or
  `wss://`). `<id>` is the repository's name, with
  `?project=` as above for the REST API, or its storage id.
- **Who.** The bearer goes in `Authorization: Bearer …` on the upgrade request (the CLI). A browser,
  which cannot set that header on a websocket, offers it as subprotocols instead (qits-3502):
  `new WebSocket(url, ["qits.bearer", token])`, the scheme of the landing app's `BearerWebSocket`
  and of every gated Go service. The gate (qits-integrations-golib `auth.Normalizer`) moves the
  token into `Authorization` before any check here, so it meets exactly the header's checks, and
  the upgrade answers `Sec-WebSocket-Protocol: qits.bearer`, never the token, which is logged
  nowhere. The landing app's `qits-spa` sign-in gets a person's CLI token, so it counts as a
  verified person below. Without the gate (no certificate, or `QITS_INGRESS_AUTH_ENABLED=false`)
  an offered token is no credential: 401. The route admits
  `qits:admin`, `qits:admin-agent` and `qits:system`. Of those, only `qits:system`, a verified
  person or an admin agent goes on. An admin agent's token has the `context_kind` `workspace-admin`
  and `qits:admin-agent`; it is the equal of a person with `qits:admin` (owner, qits-5558). A verified person is a person's qits CLI token: `credential_type` `cli`, no
  `context_kind`, no `clients/` group, holding `qits:admin` or `qits:admin-agent`.
  qits-projects admits any `qits:admin` or `qits:admin-agent` bearer and a browser session cookie;
  this host reads bearers only.
- **Before the upgrade**, errors are ordinary JSON answers: 401 with no valid bearer, 403
  (`forbidden`) for any other caller, 400 for a malformed id, 404 `no-such-repository` for an unknown one.
- **Origin.** Admitted: no `Origin` (the CLI), an `Origin` whose host is the request's own, and a
  page the platform's CORS rule (qits-integrations-golib `cors`) admits: `https://qits.<QITS_DOMAIN>`
  (the landing app), `https://<app>.qits.<QITS_DOMAIN>` with one label that is not `public`, and a
  loopback page (`http://localhost[:port]`, `http://127.0.0.1[:port]`, the landing app under
  `ng serve`). Any other `Origin` is refused with 403 (`forbidden-origin` from this handler, or
  the gate's 403 for a `qits.bearer` offer). The gate refuses such an offer before it reads the
  token; this handler judges the `Origin` after the bearer and role checks.
- **Server to client.** Text frames, each a run of raw terminal output (UTF-8, ANSI escapes
  included) to write to a terminal emulator as it comes. On attach, the output so far comes first,
  at most the last 256 KiB. When git exits, a last yellow line
  `[sign-in terminal exited (code N)]` comes, then a normal close (1000). That close is the
  client's cue to read `GET …/<id>/sync-status` again. When the terminal cannot start, one yellow
  line says why, then the same close. Examples: no backup url, a url this host does not push to,
  no bare, an unreadable main branch.
- **Client to server.** Text frames of JSON. `{"type":"data","data":"<keys>"}` types into the
  terminal. `{"type":"resize","cols":N,"rows":M}` sets its size: a missing value counts as 80
  columns or 24 rows, and a size of 0 or less, or over 1000, is ignored. The terminal starts at
  80×24. Any other frame is ignored.
- **Lifetime.** One terminal per repository, shared by every client attached to it. Closing the
  socket only detaches. The terminal ends when git exits, or `QITS_GITHOST_SIGNIN_LINGER` after
  its last client went. A client that reconnects within that time gets the same prompt, with the
  output replayed. A client that does not take a frame within 10 s is dropped.
- **What it runs.** `git push --end-of-options <backup url> refs/heads/<main>:refs/heads/<main>`
  in the bare, with the forge credential configuration (below), so a successful sign-in also
  pushes main. While a terminal is open on a repository, its project's repositories cannot be
  deleted (409 `still-referenced`).

**Backups** (`internal/backup`) push main and every tag to the row's stored backup url, a debounce
(`QITS_GITHOST_BACKUP_DEBOUNCE`) after each push here and every `QITS_GITHOST_BACKUP_INTERVAL` for
every repository with a twin, one push per repository at a time. The outcome (`SUCCEEDED`,
`AUTH_REQUIRED`, `UNREACHABLE`, `FAILED`) goes to the row's `lastBackup`. A push only ever goes
to a stored url; no API takes a url to push to.

`lastBackup` also says what the twin misses (qits-3653). A backup reads main's sha and pushes that
sha, so the row keeps exactly what the twin got. `succeededAt` is when a backup (or a reset) last
succeeded, kept through later failures. `unsyncedCommits` is `git rev-list --count <pushed>..<main>`
in the bare, counted on each failure: 0 after a success, null when no backup succeeded, the pushed
sha is gone or there is no twin. A backup runs after every push, so the count stays current
without counting on a read. A writer's `lastBackup` (`PUT /githost/api/repository-records/<id>`) of `SUCCEEDED` sets
`succeededAt` to its `at` and the count to 0, with no sha to count from later; any other outcome
keeps both; none clears both.

**The forge credential** is one git `store` file on the data volume,
`<QITS_GITHOST_DATA_DIR>/credentials/git-credentials` (mode 0600, its directory 0700), written
only by git itself during the sign-in terminal. Every git call to a forge (`internal/forge`) gets
it as configuration in the environment (`GIT_CONFIG_COUNT`: no ambient credential helper, then
`store --file=…`; no redirects; no askpass; no global config; https only). So the credential is
never on a command line, in a url, in a repository's config, in a log, an event, an answer or an
error. A url with a user or password in it is refused before git sees it, and errors never repeat
a refused url.

**Tag collection** (`internal/tagsgc`, qits-projects' `TagKeepRule`) judges release tags only
(`YYYY.MMDD.HHMMSS`); every other tag stays. A release tag on this host stays when it is among
the newest `QITS_GITHOST_GC_TAGS_KEEP_NEWEST` (5) of its repository (`NEWEST`), a pin source names
its version (`PINNED_VERSION`; every release version anywhere in the four answers; a `ciDaemon` an older caller still
sends is read too, and an absent one is empty, qits-3878), a kept tree
pins its commit as a gitlink (`GITLINK`; followed across repositories until nothing new turns
up, starting from every main), it is not merged into its main yet (`IN_FLIGHT`), or it is
younger than `QITS_GITHOST_GC_TAGS_MIN_AGE` (1 day; an unknown age is young, `YOUNG`). On a twin,
a tag this host also holds goes only when it went here; one only the twin holds stays when
pinned, pinned as a gitlink or in flight. A repository or gitlink that cannot be read sweeps
nothing anywhere. Host deletes are `update-ref -d` at the judged object, announced as
`SCMDeleteTag`; twin deletes are pushes leased to the judged object, 100 tags a push, under the
repository's backup lock. Only tag refs go: **the object store is never collected.**

**Baseline pins** (`internal/tagsgc/baselines.go`, qits-5380) tell qits-artifacts which test
baselines to keep. `blobs` is the SHA-256 of each baseline a `.baselines/**/*.ref` file (one line,
`sha256:<64 hex> <bytes>`; `.baselines` at the root only) names in the tree of a kept ref, sorted,
each once. `refs` counts the kept refs, over all repositories. These are kept:

- every branch;
- every release tag the tag collection keeps as `NEWEST`, `PINNED_VERSION`, `GITLINK` or
  `IN_FLIGHT`. `YOUNG` does not count: age alone keeps no baseline, nor does a young tag's gitlink.
  A pin on a consumer's pacts (`<consumer>-pacts-<provider>`) keeps the tag but does not count here:
  the provider's tests read no baseline;
- every other tag, and every tag of a repository on disk without a row: the tag rule never deletes them.

A deletion hangs on this list, so it is whole or an error: a repository, ref, tree or `.ref` file
that cannot be read or parsed answers 500 `baselines-unreadable`, and `detail` names it. The refs
are listed after the tags are judged, twice, so a merge or release made meanwhile leaves no gap. A
`.baselines` directory or reference that many refs share is read once; 950 refs with 50,000
different references take about two seconds.

## History reads

qits-projects' repository reads of branches and commits, and its release request's change reads,
move here (qits-3387). They answer what qits-projects answers, plus a `truncated` flag where a
cap cuts. Roles: `qits:admin`, `qits:admin-agent`, `qits:desk-admin`, `qits:agent` and
`qits:system`. A range is a commit and a base: `parent` names the base on every read, so
`parent=A` on commit `B` reads `A..B`; the base may be the empty tree
`4b825dc642cb6eb9a060e54bf8d69288fbee4904`. Every revision is resolved to a sha before git sees
it; an unknown one is a 404 `no-such-rev`.

| API | What it answers | Cap |
|---|---|---|
| `GET …/<id>/branches` | Every branch by name, with `sha` (its commit), `parent` (the main branch: the row's, else HEAD's; null for the main branch), `ahead`/`behind` against it, and `canCleanup`: qits-workspaces' `canCleanupBranch` rule, true when the branch is not the main branch, nothing is ahead of it and qits-workspaces lets it go (below). One `rev-list` walk counts every branch; a walk that fails is a 500. | |
| `GET …/<id>/commits?branch=[&parent=][&limit=]` | `parent..branch`, newest first; without `parent`, against the main branch (the whole history for the main branch itself). | 1000 commits |
| `GET …/<id>/commits/<commit>/changes[?parent=]` | The files changed against `parent`, else the first parent, else the empty tree; renames found. `total` counts every file. A gitlink carries `submodule` (`repositoryName`, `name`, `oldSha`, `newSha`, `detail`), as qits-projects' release request labels a fold's: the commit's `.gitmodules` names it, the project resolves the name, `repositoryName` is the resolved repository's own name (null when none is), and `detail` says why it cannot be expanded (the sentences of `…/submodule`, below). Every other file has `submodule: null`. | 2000 files |
| `GET …/<id>/commits/<commit>/diff?path=[&parent=]` | One file's patch against the same base. Over the cap: no text. | 1 MiB |
| `GET …/<id>/commits/<commit>/submodule?path=[&parent=]` | The gitlink at `path`, expanded: the submodule repository (`.gitmodules` url → name → this project's repository), the two pins, its commits between them and the files they change. A chain that stops is a sentence in `detail` on a 200. | 1000 commits, 2000 files |
| `GET …/<id>/commits/<commit>/submodule/diff?path=&file=[&parent=]` | One file's patch inside that submodule, between the pins; empty when the chain stops. | 1 MiB |
| `GET …/<id>/commit-subjects[?branch=][&limit=]` | How the newest commits fit the commit-message forms (`internal/refrules`), the ones that fit none, and the qualified ids named. | limit 100, at most 1000 |
| `GET …/<id>/introductions?path=[&rev=][&operationId=…]` (`findIntroductions`, qits-3721) | For each API operation the pact v4 file at `path` records (each interaction's `comments.references.qits-call.operationId`), or each asked one, the commit that introduced it: the newest commit of the file's simplified history (as `git log -- <path>` walks it, so a branch's commit rather than its merge) whose version records it while no parent's does, with the qualified ids its subject names. `absent`: asked and not recorded at `rev`; `untraced`: past the cap. A file that is no pact is a 422 `not-a-pact`. | 300 commits, 500 operations |

**What qits-workspaces holds on a branch** (`internal/workspaces`, qits-projects' `WorkspaceLookup`
port) decides two things: `canCleanup` (no active agent's wrapper branch, no unsaved work in a
workspace on the branch, no workspace forking from it) and whether a person may delete a branch
(no workspace forking from it, below). Those facts are qits-workspaces', in its own database. Until
this host asks qits-workspaces, the stand-in `workspaces.Unknown` can tell nothing, so `canCleanup`
is always false (as qits-projects answers it, with no lookup wired) and a person's branch delete is
refused with 503 `workspaces-unavailable`.

## Who may do what

- **A caller proves itself with an idp bearer**: `Authorization: Bearer`, or a JWT as the HTTP Basic
  password (what git's credential helpers send). `/git/**` admits `qits:admin`, `qits:admin-agent`,
  `qits:system`, `qits:git:external`, `qits:agent`, `qits:ci-run`, `qits:git:read`. A 401 offers
  Basic and Bearer.
- **`qits:system` may use every API**, the storage scheme included (owner ruling).
- **The storage scheme `/git/<id>` belongs to the storage client**: besides `qits:system`, only the
  self-role `clients/<QITS_GITHOST_STORAGE_CLIENT>` opens it (the content reads also admit
  `QITS_GITHOST_CONTENT_READERS`). There is no open mode: the service refuses to start without a
  storage client, and the guard refuses the scheme should it ever be empty. (The Java githost leaves
  the scheme open when its key is unset; this one does not, owner ruling.)
- **A token bound to one repository** (the claim `repository`, one githost `repositoryId` as a
  string, qits-3509; qits-release's step tokens carry it) reaches only that repository, and only
  when its `project` claim covers the repository's project, by id, slug or `*`. The claim narrows
  what the roles open; it never widens it. Absent, nothing changes. The refusal is always the same
  403 `the token is bound to one repository and may not reach this`, so it tells nothing about
  whether another repository exists; 503 when the name index cannot be read.
  - `/git/<project>/<name>`: `info/refs`, `git-upload-pack`, `git-receive-pack`, `blob` and `tree`
    resolve the name and refuse any other repository, and a name that leads nowhere.
  - `/git/<id>` (storage scheme): the same for `info/refs`, the two packs, `blob` and `tree`. The
    list `GET /git`, the lifecycle (`PUT`, `GET`, `HEAD`, `DELETE /git/<id>`) and the names are
    refused, as is every path under `/git` that is no route.
  - `/githost/api`: a read (`GET`, `HEAD`) that names one repository as `{repoId}` (describe,
    branches, commits, changes, diff, tree, file, raw, tags, lines of code, one branch, contains,
    the repository row, the backup resets and sync status) admits the token for its own id only.
    Every other API is refused: every write, its own repository's included (a fold reads the
    submodules' tags, a catalog write moves the wrapper; the token pushes through git instead),
    the lists (`/githost/api/repository-records`, `…/projects/<project>/repositories`,
    `/githost/api/loc`), the lookup by name and the sign-in terminal
    (`…/remote-login`, which replaces a credential every backup shares). The catalogue
    `GET /githost/api/repositories` stays open, as it is to a caller with no credential: it answers
    ids only.
  - `{repoId}` of `/githost/api/repositories/{repoId}…` and of `/githost/api/repository-records/{repoId}…`
    (but not of the `PUT` of a whole row) also takes the repository's name, with
    `?project=<slug or id>` for a name that several projects have (409 `ambiguous-repository`
    otherwise). The check above is made on the repository the name leads to, and a bound token gets
    the same 403 for a name that leads nowhere. `/git/<id>` takes no name.
  - A read that follows a gitlink to another repository (`…/commits/<commit>/submodule`,
    `…/submodule/diff`, the labels of `…/changes`) checks that repository too. Outside the token's
    reach the submodule is not read: no name of the repository, the sentence `The token is bound to one repository;
    this submodule is not read` (an empty patch for the diff), the same whether the repository
    exists or not.
  - A malformed claim (not a string, empty, `*`, not a UUID) reaches nothing.
- **A read-only token** (qits-idp's `repo-read`, qits-3509: `qits:git:read` and no other role that
  opens `/git`) fetches its one repository and does nothing else. Without a `repository` claim it
  reaches nothing (the scope refusal). It is refused, before any name is resolved, the receive-pack
  advertisement (`info/refs?service=git-receive-pack`), `git-receive-pack` and every other write
  under `/git`, with 403 `the token may only read its repository`. Otherwise it is a bound token as
  above: `info/refs` and `git-upload-pack` (and `blob`, `tree`) of its own repository in a project
  its `project` claim covers. No `/githost/api` route admits its role. It ends at its `exp`, which
  qits-idp never sets past the token's own expiry.
- **Which refs a push may move** comes from the credential's scope, never its roles: `git_refs`,
  then `git_ref_pattern` / `qits:git:external` (only `refs/heads/external/*`), then a person's CLI
  token (only `refs/heads/external/*`), then a `qits:system` client (anything), else nothing.
  `qits:desk-admin` never pushes; `refs/heads/maintenance/automations/*` only for a bump run's exact
  entry. A push outside the scope is refused whole.
- **An agent deletes no branch of a ticket or an epic by a push** (qits-5460): a credential with a
  `git_refs` list may not delete `ticket/…` or `epic/…`, also not when main has all its commits. The
  push is refused whole, and the refusal names `qits work branch give-up`, which asks for a reason,
  looks for an open release request and keeps the last commit ("Giving up a branch" below). The other
  branches of a list, an ad-hoc agent's `external/<name>`, belong to no item and cannot be given up:
  the agent may delete those. A platform service client and a person are not concerned. **A force push
  is not checked**: it can still take a branch's commits away without keeping them.
- **A ref the hook cannot read refuses the push**: git allows characters such as a no-break space in the
  name of a ref, and a line that the hook skipped would pass every rule.
- **The default branch's seatbelt** (`QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH`, default true, or
  a row in `repository_protection`) refuses updating or deleting HEAD's branch, unless
  `-o qits.release` and a fast-forward, or `-o qits.token=<QITS_REPOSITORIES_GIT_PUSH_TOKEN>` from a
  `qits:system` client. Only that ref is refused; the rest of the push lands.
- **Every new commit's message has an accepted form** (`internal/refrules/messages.go`, the shared
  vectors in `internal/refrules/testdata`). A repository with no ref adopts its history unchecked.
- **`refs/qits/` is this host's own** (qits-5025): no push creates, moves or deletes a ref there,
  whatever the credential, `qits:system` included. Such a push is refused whole.

### How the rules run

The HTTP handler decides the scope and the protected ref before git starts, and hands them to git in
the environment. git receive-pack runs the hooks in `core.hooksPath`, which are two-line scripts that
exec this same binary as `qits-githost-goservice hook <name>`:

- `pre-receive` refuses a push outside the scope, one by which an agent deletes the branch of a ticket
  or an epic, or one with a malformed commit message;
- `update` refuses each ref the seatbelt refused (a pre-receive hook can only refuse a whole push);
- `post-receive` writes the refs that moved to the push's scratch directory.

The token never reaches git: the handler strips `Authorization` before it starts http-backend.

Every refused push is logged once (qits-5113): `push refused` with `repository`, `branch`, the
credential's `subject` and the `rule`: `scope`, `branch deletion`, `protected ref` or `commit message` at
INFO, `no verdict` or `hook failed` (this host's own trouble) at WARN. The hook that refuses writes it to the
push's scratch directory, and the handler logs it when git has ended. What cannot be written there is
only missing in the log: the push stays refused. For a commit message the line gives the number of
commits and the first one's id, never its text. A workspace's daemon tries a refused push again, at most
every 10 minutes in the end, and each try has its line.

## Giving up a branch (qits-5025)

`DELETE /githost/api/repositories/<repository>/branches/<branch>?expectedSha=<commit>&keep=true`
(`qits:system`) deletes a branch and keeps its last commit as
`refs/qits/given-up/<branch>/<commit>`, both in one ref transaction. Without `keep` the door only
deletes.

- **Answers.** 204: deleted and kept, `SCMDeleteBranch` is published with the commit. 204 also,
  without a second event, when the branch is gone and that commit is kept already: a caller who lost
  the answer asks again. 400 `bad-request`: no `expectedSha`, or a parameter not of its form. 404
  `no-such-repository` or `no-such-branch`. 409, with nothing deleted: `protected-branch` (the default
  branch), `ref-moved` (the branch is not at `expectedSha`), `kept-ref-taken` (another kept ref stands
  where this one would, which takes a branch named like another with a commit id behind it).
- **Taking it back** needs only the right to read the repository and to push the branch:
  `git fetch origin refs/qits/given-up/<branch>/<commit>`, then
  `git push origin FETCH_HEAD:refs/heads/<branch>`. The kept ref stays.
- **It lasts** as long as the repository's directory here: a repack keeps what any ref reaches, and
  nothing deletes a kept ref. A rename and an archive leave the directory alone. The GitHub backup
  holds only main and the tags, so a restore from it brings no kept commit back.
- **Who sees it.** No branch list. In git's protocol v2 a client asks for the refs it wants, and a
  clone or fetch asks for branches and tags; only a `git ls-remote` without `--heads` or `--tags` and a
  mirror (`refs/*`) are told the kept refs. Protocols v0 and v1, and every push, are sent all refs
  before they ask, so there the kept ones are left out (`transfer.hideRefs`): over v0 fetch the
  commit by its id.

## Direct ingress (qits-3260)

With `tls: wildcard` in `.config/qits/deployments.yml` the deployer hands the service the platform
certificate (`QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`) and its names (`QITS_SERVED_HOSTS`). With
both files set, the service serves its own host, with no edge in front of it (qits-integrations-golib
`tlsserve`, `auth.Normalizer`, `cors`; `internal/ingress`):

- **TLS on 443**, HTTP/2 offered. A TLS request for a name not in `QITS_SERVED_HOSTS` gets 421.
  Port 8080 stays, and serves everything. Callers reach 443 directly (`ingress: direct`, the only
  mode), and qits-dns points the name at the service.
- **The certificate in memory** (qits-3258, `certificate_reload: memory`, `internal/certificate`):
  the service starts from the deployer's files, so it starts while qits-certificates is away. Then
  qits-integrations-golib `tlscert` fetches each new certificate from qits-certificates with the
  service's bearer (on `CertificateIssued` and `CertificateExpiring`, and 7 days before the held
  one ends) and serves it on the next handshake, with no redeploy. A new certificate that covers no
  served name the held one lacks is ignored. Readiness check `public-certificate`.
  `certificate_test.go` proves both.
- **The gate**, on 443 and on 8080. Every credential form arrives at the routes as
  `Authorization: Bearer <JWT>`: Bearer JWT and Basic `oauth2:<JWT>` are checked offline; Bearer or
  Basic `qits_tok_` is introspected at idp with the service's own client; a Basic client id and
  secret (maven, npm, git, CI) is spent at idp as a `client_credentials` grant. Basic with a JWT
  password and any other user name stays accepted, as before the gate. A refusal is 401 with a
  Bearer and a Basic challenge; idp out of reach is 503 with `Retry-After`, never 401. `X-Qits-*`
  headers pass only with a `qits:system` JWT. The rules under "Who may do what" still apply behind
  the gate.
- **Open without a credential**, as today: `/githost/q/health`, `/live`, `/ready`, `/started`,
  `/githost/q/openapi` and the catalogue `GET /githost/api/repositories` (exact paths). A
  credential that is presented is always checked. `/bootstrap-git/` is served past the gate: it
  checks its own capability header, which the gate would strip.
- **CORS** with the rules the retired edge used: https pages under `QITS_DOMAIN` with credentials, loopback pages
  without; a preflight is answered before the gate.
- **No browser session.** The `qits-session` cookie alone opens nothing here, on `/git` or on
  `/githost/api`: 401. The Java services do the same; they take the cookie only on their own pages
  (swagger-ui, the API document), and only as a gate. The landing app signs in with the idp's PKCE
  client (epic qits-543) and sends a bearer to every service, this one included.
- **Shutdown**: 5 s more serving with keep-alive off, then up to 30 s for running clones and pushes.

**The cutover** (qits-3289) is `ingress: direct` beside `tls: wildcard`: qits-dns answers
`githost.qits.<domain>` with this service's VIP, and callers reach 443 there. Nothing changes
inside the service.

Without the certificate nothing of this is on, and the service behaves as before. Settings turn
parts off without a release: `QITS_INGRESS_TLS_ENABLED=false` (all of it), `QITS_INGRESS_AUTH_ENABLED=false`
(the gate), `QITS_INGRESS_CORS_ENABLED=false`. `ingress_test.go` takes every caller's credential
form through the gate on both ports, and resolves the configuration from the deployer's
environment as the binary does.

## Events

After a push, and after every ref move of a REST primitive, the service publishes `SCMPublishCommit`,
`SCMPublishTag`, `SCMDeleteBranch` and `SCMDeleteTag` with the Java githost's payloads, through
qits-eventstream-golib (its outbox keeps what qits-events could not take). `repoName` is the name
the push arrived on, and `projectId` the project's slug: a project id in the address goes out as the
slug this host holds for it (qits-3499), and one with no held slug as addressed. Both are left out on
the id scheme. A push's
`X-Qits-Causation-Id` becomes each event's parent. The publisher is fixed: `qits-githost-goservice`,
the application name.

Each event declares how long qits-events keeps it (qits-5391, `events.Keeps`): `RepositoryRenamed`
for good; the four `SCM*` events, `RepositoryArchived`, `RepositoryUnarchived` and
`RepositoryDeleted` 30 days.

**`SCMPublishCommit` caps the message at 16 KiB** (qits-3631). A longer commit message goes out cut
to its first 16384 bytes, never mid UTF-8 character, with `messageTruncated: true`; a message that
fits goes out unchanged and without the field. Messages of up to 1.8 MiB ran qits-events catch-up
pages out of heap (qits-3599), and no consumer reads past the subject. The full text stays in the
repository.

qits-maintenance's `go-publisher` setting takes this value, so the sync task can tell the two
githosts apart.

**No push's events are lost to a crash.** Before git runs, the push's record (repository, address,
causation, time) goes to disk in its state directory, and post-receive writes what moved there too,
synced. The events are delivered or in the outbox before the push's response ends, as the Java
githost's post-receive did. A push whose events could be neither delivered nor stored keeps its
record, and so does one whose moved refs could not be read (qits-4822); only a commit this host does
not hold is given up with a WARN. The caller leaving ends none of this. At start, and every five
minutes, every record no running push holds (a flock) is announced again and removed
(`server.Recover`). Each event's id derives from the push and the move, and its time, parent and
subject come from the record, so a replay sends the very same events, which qits-events takes once.

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_GITHOST_DATA_DIR` | The volume: `repositories/<id>.git` and `state/` (hooks, push scratch). Default `/data`. |
| `QITS_GITHOST_STORAGE_CLIENT` | Required. Default `<QITS_ENVIRONMENT or dev>-qits-projects-goservice`, the Go projects service's client (qits-3398). |
| `QITS_GITHOST_DB_RETRY_DEADLINE` | How long a database call waits out a database that is not there yet (the Java githost's `qits.githost.db-retry-deadline`). Default `15s`; `15S` and `PT15S` work too. |
| `QITS_GITHOST_REPACK_DEBOUNCE` | How long a repository goes without a push before it is repacked. Default `1m`. |
| `QITS_GITHOST_REPACK_INTERVAL` | How often every repository not yet one bitmapped pack with a commit-graph is repacked (also at start). Default `6h`. |
| `QITS_GITHOST_CONTENT_READERS` | Roles also admitted to the id-addressed content reads. |
| `QITS_GITHOST_PUBLIC_URL` | The clone URL's origin. Default `https://githost.qits.<QITS_DOMAIN>`; with neither, no clone URL. |
| `QITS_GITHOST_BACKUP_ENABLED` | The backups, the sweep and the twin check. Default `true`. |
| `QITS_GITHOST_BACKUP_INTERVAL`, `QITS_GITHOST_BACKUP_DEBOUNCE` | How often every twin is backed up (default `1h`), and how long a backup waits after a push (default `2s`). |
| `QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT` | How long the twin check waits for the forge. Default `30s`. |
| `QITS_GITHOST_BACKUP_FORGE` | The forge (`https://<host>`) this platform keeps its copies on: the only one a wrapper without a backup url may be given. Default `https://github.com`. |
| `QITS_GITHOST_SIGNIN_LINGER` | How long a sign-in terminal lives with no client. Default `1m`. |
| `QITS_GITHOST_GC_TAGS_KEEP_NEWEST`, `QITS_GITHOST_GC_TAGS_MIN_AGE` | The newest release tags always kept (default `5`), and the youngest a tag may be to go (default `24h`). |
| `QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH`, `QITS_REPOSITORIES_GIT_PUSH_TOKEN` | The seatbelt. |
| `QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE` | The largest fetch negotiation body, default `64M`. |
| `QITS_GIT_AUTHOR_NAME`, `QITS_GIT_AUTHOR_EMAIL` | Who the REST primitives' commits and tags belong to. |
| `QITS_RESOURCE_DB_*`, `QITS_RESOURCE_EVENTSTREAM_*`, `QITS_RESOURCE_IDP_*` | The two databases and the idp client (`.config/qits/deployments.yml`). |
| `QITS_BOOTSTRAP_INGRESS_GIT_*` | The bootstrap ingress. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | The plain and TLS listen addresses. Default `:8080` and `:443`. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE`, `QITS_SERVED_HOSTS` | Set by the deployer for `tls: wildcard`: see "Direct ingress". |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_AUTH_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | Turn parts of direct ingress off. Default `true`. |

## Memory

The cap in `.config/qits/deployments.yml` covers the Go process and every git process it starts.
git gets one pack thread and bounded caches per request (`internal/transport`), and maps at most
16 MiB of a pack at a time (`core.packedGitLimit`).

**Repositories are kept repacked** (`internal/maintenance`): every reachable object in one pack
with a reachability bitmap, unreachable ones in a cruft pack (dropped after two weeks), refs
packed, and a commit-graph of every commit the refs reach, so a history walk reads the commits
from it rather than parsing each commit object (qits-5180). A clone of such a repository sends the pack as it is stored (`pack.allowPackReuse`,
`multi` from git 2.44 on) instead of counting and compressing every object, so its memory does
not grow with the repository. A push marks its repository, which is repacked once no push has come
for `QITS_GITHOST_REPACK_DEBOUNCE` (1m); every `QITS_GITHOST_REPACK_INTERVAL` (6h, and at start)
every repository that is not one bitmapped pack yet, or has commits but no commit-graph, is
repacked. One repack runs at a time, with
one thread and bounded caches, never inside a request.

Measured on 2026-12-04, peak RSS, the Go process and its git processes apart. *Anon* is the
processes' own memory; *file* is mapped files (the git binary, counted once per process, and the
pack windows), which the kernel can reclaim.

| | qits-ci-service (35 MB of packs) | qits-landing-app (1.5 GB of packs, 15 MB blobs) |
|---|---|---|
| Go process, idle and under load | 21-33 MB | 23-32 MB |
| git, push of the whole history | 38 MB (anon 19) | 64 MB (anon 44) |
| git, one clone, not repacked | 47 MB (anon 22) | 62 MB (anon 31) |
| git, three clones, not repacked | 141 MB (anon 67) | 184 MB (anon 93) |
| git, the repack itself | 42 MB (anon 22), 0.2 s | 58 MB (anon 32), 4.6 s |
| git, one clone, repacked | 24 MB (anon 0) | 32 MB (anon 0) |
| git, three clones, repacked | 68 MB (anon 2) | 98 MB (anon 2) |

So after a repack a clone costs about 25-30 MB whatever the repository's size, almost all of it
the git binary's own pages. Before the pack-window limit (128 MiB) a landing-app clone took 172 MB
and three took 510 MB, nearly all mapped pack; before the bounded caches three took 4.2 GB.

The cap is 512m. The worst case is a fresh push of the largest repository while three clones of it
run before its repack, with the repack starting: about 340 MB with the Go process, leaving about
170 MB.

## Building and tests

    go vet ./... && go test ./...

- No test skips (owner ruling): a test runs or fails. The tests that need Postgres start an
  embedded one per package with qits-integrations-golib's `pgtest`, as the Java services do. They
  need `QITS_DOMAIN` and go's credential for qits-mirror (`GOAUTH`, unset means netrc); see
  `pgtest` in qits-integrations-golib's README.

- The tests run real `git` (CI: Debian bookworm's 2.39) against the real handler, with a fake idp
  that signs real tokens. A test package that pushes calls `testkit.Main` from its `TestMain`,
  because git runs the hooks as the test binary.
- Queries are SQL in `internal/store/queries`, Go generated by sqlc 1.31.1 (`sqlc generate`,
  committed); the schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration.
- The pact verification links libpact_ffi (CGO); see qits-integrations-golib's README.

## Contracts

The Java githost's contracts, kept by qits-integrations-golib's `contracts` package; this service
only declares them (`.config/qits/release.yml`, `contracts:`) and calls the library
(`internal/contracts`):

- **The consumers' pacts.** `provider: qits-githost-goservice`: the consumers pact against this
  repository's name (qits-3299). `TestConsumerPacts` verifies the pacts they published, for every deployed and
  rollback version (`qits artifacts fetch deployed-pacts`, so a local run needs the signed-in
  `qits` CLI, or `QITS_DEPLOYED_PACTS_DIR`). No pact is pinned here.
- **The golden masters.** `golden-masters/` is the Java githost's set. `TestGoldenMasters` replays
  every recorded interaction against this service, with the payload of each event it publishes
  (`<state>/<operationId>.<Event>.json`). An archive and an unarchive that change something are
  scenarios (`golden` in `internal/contracts`, `golden-masters/events/`). The release publishes it, when it changed, as
  application `qits-githost` (`eu.wohlben.qits:qits-githost-golden-masters`,
  `@qits/githost-golden-masters`), the Java githost's names: this service serves the `githost`
  host, and qits-ci accepts `qits-<host>` as the contracts application (qits-3299). It is also
  the Go module `qits.<QITS_DOMAIN>/qits-githost-golden-masters` (qits-3387), so a Go consumer
  builds its pacts from it. The packages published under `qits-githost-goservice` before that are
  not published any more.
- **The OpenAPI document.** `docs/openapi.yml`, served at `/githost/q/openapi` and published as
  `@apidocs/qits-githost` since the cutover (qits-3156). `TestOpenAPI` holds it to the routes. The
  sign-in websocket (`remote-login`) is left out, as qits-projects leaves it out of its own
  document (`app.Documented`, the way qits-workspaces-goservice hides its streams). Every other
  operation has a golden master: the release's QA runs `qits contracts coverage` and refuses an
  operation no call in `golden-masters/index.json` records.
- **The generated API** (qits-4859). `openapigen` makes `internal/apigen`, the types and the routes,
  from `docs/openapi.yml`; run it after a change there and commit what it writes:
  `go run qits.wohlben.eu/qits-integrations-golib/openapigen generate`. The release's gate runs its
  `check`. The Git addresses (`/git`, `/bootstrap-git`) stay hand-written: their handler tells the
  paths and the callers apart itself, so their operations are marked `x-qits-in-subtree`. The
  routes that are no operation stand in `openapigen.yaml`.
- **This service's own pacts.** The idp calls of `auth`, the publish and the catch-up reads of
  `eventstream`, the certificate fetch, and an archive's artifact purge, release requests and check for active deployments (`GET /deployments/api/repositories/<name>/active?project=<slug>`; without the project while its slug is not known here). `TestOwnPacts` writes `pacts/` from the libraries' kits, and
  `TestEveryCallHasAPact` fails on a call no pact covers.
- **The entity docs.** `docs/database/githost.md` (the ER diagram) and `docs/entities.json` (the
  entity exposure map), written from `migrations/` and the sqlc models by qits-integrations-golib
  `entitydocs`. `TestEntityDiagram` and `TestEntityExposure` hold them current; the release bundles
  them in `@contracts/qits-githost`, as the Java githost did. A new table needs a
  marking in `internal/contracts/entitydocs_test.go`.

Rewrite golden masters, pacts and entity docs with
`QITS_GOLDEN_UPDATE=true go test ./internal/contracts/`, and review the diff.
Release path verified 2026-12-16 (qits-3993).
