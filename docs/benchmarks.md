# Benchmarks

Measured numbers for the storage / commit path, so performance claims are **reproducible**, not
asserted. These are NOT a capacity plan — read "What this does not prove" at the bottom before
quoting any number.

## How to reproduce

```sh
# sqlite (default backend) — storage + commit + concurrency
CGO_ENABLED=0 go test ./store/ -run '^$' \
  -bench 'BenchmarkCommit$|BenchmarkConcurrentDistinctNS|BenchmarkConcurrentSameNS|BenchmarkRevisionsTouching|BenchmarkListRevisions' \
  -benchtime=300x -benchmem

# postgres — start a throwaway PG, point the DSN at it
export EASY_VCS_TEST_PG_DSN='postgres://postgres@127.0.0.1:55440/postgres?sslmode=disable&client_encoding=UTF8'
CGO_ENABLED=0 go test ./store/ -run '^$' \
  -bench 'BenchmarkPGCommitSyncIndex|BenchmarkPGConcurrentDistinctNS|BenchmarkPGConcurrentSameNS' \
  -benchtime=100x -benchmem
```

Or run the `bench` task in CI (`ci.py`, preset `bench` / `targets=bench`), which runs the same set.

## Results (single machine, sqlite, `-benchtime=300x`)

| benchmark | ns/op | B/op | allocs/op | what it measures |
|---|---:|---:|---:|---|
| `BenchmarkConcurrentDistinctNS` | 1,476,647 | 61,892 | 502 | 8 goroutines committing to DIFFERENT namespaces |
| `BenchmarkConcurrentSameNS` | 1,443,089 | 60,941 | 484 | 8 goroutines committing to the SAME namespace/repo |
| `BenchmarkCommit` | 2,014,846 | 62,023 | 500 | one full commit (write blob+tree+snapshot+revision) |
| `BenchmarkRevisionsTouching` | 38,511 | 4,277 | 56 | path-index query (sub-repo history) |
| `BenchmarkListRevisions` | 9,031,561 | 2,291,020 | 56,075 | listing a repo's revisions |

## Results (single machine, PostgreSQL 18, `-benchtime=100x`)

| benchmark | ns/op | B/op | allocs/op | what it measures |
|---|---:|---:|---:|---|
| `BenchmarkPGConcurrentDistinctNS` | 350,892 | 78,437 | 526 | 8 goroutines, distinct namespaces |
| `BenchmarkPGConcurrentSameNS` | 809,005 | 60,415 | 476 | 8 goroutines, same namespace (advisory-lock serialized) |
| `BenchmarkPGCommitSyncIndex` | 1,021,115 | 63,996 | 512 | one commit, synchronous path index |

Reading these: a commit is **~1.4–2.0 ms on sqlite** and **~1.0 ms on PG** in this environment. The
same-namespace concurrent case is *not* dramatically slower than distinct-namespace on sqlite; on PG it
is slower because same-repo writes take the **per-repository advisory lock** (correct: it serializes
writers to one history). That is the expected, safe shape.

## What this does NOT prove

- **One machine, small repos.** These loop over fresh objects; they do not model a 1M-object / GB-scale
  repository, a cold disk, or memory pressure. A real capacity number needs a large-repo dataset.
- **`ns/op` is per-operation at the store layer**, not end-to-end HTTP throughput (TLS, auth, bundle
  encode/decode, relay). A server-level load test (many clients cloning/pushing) is separate work.
- **No p99 / tail latency.** `testing.B` reports a mean. Industrial use needs percentiles under load.

## The `-race` gate

`go test -race ./...` runs green (CI task `race`, `CGO_ENABLED=1`). A data race is a latent
corruption bug; this gate rules the current test suite's code paths out. It is not a proof of
absence of races, but it is the standard, cheap bar.
