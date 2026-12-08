# easy-vcs

A Change-Native version control engine, rebuilt for the VM-first platform.

This is the successor to [`easyvcs`](https://github.com/easydev-org/easyvcs). The **data model carries
over unchanged** — it was the part that was right and had nothing to do with Kubernetes. What is new is
everything around it: this generation is designed to run as a plain server (on a host or inside a VM),
with no cluster assumptions, and to be the source of truth that drives the rest of the platform.

## Concept (unchanged from easyvcs)

`Change` (a logical modification) is the first-class entity with a stable id (`change_id` /
`revision_id`) that **never** changes, no matter how often it is rebased, squashed, or amended. The
content version (`Snapshot`) is content-addressed and mutable via rewrite. Refs are branches (mutable)
and tags (immutable).

- `Snapshot`s are content-addressed graph nodes (`sha` = parents + tree + description + author).
  Rebasing changes the `sha` but never the `change_id`.
- `Tree` / `blob` / `conflict` (first-class conflict objects) make up the object model, with 3-way
  tree merges.
- Storage is a single central SQL database (default `~/.easy-vcs/easy-vcs.db`). `store.OpenDriver`
  selects the dialect: SQLite (default, pure Go), Postgres, or MySQL/MariaDB, all over one
  GORM-backed `RepoStore` interface. Object content lives in the DB too (no `.git` object store).

## What changed in this generation

| | easyvcs | **easy-vcs** |
|---|---|---|
| Deployment target | cluster / multi-replica first | **single host or a VM, no k8s** |
| Runs alongside | easyblobs + easyops in a platform gateway | the VM platform: `easy-orchestrator` + `easy-registry` |
| CI | `.easydev-ci.yml` executed on easyops (BuildKit) | CI runs in a **dedicated build VM** provisioned by `easy-orchestrator` |
| Identity | one token authority shared with easyops | one token authority shared with `easy-orchestrator` and `easy-registry` |

The HA-on-Postgres story (advisory locks for multiple replicas) is kept, but it is now optional rather
than the default posture: the default is one server against SQLite, because the platform itself is a
single host until multi-node is in scope.

## Why a rewrite rather than a rename

The engine was correct; the deployment was not. `easyvcs` was born inside a Kubernetes platform where
`easyops` (the K8s + BuildKit backend) was assumed to exist. That assumption is gone: the platform is
**a host full of VMs**, and a build is **a dedicated build VM**, not a `buildkitd` pod. Moving the
engine to a new repository makes the boundary explicit and lets the old one be frozen.

## Status

Scaffold. The `Change`/`Snapshot`/`Tree`/`blob`/`conflict` model and the SQL-backed store are carried
over from `easyvcs`; the VM-platform integration (CI hooks that ask `easy-orchestrator` for a build VM)
is being brought up here.

## Related

- [`easy-registry`](https://github.com/easydev-org/easy-registry) — the package/OCI store the platform
  pulls VM images and toolchains from.
- [`easy-orchestrator`](https://github.com/easydev-org/easy-orchestrator) — provisions and drives the
  VMs (build VMs included) on the host.
