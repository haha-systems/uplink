# Uplink performance

Measured on macOS arm64 with an Apple A18 Pro, Go 1.27.1, and `GOMAXPROCS=4`. The baseline ran before implementation changes at commit `4a0f304`. The comparison uses the median of five runs per workload, with a minimum of 250 ms per run. A separate run on the same baseline collected end-to-end concurrent request latency. Fixtures are synthetic and run on the local filesystem.

| Workload | ms/op, before → after | Ops/s, before → after | KiB allocated/op, before → after | Allocations/op, before → after |
| --- | ---: | ---: | ---: | ---: |
| Literal search, prior default | 170.666 → 2.732 | 5.9 → 366.0 | 5,857.1 → 2,919.7 | 3,077 → 696 |
| Literal search, prior native fallback | 4.543 → 2.732 | 220.1 → 366.0 | 9,700.8 → 2,919.7 | 1,376 → 696 |
| Large file, many lines | 0.600 → 0.180 | 1,667.9 → 5,544.7 | 3,539.9 → 1,029.1 | 1,181 → 443 |
| Large file, one long line | 4.644 → 1.053 | 215.3 → 949.7 | 12,974.9 → 1,166.4 | 119 → 42 |
| Tree, first 50 results | 1.215 → 1.185 | 822.8 → 843.9 | 91.6 → 62.2 | 1,308 → 963 |
| Tree, page after 3,500 results, offset | 77.505 → 79.849 | 12.9 → 12.5 | 2,282.4 → 2,253.6 | 37,365 → 37,053 |
| Tree, page after 3,500 results, cursor | 77.505 → 1.284 | 12.9 → 779.0 | 2,282.4 → 76.4 | 37,365 → 1,194 |
| Git status | 16.554 → 9.263 | 60.4 → 108.0 | 13,763.9 → 828.6 | 14,367 → 11,908 |
| Git diff | 8.646 → 7.790 | 115.7 → 128.4 | 13,397.6 → 591.6 | 7,645 → 7,157 |
| Git history | 43.933 → 3.686 | 22.8 → 271.3 | 10,553.3 → 5,293.5 | 131,494 → 37,167 |
| Four MCP callers, audit disabled | 0.229 → 0.118 | 4,364.1 → 8,452.8 | 590.0 → 214.9 | 826 → 654 |
| Four MCP callers, audit enabled | 0.325 → 0.235 | 3,073.2 → 4,251.8 | 594.5 → 219.8 | 915 → 742 |
| Cancelled search, including delay before cancellation | 0.276 → 0.276 | 3,617.4 → 3,621.7 | 25.7 → 24.1 | 404 → 400 |

## What changed

- Search scanned 40 files of about 64 KiB each for a missing literal. The prior default started ripgrep 16.0.0 for each file and processed 15.4 MB/s. Disabling that prefilter in the baseline reached 578 MB/s. The new native byte scan reached 960 MB/s. It reads only files that pass the existing descriptor and exclusion checks.
- Reads exercised a roughly 1 MiB file with 21,500 lines and a separate roughly 1 MiB single line. The allocation profile identified `io.ReadAll` growth, full-file line splitting, and repeated JSON escaping. Reads now size their buffer from the validated descriptor and split lines as needed. Clipping works within the response budget and returns a continuation.
- The directory fixture contained 4,000 files in 40 directories. Legacy deep offset pagination was 3.0% slower in this run and still scans earlier entries. Cursor pagination returned the same 50 results and pruned earlier subtrees.
- Git used 400 tracked paths and 55 commits in a synthetic loose-object repository. Status and diff still hash working files. They reuse a single copy buffer per request, and status avoids reopening known tracked paths when looking for untracked files. History compares verified trees, skips equal tree IDs, and reuses one decoded parent tree within the request. Existing path exclusions, I/O budgets, and history access policy still apply.
- The parallel benchmark uses four concurrent callers over one in-memory MCP session. The table reports completion interval per operation. Mean request latency with audit enabled was 1.300 → 0.939 ms. With audit disabled it was 0.916 → 0.473 ms. Audit handling was unchanged.
- Cancellation was scheduled after 250 µs during a search. The median of mean cancellation-to-return delays was 9.0 → 9.5 µs. The difference was small in this workload. Variations in OS scheduling and filesystem calls can affect this result.

These figures do not measure cold-cache, network, or tunnel performance. Allocations per operation measure bytes allocated by Go over the request, not a process memory ceiling. The baseline ripgrep row omits the child processes' allocations.

## Reproduce

Run from the repository root:

```sh
GOMAXPROCS=4 go test -run '^$' -bench '^BenchmarkUplink' -benchmem -benchtime=250ms -count=5 ./...
```

Each benchmark constructs its own temporary fixture outside the measured interval. Benchmarks operate on live files and create no persistent indexes.
