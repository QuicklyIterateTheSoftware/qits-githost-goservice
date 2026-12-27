# AGENTS.md: qits-githost-goservice

The Go git host. README.md says what it does; this file is the rules for changing it.

## Build

    go vet ./... && go test ./...

No test skips: a test runs or fails. The Postgres tests start an embedded Postgres (pgtest, README.md
"Building and tests"); a test package that needs one calls `testkit.Main` from its `TestMain`. After editing `internal/store/queries/*.sql` or a migration, run `sqlc generate`
and `sqlc vet` and commit the generated code; CI fails on stale code.

## Rules

- **Repositories live only on disk.** No repository content in Postgres; the database is metadata.
- **git does the git.** Use the `git` CLI through `internal/gitrepo`; no go-git. CI runs git 2.39:
  use no newer feature.
- **The credential never reaches git.** Decide in the handler, hand the decision to the hooks in the
  environment (`internal/hooks`), strip `Authorization` before http-backend.
- **The storage scheme fails closed.** No storage client means no start (owner ruling): no open
  mode, no test or dev flag. Tests configure the client and sign tokens with the fake idp.
- **Behaviour follows the Java githost** (`qits-githost-service`): routes, status codes, refusals,
  event payloads. When it changes there, change it here.
- **Contracts are the library's.** Declare them in `.config/qits/release.yml` and call
  qits-integrations-golib `contracts` from `internal/contracts`; keep no contract logic here. A new
  outbound call needs a pact row or a library kit (`TestEveryCallHasAPact`); a new route needs its
  operation in `docs/openapi.yml` (`TestOpenAPI`) and, when a consumer reads it, a golden master.
- **Every ref move is announced**, whichever door moved it (push or REST primitive).
  Move it with `gitrepo.Repo.UpdateRef`: from there on the caller who leaves stops neither the move
  nor its event (qits-4822).
- **`refs/qits/` is this host's own** (qits-5025): kept commits of given-up branches. Nothing
  announces a ref there, no push moves one, and nothing deletes one.
- **An agent's push deletes no `ticket/…` or `epic/…` branch** (qits-5460,
  `internal/refrules/deletion.go`): it gives the branch up. A command deletes when its new commit is
  zeros, whatever it says the old one is.
- **A caller who leaves is no ERROR, and cuts no clean-up short** (qits-4800). Log why a request
  failed with `app.Deps.Fail` or `LogFailure`; what puts right a half-done request runs on
  `app.Cleanup`.
- Never edit an applied migration; add `V<next>__<name>.sql`. Then mark any new table in
  `internal/contracts/entitydocs_test.go` and rewrite the entity docs (`TestEntityDiagram`,
  `TestEntityExposure` with `QITS_GOLDEN_UPDATE=true`).
- The module path is `qits.<QITS_DOMAIN>/qits-githost-goservice`; the domain is never built into
  addresses, which come from the environment.
