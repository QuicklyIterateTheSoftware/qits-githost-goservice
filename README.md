# qits-githost-goservice

The platform's git host, rewritten in Go (epic qits-3133). It keeps every repository as a plain bare
repository on a volume and serves it with `git http-backend`: clone, fetch and push over smart HTTP,
protocol v2 included. Its own database holds only metadata (the name index, protection overrides,
line counts); nothing of a repository is in Postgres.

It runs beside the Java githost (`qits-githost-service`) at its own host, `githost-go.qits.<domain>`,
until the cutover (qits-3154). The public repository url is the same on both: `/git/<project>/<name>`.

## Routes

| Route | What it does |
|---|---|
| `GET /git/<project>/<name>/info/refs?service=…`, `POST …/git-upload-pack`, `POST …/git-receive-pack` | Smart HTTP, name-addressed (the public scheme). `<project>` is a project id or slug; a `.git` suffix on the name is allowed. |
| `GET /git/<project>/<name>/blob/<rev>/<path>` | The bytes at that path; `Git-Commit-Sha` names the resolved commit. 413 above 8 MiB. |
| `GET /git/<project>/<name>/tree/<rev>[/<path>][?recursive=true]` | `{"entries":[{"name","type"[,"sha","mode"][,"path"]}]}`. A gitlink is `type: commit` with `sha` and `mode: "160000"`. |
| `GET /git` | `{"repositories":[ids]}`. |
| `PUT /git/<id>` | Create, idempotent. Body `{"defaultBranch":"main"}`. 201 or 200. |
| `GET`, `HEAD`, `DELETE /git/<id>` | Describe, exists, delete (204/404). |
| `PUT`, `GET /git/<id>/names` | qits-projects states a repository's whole name set, ordered by `revision`. |
| `/git/<id>/info/refs`, `…/git-upload-pack`, `…/git-receive-pack`, `…/blob/…`, `…/tree/…` | The same on the id-addressed storage scheme. |
| `/githost/api/…` | The REST API: repositories, browse, lines of code and the git primitives (merges, tags, commits, branches, contains). |
| `GET /githost/q/health/ready`, `…/live` | Health. |
| `/bootstrap-git/<id>/…` | The cold boot's ingress; off unless `QITS_BOOTSTRAP_INGRESS_GIT_ENABLED=true`. |

The behaviour of each route is the Java githost's; its README is the long form.

## Who may do what

- **A caller proves itself with an idp bearer**: `Authorization: Bearer`, or a JWT as the HTTP Basic
  password (what git's credential helpers send). `/git/**` admits `qits:admin`, `qits:admin-agent`,
  `qits:system`, `qits:git:external`, `qits:agent`, `qits:ci-run`. A 401 offers Basic and Bearer.
- **The storage scheme `/git/<id>` belongs to the storage client**: only the self-role
  `clients/<QITS_GITHOST_STORAGE_CLIENT>` opens it (the content reads also admit
  `QITS_GITHOST_CONTENT_READERS`). There is no open mode: the service refuses to start without a
  storage client, and the guard refuses the scheme should it ever be empty. (The Java githost leaves
  the scheme open when its key is unset; this one does not, owner ruling.)
- **The githost sync credential** (qits-3140, temporary): a token of `context_kind` `githost-sync`
  whose `azp` names `QITS_GITHOST_SYNC_CLIENT`, whose only role is its own `clients/<sub>`, and
  that has no `git_refs`. It reaches `/git/**` and the storage scheme (never `DELETE /git/<id>`,
  never a content read, never the REST API) and skips the ref rules below except the sync rules. A
  `githost-sync` token that fails any of these checks may do nothing at all. qits-idp does not stamp
  `azp` on commissioned tokens yet, so until it does no token is the sync's.
- **Which refs a push may move** comes from the credential's scope, never its roles: `git_refs`,
  then `git_ref_pattern` / `qits:git:external` (only `refs/heads/external/*`), then a person's CLI
  token (only `refs/heads/external/*`), then a `qits:system` client (anything), else nothing.
  `qits:desk-admin` never pushes; `refs/heads/maintenance/automations/*` only for a bump run's exact
  entry. A push outside the scope is refused whole.
- **The default branch's seatbelt** (`QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH`, default true, or
  a row in `repository_protection`) refuses updating or deleting HEAD's branch, unless
  `-o qits.release` and a fast-forward, or `-o qits.token=<QITS_REPOSITORIES_GIT_PUSH_TOKEN>` from a
  platform service client. Only that ref is refused; the rest of the push lands.
