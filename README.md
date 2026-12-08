# easy-vcs

开发规范见 [DEVELOP.md](DEVELOP.md)。

A Change-Native version control engine for the **VM-first platform**: the successor to
[easyvcs](https://github.com/easydev-org/easyvcs). The data model is inherited unchanged — it was the
part that was right and had nothing to do with Kubernetes. The deployment target is not: this runs as a
plain server on a host or inside a VM, with no cluster assumptions.

- **CI runs in a dedicated build VM**, not a BuildKit pod. easy-vcs does not run CI itself; it emits
  HMAC-signed webhooks (`rr.opened` / `rr.synced` / `rr.merged` / `tag.created`) and
  [easy-orchestrator](https://github.com/easydev-org/easy-orchestrator) turns an event into a build VM.
- **Multi-replica load balancing is built in**: run several easy-vcs replicas against one Postgres and
  the server serialises per-repo writes with advisory locks (see "Horizontal scaling" below). SQLite is
  the single-host default.

See also: [easy-registry](https://github.com/easydev-org/easy-registry) (VM images / toolchains),
[easy-orchestrator](https://github.com/easydev-org/easy-orchestrator) (the VMs).

A Change-Native version control engine, extracted from EasyLab as a standalone,
dependency-light Go module.

## CI

The gate includes `go test -race ./...` (a data race is a latent corruption bug) and a
reproducible benchmark task. Current measured numbers and how to reproduce them:
[docs/benchmarks.md](docs/benchmarks.md).

The whole pipeline is Python, not YAML. `ci.py` defines the gates as gharunner Tasks —
`vet` / `test` / `build` / `webui` / `pg` (the suite against a docker Postgres) / `lfs`
(blob-store e2e against a docker Garage) / `image` (build + push the container image).
`.github/workflows/ci.yml` just calls gha-runner's `orchestrate.yml`. Dispatch a subset with
`targets`: `all` (everything but `image`), `image` (build + image), `quick` (`vet` + `build`),
`db`, `blob`, or a single task name. On a push to `main` the workflow runs `all,image`; PRs run
`all` only (no push).

## Concept

`Change` (a logical modification) is the first-class entity with a stable id
(`change_id` / `revision_id`) that **never** changes, no matter how often it is
rebased, squashed, or amended. The content version (`Snapshot`) is
content-addressed and mutable via rewrite. Refs are branches (mutable)
and tags (immutable).

- `Snapshots` are content-addressed graph nodes (`sha` derived from parents +
  tree + description + author). Rebasing changes the `sha` but never the
  `change_id`.
- `Tree` / `blob` / `conflict` (first-class conflict objects) / `symlink` make up the object
  model, with 3-way tree merges. A tree entry records the executable bit (mode);
  accepts symlinks and executable files, and preserves both through git import/export
- Storage is a single central SQL database (default `~/.easy-vcs/easy-vcs.db`).
  `store.OpenDriver` selects the dialect: SQLite (default, pure Go), Postgres,
  or MySQL/MariaDB, all over one GORM-backed `RepoStore` interface. Small object
  content (tree/blob/conflict) lives in the DB; **large blobs and Git LFS objects
  can be offloaded to any S3-compatible store** (see "Blob store / Git LFS").

## Blob store / Git LFS

By default every object is inline in SQL. Configure an external blob store to
keep large blobs — and to serve **stock `git lfs` clients** — out of the database.
The backend talks the plain S3 API, so **any S3-compatible service works**
(AWS S3, Garage, MinIO, Ceph RGW, ...), or use the local file CAS:

```sh
# any S3-compatible endpoint (Garage example)
EASY_VCS_BLOB_BACKEND=s3 \
EASY_VCS_S3_ENDPOINT=http://garage:3900 \
EASY_VCS_S3_BUCKET=easy-vcs EASY_VCS_S3_REGION=garage \
EASY_VCS_S3_ACCESS_KEY=... EASY_VCS_S3_SECRET_KEY=... \
EASY_VCS_S3_PATH_STYLE=1 \
EASY_VCS_BLOB_THRESHOLD=1048576 \        # offload blobs > 1 MiB (bytes; 0 = all inline)
  easy-vcs-server -addr :8996
```

- `EASY_VCS_BLOB_BACKEND=file` (with `EASY_VCS_BLOB_DIR`) uses the local CAS.
- Unset `EASY_VCS_BLOB_BACKEND` keeps everything inline (the historical behaviour).
- LFS endpoints: `POST /api/v1/namespaces/{ns}/info/lfs/objects/batch` plus
  `GET|PUT /api/v1/namespaces/{ns}/lfs/objects/{oid}` (oid = sha256). When no blob
  store is configured they answer `501`, so a plain deployment does not advertise LFS.
- The store offloads a blob above the threshold under its **sha256** — the same id
  Git LFS uses — so an LFS object and an offloaded blob share one storage key when equal.

## Horizontal scaling (HA) on Postgres

SQLite is a single-file DB: **run exactly one server instance** against it. To
run **multiple replicas**, use Postgres — the server then coordinates across
replicas with Postgres **advisory locks**:

```sh
EASY_VCS_DB_DRIVER=postgres \
EASY_VCS_DB_DSN='postgresql://user:pass@host:5432/easyvcs' \
EASY_VCS_ADMIN_TOKEN=... EASY_VCS_SECRET_KEY=... \
  easy-vcs-server -addr :8996
```

What is made replica-safe on Postgres (and remains in-process on SQLite):

- **Per-repository write lock** — `withRepoLock` (push / RR merge / commit /
  branch-sync) takes a Postgres **session advisory lock** keyed by repo id, held
  on a dedicated connection, so two replicas serialise writes to the *same*
  repository while unrelated repositories proceed in parallel. A crashed holder's
  lock is released automatically when its connection drops.
- **Schema migration** — a **migration advisory lock** serialises `AutoMigrate`
  across replicas, so several replicas booting at once against a fresh DB do not
  race their DDL (which otherwise fails with `duplicate key value violates unique
  constraint pg_class_relname_nsp_index`).
- **Push-mirror scheduler** — **leader-elected**: only one replica runs it, so a
  mirror is pushed exactly once. Control it with `EASY_VCS_MIRROR_SCHEDULER`:
  - `leader` (default on Postgres) — only the leader schedules; a standby takes
    over if the leader dies.
  - `always` (default on SQLite) — every instance schedules (single-instance).
  - `off` — nobody schedules.

Operational env: `EASY_VCS_MIRROR_INTERVAL` (seconds; unset 5m, `<=0` disables),
`EASY_VCS_MIRROR_TIMEOUT` (seconds; unset 2m).

Notes / limits:

- The in-process locks are **per-repository**; a repository's history is still
  linear (one writer at a time), which is the intended VCS semantics.
- `EASY_VCS_SECRET_KEY` must be **the same** on every replica (it decrypts stored
  mirror tokens); a differing key makes those rows unreadable.
- MySQL/MariaDB is supported for the store but has **no cross-replica lock wiring
  yet** — run it single-instance (as with SQLite).

## Packages

- `object` — content-addressed primitives (`blob`, `tree`, `conflict`) and ids
- `store` — the persistence boundary (`RepoStore` interface over GORM;
  switchable sqlite/postgres/mysql, plus `CentralStore`/`Repo`). Object content
  lives in the DB (no .git object storage).
- `revision` — the semantic layer (commit / amend / rebase / squash / merge /
  resolve / drop / revert / diff), stable-id rules live here
- `merge` — 3-way tree merge producing first-class conflicts (path-aware;
  see `docs/conflict-model.md`)
- `transfer` — serialization / bundling (codecs, deltas)
- `gitbridge` — Git interoperability (go-git; exports/imports revisions as Git
  commits, no .git storage on the easyvcs side). `ImportBranch` takes a
  `Depth` (0 = full history, 1 = tip-only snapshot) and is single-branch.
- `server` — the authoritative server library (`server.New`/`Handler`): the
  smart protocol (advertise/fetch/push), the hosting REST surface (identity,
  orgs/repos, refs, browse) and Revision Requests, all under `/api/v1`
  (see `docs/api.md`); reusable by downstream
- `rr` — Revision Requests (the collaboration unit; see `docs/collaboration.md`)
- `mirror` — push/pull mirroring to/from an external git server, **go-git only
  (no `git` binary)**: push force-exports a branch's tree; pull reads an
  external branch (`Depth` 0 = full, 1 = snapshot).
- `gitserver` — exposes a repository over the git **smart HTTP** protocol
  (**read-only**: clone/fetch via `git-upload-pack`), so a standard `git clone`
  and package managers that treat a git repo as a package (go modules with
  `GOPROXY=direct`, npm/pip/cargo/composer git deps) can use easyvcs directly.
  Objects are built on the fly into memory (easyvcs still stores no `.git`).
- `encoding` / `ignore` — supporting layers

## CLI

```
easyvcs init [DIR]
easyvcs commit [--new] [DIR]
easyvcs amend [DIR]
easyvcs log / show / diff / checkout
easyvcs rebase <revision> --onto <sha>
easyvcs branch <name> <revision>     (branch; derives an independent revision)
easyvcs tag <name> <revision>        (immutable)
easyvcs refs / rev <expr>
easyvcs resolve / squash / message
easyvcs export / import
easyvcs remote add/remove; fetch / pull / push <remote>
easyvcs request create --from <dir> --into <ns/name>@<branch> --title <t>
easyvcs request list / show / diff / update / merge <iid>
easyvcs git-pull <git-url> [branch] [--token][--ssh-key][--passphrase]
easyvcs git-push <git-url> [branch] [--token][--ssh-key][--passphrase]
```

Server endpoints (all under `/api/v1`) are documented in `docs/api.md`.

### Clone a repository with plain git

```
git clone http://<user>:<token>@<server>/api/v1/namespaces/{ns}
```

Read-only (`git-upload-pack`); there is no `git push` (writes go through the
easyvcs API / Revision Requests). Because the clone URL is a normal git remote,
a repository can be consumed as a **package**: e.g. a Go module
(`GOPROXY=direct`), `npm i git+http://<user>:<token>@<server>/api/v1/namespaces/{ns}#<tag>`,
`pip install git+http://...`, Cargo `git = "..."`, Composer, etc.

**Monorepo: every subdirectory is its own git endpoint.** Append the subdir to
the clone URL and that subtree is served as an independent repository (its own
history = the commits that touch that path), so each subdir can be a package:

```
git clone http://<user>:<token>@<server>/api/v1/namespaces/{ns}/<subdir>
npm i git+http://<user>:<token>@<server>/api/v1/namespaces/{ns}/<subdir>.git
```

## Build

```
CGO_ENABLED=0 go build -o easyvcs ./cli        # the CLI is its own module
CGO_ENABLED=0 go build -o easy-vcs-server ./cmd/server
```

## Build & deploy the server image

`Dockerfile` builds `easy-vcs-server` (a single Go module, `CGO_ENABLED=0`, SQLite
by default; the web UI is built in a `node:22-slim` stage and embedded). **The image
is built and pushed by CI**, not by a standalone script: `ci.py`'s `image` task runs
`docker build` on a plain GitHub runner and pushes to GHCR with the workflow's
`GITHUB_TOKEN` — no cluster buildkitd, no skopeo, no local Docker daemon.

```
# on push to main, or manually: Actions -> ci -> Run workflow -> targets=image
docker build -t ghcr.io/easydev-org/easy-vcs:$(git rev-parse --short HEAD) .   # what CI runs
# -> ghcr.io/easydev-org/easy-vcs:<sha> and :latest
```

The `image` preset is `build` + `image`; the PR gate (`all`) does not push.
Base images default to Docker Hub (`golang:1.26-alpine`, `node:22-slim`,
`alpine:3.24`); pass `--build-arg REGISTRY=<mirror>/` to use a mirror.

Deployment lives in the org's deployment repo (Helm chart): it deploys
`ghcr.io/easydev-org/easy-vcs` together with the registry and orchestrator. Point
clients at this Service via
`EASY_VCS_URL=http://easy-vcs-server.<namespace>.svc.cluster.local:80`.

## Propose without a branch (`POST /snapshot`)

A Revision Request's source is a **snapshot**, not a branch, so a change does
not need a branch to be proposed. `POST /api/v1/namespaces/{ns}/snapshot`
builds a revision + snapshot from a **file-op set** and **moves no ref**
(`requirePropose`; developer and above, so owner/maintainer are included too):

```jsonc
{ "message": "propose from sandbox",
  "author": {"name":"alice","email":"a@x","session":"org:repo:branch"}, // optional
  "parents": ["<base snapshot sha>"],   // the tree baseline; omit = empty tree
  "files": [ {"path":"a.txt","operation":"create","content":"…"},
             {"path":"b.bin","operation":"update","content_bytes":"<base64>"},
             {"path":"c.txt","operation":"delete"} ] }
// -> {"ok":true,"revision_id":"…","snapshot":"…"}
```

Then open the request with `POST /api/v1/namespaces/{ns}/rr
{"source_snapshot":"<snapshot>","target_branch":"main"}`. **Set `parents` to the
snapshot the working copy was based on** (and send the full create/update/delete
diff): with an omitted `parents` (the empty tree) a merge would treat every file
you did not list as deleted.

The server's config env (`EASY_VCS_DB_DRIVER`/`EASY_VCS_DB_DSN`, `EASY_VCS_HOME`,
`EASY_VCS_ADMIN_TOKEN`, `EASY_VCS_SECRET_KEY`, …) is documented in
`cmd/server/main.go`; the endpoint contract is in `docs/api.md`.

## Module

`github.com/easydev-org/easy-vcs`. The engine is consumed as a library by
[easy-orchestrator](https://github.com/easydev-org/easy-orchestrator) and
[easy-registry](https://github.com/easydev-org/easy-registry). Licensed under MIT (see LICENSE).
