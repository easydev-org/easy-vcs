#!/usr/bin/env python3
"""easy-vcs — THE one orchestration file.

The whole CI is defined HERE, in Python, using gharunner's Plan/Task/Job API. There is no matrix and no
per-step YAML: `.github/workflows/ci.yml` hands this folder to gha-runner's `orchestrate.yml`, which
spins the runners this file names (`Task(os=...)`) and runs the Jobs.

What it checks (the same gates the old `ci.yml` ran, now as Tasks):

    vet    go vet ./...            (workspace root; spans every module)
    test   go test ./...           (workspace root, sqlite only)
    race   go test -race ./...      (the suite under the race detector; CGO_ENABLED=1)
    bench  go test -bench ...       (storage/commit/concurrency benchmarks, reproducible)
    build  go build ./...          (workspace root; CGO_ENABLED=0)
    webui  npm ci && npm run build (the embedded Svelte UI, when webui/ changed)
    pg     go test ./... against a docker-run Postgres (the whole suite on BOTH backends)
    lfs    docker-run Garage (any S3-compatible), then the LFS/blob-store e2e against it
    image  docker build the Dockerfile and push to ghcr (replaces the old build-image.sh)

Presets (dispatch by name via the workflow's `targets`):

    all        vet + test + race + build + webui + pg + lfs  (the default nightly / full check)
    quick      vet + build                              (no tests: the push-race check)
    db         test + pg                                (the backend-matrix check)
    blob       test + lfs                               (the blob-store/LFS check)
    bench      bench                                    (benchmarks only)
    image      build + image                            (build & push the container image)
    <task>     a single Task, e.g. `test`

The Go workspace has two modules (root engine + ./cli); `go vet|test|build ./...` at the workspace root
covers both, so each Task runs there. CGO_ENABLED=0 because the binaries ship into containers and
guests where a dynamically linked build fails on a missing interpreter.
"""
from __future__ import annotations

import asyncio
import os

from gharunner import AsyncOrchestrator, Workspace
from gharunner.plan import Job, Plan, Task

# The source folder shipped to each child runner. A child is a bare runner (it checks out gha-runner,
# not this repo), so the Task uploads what the job needs. We send the whole tree minus VCS/build junk.

# What every Task excludes from the upload: VCS metadata, dependency/build output, and
# big binaries. A single >16 MiB file exceeds the relay frame cap, so a committed CLI
# binary or a dist tarball must never be shipped.
_IMAGE_EXCLUDE = ["**/.git/**", "**/node_modules/**", "webui/dist/**", "**/__pycache__/**",
                  "**/*.db", "**/*.tar", "cli/cli", "dist/**"]


def _workspace() -> Workspace:
    # Everything the Go tests/build need: the WHOLE tree minus VCS/build junk. A
    # curated include list kept missing files (e.g. the go:embed placeholder
    # server/ui/dist/.gitkeep, or a new package), so the gate runs against the full
    # source. The only thing excluded is what must never cross the relay: .git,
    # node_modules, build output, and big binaries.
    return Workspace.from_dir(".", include=["**/*"], exclude=_IMAGE_EXCLUDE)


def _go_env() -> dict[str, str]:
    return {"CGO_ENABLED": "0"}


