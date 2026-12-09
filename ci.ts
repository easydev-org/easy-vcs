// easy-vcs — THE one orchestration file (TypeScript, easy-action-engine).
//
// The whole CI is defined HERE. `.github/workflows/ci.yml` hands this folder to gha-runner's
// `orchestrate.yml`, which runs this file via tsx; `runIfOrchestrated()` drives it through orchd when
// it is a real run. There is no matrix and no per-step YAML: each guest below is one task on its own
// runner, and each step is one shell command on that runner.
//
// The engine's child runner starts EMPTY (it checks out gha-runner, not this repo), so every guest
// starts with `core.checkout` to lay the source down, then runs its gate. cwd/env are inlined in the
// shell string (the orchd shell backend forwards neither), which is exactly how the old ci.py wrote
// its `shell=` bodies.
//
// What it checks (the same gates the old ci.py ran, now as guests):
//
//     vet    go vet ./...            (workspace root; spans every module)
//     test   go test ./...           (workspace root, sqlite only)
//     race   go test -race ./...      (the suite under the race detector; CGO_ENABLED=1)
//     bench  go test -bench ...       (storage/commit/concurrency benchmarks, reproducible)
//     build  go build ./...          (workspace root; CGO_ENABLED=0)
//     webui  npm ci && npm run build (the embedded Svelte UI, when webui/ changed)
//     pg     go test ./... against a docker-run Postgres (the whole suite on BOTH backends)
//     lfs    docker-run Garage (any S3-compatible), then the LFS/blob-store e2e against it
//     image  docker build the Dockerfile and push to ghcr (replaces the old build-image.sh)
//
// Presets (dispatch by name via the workflow's `targets`):
//
//     all        vet + test + race + build + webui + pg + lfs  (the default nightly / full check)
//     quick      vet + build                              (no tests: the push-race check)
//     db         test + pg                                (the backend-matrix check)
//     blob       test + lfs                               (the blob-store/LFS check)
//     bench      bench                                    (benchmarks only)
//     image      build + image                            (build & push the container image)
//     <guest>    a single guest, e.g. `test`
//
// The Go workspace has two modules (root engine + ./cli); `go vet|test|build ./...` at the workspace
// root covers both, so each guest runs there. CGO_ENABLED=0 because the binaries ship into containers
// and guests where a dynamically linked build fails on a missing interpreter.
import { plan, core, runIfOrchestrated } from "easy-action-engine";

const REPO = "easydev-org/easy-vcs";
const REF = "main";

// One guest = one task on one fresh runner. `checkout` first (the child is otherwise empty), then the
// gate. GO_ENV is inlined so every Go step builds the same way the Python ci.py did.
const GO_ENV = "export CGO_ENABLED=0";