- **Every new commit's message has an accepted form** (`internal/refrules/messages.go`, the shared
  vectors in `internal/refrules/testdata`). A repository with no ref adopts its history unchecked.

### How the rules run

The HTTP handler decides the scope and the protected ref before git starts, and hands them to git in
the environment. git receive-pack runs the hooks in `core.hooksPath`, which are two-line scripts that
exec this same binary as `qits-githost-goservice hook <name>`:

- `pre-receive` refuses a push outside the scope, or with a malformed commit message;
- `update` refuses each ref the seatbelt refused (a pre-receive hook can only refuse a whole push);
- `post-receive` writes the refs that moved to the push's scratch directory.

The token never reaches git: the handler strips `Authorization` before it starts http-backend.

## Events

After a push, and after every ref move of a REST primitive, the service publishes `SCMPublishCommit`,
`SCMPublishTag`, `SCMDeleteBranch` and `SCMDeleteTag` with the Java githost's payloads, through
qits-eventstream-golib (its outbox keeps what qits-events could not take). `projectId` and
`repoName` are the address the push arrived on, left out on the id scheme. A push's
`X-Qits-Causation-Id` becomes each event's parent. The publisher is `qits-githost-goservice`
(`QITS_EVENTSTREAM_PUBLISHER` overrides it), so the sync task can tell the two githosts apart.

The events go out after git has answered the client, as the Java githost's post-receive did; a
crash in that moment loses them, and the sync's full reconcile (qits-3140) catches it.

## Configuration

| Variable | Meaning |
|---|---|
| `QITS_GITHOST_DATA_DIR` | The volume: `repositories/<id>.git` and `state/` (hooks, push scratch). Default `/data`. |
| `QITS_GITHOST_STORAGE_CLIENT` | Required. Default `<QITS_ENVIRONMENT or dev>-qits-projects`. |
| `QITS_GITHOST_SYNC_CLIENT` | Required. Default `<QITS_ENVIRONMENT or dev>-qits-maintenance`. Java: `qits.githost.sync-client`. |
| `QITS_GITHOST_CONTENT_READERS` | Roles also admitted to the id-addressed content reads. |
| `QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH`, `QITS_REPOSITORIES_GIT_PUSH_TOKEN` | The seatbelt. |
| `QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE` | The largest fetch negotiation body, default `64M`. |
| `QITS_GIT_AUTHOR_NAME`, `QITS_GIT_AUTHOR_EMAIL` | Who the REST primitives' commits and tags belong to. |
| `QITS_RESOURCE_DB_*`, `QITS_RESOURCE_EVENTSTREAM_*`, `QITS_RESOURCE_IDP_*` | The two databases and the idp client (`.config/qits/deployments.yml`). |
| `QITS_BOOTSTRAP_INGRESS_GIT_*` | The bootstrap ingress. |

## Memory

The cap in `.config/qits/deployments.yml` covers the Go process and every git process it starts.
git gets one pack thread and bounded caches per request (`internal/transport`). Measured on
2026-12-04, RSS of the service process plus its git processes, freshly pushed repositories (no
repack yet):

| Repository | Idle | Push | One clone | Three clones at once |
|---|---|---|---|---|
| qits-ci-service (82 MB of packs) | 17 MB | 57 MB | 65 MB | 159 MB |
| qits-landing-app (1.45 GB of packs, 15 MB blobs) | 17 MB | 77 MB | 193 MB | 525 MB |

Before the bounded caches, three landing-app clones took 4.2 GB. The cap is 768m: three parallel
clones of the largest repository (525 MB) fit with about 240 MB to spare.

## Building and tests

    go vet ./... && go test ./...

- The tests that need Postgres skip without `QITS_TEST_DATABASE_URL`:

      docker run -d --rm --name pg -e POSTGRES_PASSWORD=test -p 127.0.0.1:55432:5432 postgres:17-alpine
      QITS_TEST_DATABASE_URL='postgres://postgres:test@127.0.0.1:55432/postgres?sslmode=disable' go test ./...

- The tests run real `git` (CI: Debian bookworm's 2.39) against the real handler, with a fake idp
  that signs real tokens. A test package that pushes calls `testkit.Main` from its `TestMain`,
  because git runs the hooks as the test binary.
- Queries are SQL in `internal/store/queries`, Go generated by sqlc 1.31.1 (`sqlc generate`,
  committed); the schema is `migrations/V<NNNN>__<name>.sql`, applied at start. Never edit an applied
  migration.
- The pact verification links libpact_ffi (CGO); see qits-integrations-golib's README.