def tasks() -> list[Task]:
    ws = _workspace()

    vet = Task(
        name="vet",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="go-vet", kind="shell", env=_go_env(),
                shell="set -euo pipefail\ngo vet ./..."),
        ),
    )

    test = Task(
        name="test",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="go-test", kind="shell", env=_go_env(), timeout=1800,
                shell="set -euo pipefail\ngo test ./..."),
        ),
    )

    # The SAME suite under the race detector. `-race` needs cgo (CGO_ENABLED=1, a C
    # toolchain on the runner), so it is a separate task from the CGO_ENABLED=0 gate.
    # A data race is a latent corruption bug, which is exactly what "industrial" has
    # to rule out; this is the cheapest, highest-value gate to add.
    race = Task(
        name="race",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="go-test-race", kind="shell", env={"CGO_ENABLED": "1"}, timeout=3600,
                shell="set -euo pipefail\ngo test -race ./..."),
        ),
    )

    # Benchmarks: run the storage/commit/concurrency benchmarks and print the table.
    # This does not fail the build (a benchmark is a measurement, not an assertion) —
    # it exists so the numbers in docs/benchmarks.md can be reproduced from CI.
    bench = Task(
        name="bench",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="go-bench", kind="shell", env=_go_env(), timeout=2400,
                shell=(
                    "set -euo pipefail\n"
                    "go test ./store/ ./transfer/ ./revision/ -run '^$' "
                    "-bench . -benchtime=200x -benchmem\n"
                )),
        ),
    )

    build = Task(
        name="build",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="go-build", kind="shell", env=_go_env(),
                shell="set -euo pipefail\ngo build ./..."),
        ),
    )

    # The embedded Svelte UI. Only built when webui/ is present; `npm ci` needs the lockfile.
    webui = Task(
        name="webui",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="npm-build", kind="shell", cwd="webui", timeout=1200,
                shell=(
                    "set -euo pipefail\n"
                    "if [ ! -f package.json ]; then echo 'no webui/package.json; nothing to build'; exit 0; fi\n"
                    "if [ -f package-lock.json ]; then npm ci; else npm install; fi\n"
                    "npm run build\n"
                )),
        ),
    )

    # The SAME test suite, but against a REAL Postgres: `go test ./...` with EASY_VCS_TEST_PG_DSN set,
    # so every forBackends test (store semantics + stability + the e2e HTTP/git flows) runs on postgres
    # too, not just sqlite. Postgres is a throwaway docker container on the runner. client_encoding=UTF8
    # is required by this pgx + PG build (learned by running against PG 18).
    pg = Task(
        name="pg",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="pg-test", kind="shell", timeout=2400,
                shell=(
                    "set -euo pipefail\n"
                    "export CGO_ENABLED=0\n"
                    "cid=$(docker run -d --rm -e POSTGRES_HOST_AUTH_METHOD=trust "
                    "-e POSTGRES_PASSWORD=pg -p 55432:5432 postgres:16)\n"
                    "cleanup() { docker stop \"$cid\" >/dev/null 2>&1 || true; }\n"
                    "trap cleanup EXIT\n"
                    "echo 'waiting for postgres...'\n"
                    "for i in $(seq 1 60); do\n"
                    "  if docker exec \"$cid\" pg_isready -U postgres >/dev/null 2>&1; then echo up; break; fi\n"
                    "  sleep 1\n"
                    "done\n"
                    "export EASY_VCS_TEST_PG_DSN='postgres://postgres:pg@127.0.0.1:55432/postgres?sslmode=disable&client_encoding=UTF8'\n"
                    "go test ./...\n"
                )),
        ),
    )

    # LFS / S3 blob store: docker-run GARAGE (any S3-compatible service stands in
    # here), create a bucket + key, then run the LFS e2e. This proves the blob
    # store works against a real S3 endpoint, not a mock: batch negotiate, PUT,
    # GET, and a large-blob offload round-trip all go through Garage.
    lfs = Task(
        name="lfs",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="lfs-garage", kind="shell", timeout=1800,
                shell=(
                    "set -euo pipefail\n"
                    "export CGO_ENABLED=0\n"
                    "name=garage-e2e-$$\n"
                    "docker run -d --name \"$name\" -p 3900:3900 -p 3903:3903 "
                    "dxflrs/garage:v1.0.1 >/dev/null\n"
                    "cleanup() { docker rm -f \"$name\" >/dev/null 2>&1 || true; }\n"
                    "trap cleanup EXIT\n"
                    "# Garage's default image has no layout/bucket; set them up via its CLI.\n"
                    "g() { docker exec \"$name\" /garage \"$@\"; }\n"
                    "for i in $(seq 1 60); do g status >/dev/null 2>&1 && break; sleep 1; done\n"
                    "node=$(g status | awk '/^[0-9a-f]{16} /{print $1; exit}')\n"
                    "g layout assign -z dc1 -c 1G \"$node\" >/dev/null\n"
                    "g layout apply --version 1 >/dev/null\n"
                    "g bucket create easyvcs >/dev/null\n"
                    "g key create easyvcs >/tmp/gkey || true\n"
                    "g bucket allow --read --write --owner easyvcs --key easyvcs >/dev/null\n"
                    "AK=$(g key info easyvcs | awk -F': ' '/Key ID/{print $2}' | head -1)\n"
                    "SK=$(g key info --show-secret easyvcs | awk -F': ' '/Secret key/{print $2}' | head -1)\n"
                    "export EASY_VCS_BLOB_BACKEND=s3 EASY_VCS_S3_ENDPOINT=http://127.0.0.1:3900 "
                    "EASY_VCS_S3_BUCKET=easyvcs EASY_VCS_S3_REGION=garage "
                    "EASY_VCS_S3_ACCESS_KEY=\"$AK\" EASY_VCS_S3_SECRET_KEY=\"$SK\" "
                    "EASY_VCS_S3_PATH_STYLE=1 EASY_VCS_TEST_S3_ENDPOINT=http://127.0.0.1:3900\n"
                    "go test ./e2e/ -run TestLFSGarageE2E -count=1 -v\n"
                )),
        ),
    )

    # BUILD + PUSH THE SERVER IMAGE. This replaces the old standalone
    # build-image.sh (cluster buildkitd + skopeo). Runs `docker build` on the
    # runner and pushes to GHCR with the workflow's GITHUB_TOKEN (packages:write).
    # No build VM, no cluster registry: the plain Dockerfile, public base images.
    # Only meaningful on a real push to main (or a manual dispatch); it is skipped
    # on pull requests (no push rights / not wanted).
    image_ref = "ghcr.io/easydev-org/easy-vcs"
    # The token lives in THIS (orchestrate's) Python process env, NOT the child's. Put
    # it in the Job's env so orchd forwards it to the child agent - that is how a job
    # gets a usable GITHUB_TOKEN (same pattern easy-vm uses). Without it the push
    # silently no-ops, which is exactly the false-green this fixes.
    tok = os.environ.get("GITHUB_TOKEN", "")
    actor = os.environ.get("GITHUB_ACTOR", "github-actions")
    image = Task(
        name="image",
        os="ubuntu-latest",
        upload=ws,
        jobs=(
            Job(name="docker-build-push", kind="shell", timeout=2400,
                env={"IMAGE_REF": image_ref, "GITHUB_TOKEN": tok, "GH_TOKEN": tok,
                     "GH_ACTOR": actor},
                shell=(
                    "set -euo pipefail\n"
                    "sha=$(git rev-parse --short HEAD 2>/dev/null || echo manual)\n"
                    "tag=\"$IMAGE_REF:$sha\"\n"
                    # Pass a proxy through if the runner has one (empty is fine: GH
                    # runners reach Docker Hub + npmjs directly).
                    "docker build "
                    "--build-arg HTTP_PROXY=\"${HTTP_PROXY:-}\" "
                    "--build-arg HTTPS_PROXY=\"${HTTPS_PROXY:-}\" "
                    "-t \"$tag\" -t \"$IMAGE_REF:latest\" .\n"
                    # Push REQUIRES a token. A missing token is a hard error, not a
                    # silent "built but not pushed" (which used to pass as ok).
                    "if [ -z \"${GITHUB_TOKEN:-}\" ]; then\n"
                    "  echo '::error::no GITHUB_TOKEN in the job env; cannot push the image'\n"
                    "  exit 1\n"
                    "fi\n"
                    "echo \"$GITHUB_TOKEN\" | docker login ghcr.io -u \"${GH_ACTOR:-x}\" --password-stdin\n"
                    "docker push \"$tag\"\n"
                    "docker push \"$IMAGE_REF:latest\"\n"
                    "echo \"pushed $tag and $IMAGE_REF:latest\"\n"
                )),
        ),
    )

    return [vet, test, race, bench, build, webui, pg, lfs, image]