const p = plan("easy-vcs")
  .guest("vet")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({ run: `${GO_ENV}\nset -euo pipefail\ngo vet ./...` }))

  .guest("test")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({ run: `${GO_ENV}\nset -euo pipefail\ngo test ./...` }))

  // The SAME suite under the race detector. `-race` needs cgo, so this guest overrides CGO_ENABLED=1.
  .guest("race")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({ run: `export CGO_ENABLED=1\nset -euo pipefail\ngo test -race ./...` }))

  // Benchmarks: print the table (a measurement, not an assertion; never fails the gate).
  .guest("bench")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({ run: `${GO_ENV}\nset -euo pipefail\ngo test ./store/ ./transfer/ ./revision/ -run '^$' -bench . -benchtime=200x -benchmem` }))

  .guest("build")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({ run: `${GO_ENV}\nset -euo pipefail\ngo build ./...` }))

  // The embedded Svelte UI. No-op when webui/ has no package.json.
  .guest("webui")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      // `cwd` is NOT forwarded by the orchd shell backend, so cd inside the script.
      .step(core.sh({
        run: [
          "set -euo pipefail",
          "cd webui",
          "if [ ! -f package.json ]; then echo 'no webui/package.json; nothing to build'; exit 0; fi",
          "if [ -f package-lock.json ]; then npm ci; else npm install; fi",
          "npm run build",
        ].join("\n"),
      }))

  // The SAME suite against a REAL Postgres (docker container), so every forBackends test runs on
  // postgres too. client_encoding=UTF8 is required by this pgx build.
  .guest("pg")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({
        run: [
          "set -euo pipefail",
          "export CGO_ENABLED=0",
          "cid=$(docker run -d --rm -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_PASSWORD=pg -p 55432:5432 postgres:16)",
          'cleanup() { docker stop "$cid" >/dev/null 2>&1 || true; }',
          "trap cleanup EXIT",
          "echo 'waiting for postgres...'",
          "for i in $(seq 1 60); do",
          '  if docker exec "$cid" pg_isready -U postgres >/dev/null 2>&1; then echo up; break; fi',
          "  sleep 1",
          "done",
          "export EASY_VCS_TEST_PG_DSN='postgres://postgres:pg@127.0.0.1:55432/postgres?sslmode=disable&client_encoding=UTF8'",
          "go test ./...",
        ].join("\n"),
      }))

  // LFS / S3 blob store: docker-run Garage (any S3-compatible), then the LFS e2e against it.
  .guest("lfs")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({
        run: [
          "set -euo pipefail",
          "export CGO_ENABLED=0",
          "name=garage-e2e-$$",
          'docker run -d --name "$name" -p 3900:3900 -p 3903:3903 dxflrs/garage:v1.0.1 >/dev/null',
          'cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }',
          "trap cleanup EXIT",
          'g() { docker exec "$name" /garage "$@"; }',
          "for i in $(seq 1 60); do g status >/dev/null 2>&1 && break; sleep 1; done",
          "node=$(g status | awk '/^[0-9a-f]{16} /{print $1; exit}')",
          'g layout assign -z dc1 -c 1G "$node" >/dev/null',
          "g layout apply --version 1 >/dev/null",
          "g bucket create easyvcs >/dev/null",
          "g key create easyvcs >/tmp/gkey || true",
          "g bucket allow --read --write --owner easyvcs --key easyvcs >/dev/null",
          "AK=$(g key info easyvcs | awk -F': ' '/Key ID/{print $2}' | head -1)",
          "SK=$(g key info --show-secret easyvcs | awk -F': ' '/Secret key/{print $2}' | head -1)",
          "export EASY_VCS_BLOB_BACKEND=s3 EASY_VCS_S3_ENDPOINT=http://127.0.0.1:3900 EASY_VCS_S3_BUCKET=easyvcs EASY_VCS_S3_REGION=garage EASY_VCS_S3_ACCESS_KEY=\"$AK\" EASY_VCS_S3_SECRET_KEY=\"$SK\" EASY_VCS_S3_PATH_STYLE=1 EASY_VCS_TEST_S3_ENDPOINT=http://127.0.0.1:3900",
          "go test ./e2e/ -run TestLFSGarageE2E -count=1 -v",
        ].join("\n"),
      }))

  // BUILD + PUSH THE SERVER IMAGE to GHCR. `platforms`/docker come from the runner. The token is
  // forwarded into the shell env by the orchd backend (GITHUB_TOKEN), exactly as the old image task
  // relied on; a missing token is a hard error rather than a silent no-push.
  .guest("image")
    .build()
      .step(core.checkout({ repo: REPO, ref: REF }))
      .step(core.sh({
        run: [
          "set -euo pipefail",
          "IMAGE_REF=ghcr.io/easydev-org/easy-vcs",
          "sha=$(git rev-parse --short HEAD 2>/dev/null || echo manual)",
          'tag="$IMAGE_REF:$sha"',
          'docker build --build-arg HTTP_PROXY="${HTTP_PROXY:-}" --build-arg HTTPS_PROXY="${HTTPS_PROXY:-}" -t "$tag" -t "$IMAGE_REF:latest" .',
          'if [ -z "${GITHUB_TOKEN:-}" ]; then echo "::error::no GITHUB_TOKEN in the job env; cannot push the image"; exit 1; fi',
          'echo "$GITHUB_TOKEN" | docker login ghcr.io -u "${GITHUB_ACTOR:-x}" --password-stdin',
          'docker push "$tag"',
          'docker push "$IMAGE_REF:latest"',
          'echo "pushed $tag and $IMAGE_REF:latest"',
        ].join("\n"),
      }))

  .preset("all", ["vet", "test", "race", "build", "webui", "pg", "lfs"])
  // `image` is deliberately NOT in `all`: it BUILDS+PUSHES an image, so it runs only on a real
  // push/dispatch (see ci.yml's `targets`), never on a PR.
  .preset("image", ["build", "image"])
  .preset("quick", ["vet", "build"])
  .preset("db", ["test", "pg"])
  .preset("blob", ["test", "lfs"])
  .preset("bench", ["bench"]);

export default p;

// Cap concurrent child runners so guests drain in waves rather than all at once (easy-action-engine
// issue #18: no cap spawned every guest simultaneously and queued past the ready timeout).
process.env.EAE_MAX_RUNNERS = process.env.EAE_MAX_RUNNERS || "4";

// Drive the plan when executed under the orchestrator (GHA_CONTROL set). No-op otherwise.
await runIfOrchestrated(p);
