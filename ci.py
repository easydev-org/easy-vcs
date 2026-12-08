#!/usr/bin/env python3
"""easy-vcs — THE one orchestration file.

The whole CI is defined HERE, in Python, using gharunner's Plan/Task/Job API. There is no matrix and no
per-step YAML: `.github/workflows/ci.yml` hands this folder to gha-runner's `orchestrate.yml`, which
spins the runners this file names (`Task(os=...)`) and runs the Jobs.

What it checks (the same gates the old `ci.yml` ran, now as Tasks):

    vet    go vet ./...            (workspace root; spans every module)
    test   go test ./...           (workspace root)
    build  go build ./...          (workspace root; CGO_ENABLED=0)
    webui  npm ci && npm run build (the embedded Svelte UI, when webui/ changed)

Presets (dispatch by name via the workflow's `targets`):

    all        vet + test + build + webui   (the default nightly / full check)
    quick      vet + build                  (no tests: the push-race check)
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
_INCLUDE = [
    "go.work", "go.work.sum",
    "go.mod", "go.sum",
    "*.go",
    "cmd/**/*.go", "cli/**/*.go", "server/**/*.go", "store/**/*.go",
    "object/**/*.go", "revision/**/*.go", "rr/**/*.go", "merge/**/*.go",
    "gitbridge/**/*.go", "gitserver/**/*.go", "mirror/**/*.go", "transfer/**/*.go",
    "encoding/**/*.go", "ignore/**/*.go", "syncproto/**/*.go",
    "cli/go.mod", "cli/go.sum",
    "webui/package.json", "webui/package-lock.json", "webui/*.js", "webui/*.ts",
    "webui/src/**", "webui/public/**", "webui/index.html",
    "webui/*.config.*", "webui/*.json", "webui/svelte.config.js", "webui/vite.config.*",
]


def _workspace() -> Workspace:
    return Workspace.from_dir(
        ".",
        include=_INCLUDE,
        exclude=["**/.git/**", "**/node_modules/**", "webui/dist/**", "**/__pycache__/**"],
    )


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

    return [vet, test, build, webui]


def build_plan() -> Plan:
    plan = Plan()
    for t in tasks():
        plan.add(t)
    plan.preset("all", ["vet", "test", "build", "webui"])
    plan.preset("quick", ["vet", "build"])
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