def build_plan() -> Plan:
    plan = Plan()
    for t in tasks():
        plan.add(t)
    plan.preset("all", ["vet", "test", "race", "build", "webui", "pg", "lfs"])
    # `image` is deliberately NOT in `all`: it BUILDS+PUSHES a container image, so
    # it runs only on a real push/dispatch (see ci.yml's `targets`), never on a PR.
    plan.preset("image", ["build", "image"])
    plan.preset("quick", ["vet", "build"])
    plan.preset("db", ["test", "pg"])
    plan.preset("blob", ["test", "lfs"])
    plan.preset("bench", ["bench"])
    return plan


async def main() -> int:
    plan = build_plan()
    print("tasks:", [t.name for t in tasks()], "| presets:", sorted(plan.presets))
    async with AsyncOrchestrator.from_env() as o:      # GHA_CONTROL is set by orchestrate.yml
        results = await plan.run(o)                    # targets from GHA_TARGETS (all | preset | task)
    ok = True
    for name, tr in results.items():
        state = "SKIPPED" if tr.skipped else ("ok" if tr.ok else "FAILED")
        print(f"  {name:16s} {state} {tr.error[:80]}")
        ok = ok and tr.ok
        if not tr.ok and not tr.skipped:
            for jn, jr in tr.jobs.items():
                if jr.ok:
                    continue
                print(f"    --- {jn} (error={jr.error!r}, exit={getattr(jr.result, 'exit', None)}) ---")
                out = jr.result.output if jr.result else []
                for ln in out[-40:]:
                    print("      " + ln)
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))
