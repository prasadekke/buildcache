# buildcache benchmarks

`compare.py` measures `buildcache` against other remote Go build caches on
real repos. The results are in [`results/2026-12-24/`](results/2026-12-24/)
(Caddy and Prometheus) and
[`results/2026-12-25-kubernetes/`](results/2026-12-25-kubernetes/): one JSON
object per timed build in the `.jsonl` files, the full output of every build
in `logs/`, and the machine and binary checksums in the `machine.txt` files.
The root README has the summary tables.

`run.sh`, `summarize.py` and `results/synth-validation.csv` are the earlier
harness, which only compared `buildcache` with itself.

## What is compared

| Name | Setup |
|---|---|
| `none` | no cache at all |
| `gocache` | Go's own `GOCACHE` directory, kept on the build machine |
| `tarball` | `GOCACHE` archived to S3, restored before and saved after a build, like `actions/cache` |
| `buildcache` | this project, `cacheserver` on the second machine |
| `gobuildcache` | gobuildcache on S3 Express One Zone |
| `platacard` | platacard/cacheprog on S3 Standard |
| `vearutop` | vearutop/gocacheprog, its server on the second machine, no file size limit (`--vearutop-max-file-bytes 0`) |

| Workload | What it does |
|---|---|
| `same` | `go build ./...` on the commit that filled the cache |
| `next` | `go build ./...` after filling the cache from 10 first-parent commits earlier |
| `test` | `go test -short ./...` on the commit that filled the cache |

Every trial starts like a fresh CI machine: empty local cache, dropped page
cache, new modification times on every tracked file, and the remote cache
reset to exactly what the seed build left. Tool order rotates between trials.
Everything is built with `-trimpath`.

## The December 2026 runs

- Two `m6i.2xlarge` (8 vCPU, 32 GB) in us-east-1, zone `use1-az6`, Ubuntu
  24.04, Go 1.26.5.
- Caddy v2.11.4: all workloads, 5 trials. Prometheus v3.14.0: `same` and
  `next` with 5 trials, `test` with 3.
- buildcache was built from commit `b2c377c`'s code.
- Caddy `same` was also run with 40 ms of delay added to everything the
  client sends (`--rtt-ms 40`). buildcache's delayed trials were rerun about
  20 minutes after the other tools', once compression was added. The earlier
  ones, without compression, are in `before-compression/`.
- Kubernetes v1.36.4 ran on 2026-12-25 on a new pair of the same machines:
  `next` with 5 trials, `same` with 3, no `test`. The first attempt, on the
  24th, stopped before any timed build, because vearutop's timestamp step
  fails on repos with symlinks to directories. `compare.py` now records that
  (`"canonicalized": false`) and goes on. vearutop's Kubernetes times include
  about 8 s for the failed step. The step is optional and only matters for
  reusing test results, so without it vearutop would take about 205 s for
  `next` and 90 s for `same`.
- For Kubernetes, `next` spans an update of the `golang.org/x` modules, which
  much of the code depends on. "10 commits earlier" was fixed before any
  results were seen, and wasn't changed afterwards.
- `go build ./...` isn't how Kubernetes builds its releases.

## Running it again

This creates billable AWS resources: two machines at $0.384 an hour each,
plus storage. They terminate themselves after `MAX_MINUTES` (default 360),
but the buckets, role and security group stay until you run `down`.

```bash
bench/aws.sh up ~/bench-state       # machines, buckets, role, security group
bench/aws.sh status ~/bench-state
bench/aws.sh down ~/bench-state     # deletes everything listed in the state file
```

Fetch the results before running `down`: it deletes the buckets too.

`certs.sh <outdir> <server-ip>` makes throwaway certificates for both
machines, and `compare.py` drives `server.sh` on the server over SSH. Put the
tools' binaries in one directory on each machine, then on the client:

```bash
python3 bench/compare.py https://github.com/caddyserver/caddy v2.11.4 caddy \
    --work ~/work/caddy --bin ~/bin --certs ~/certs --out ~/results \
    --server-host <server-ip> --server-ssh ubuntu@<server-ip> \
    --server-work ~/srv --server-bench ~/buildcache/bench \
    --server-bin ~/bin --server-certs ~/certs \
    --tar-bucket <bucket> --express-bucket <express-bucket> \
    --vearutop-max-file-bytes 0
```

`python3 bench/compare.py --help` lists the rest, such as `--tools`,
`--workloads` and `--trials`.

## What compare.py's times leave out

State these next to any numbers published from it:

- **Go modules are already downloaded.** A real fresh runner also has to
  fetch or restore those, whichever build cache it uses.
- **The cache server is warm.** Only the client's page cache is dropped
  before a trial. The buildcache and vearutop servers have just had their
  store restored, so they probably serve much of it from memory.
- **Cost isn't measured.** buildcache and vearutop get a whole dedicated
  server the same size as the client. The S3-based tools need no server, but
  pay for storage and requests.
- **One client at a time.** Nothing here shows how a shared server holds up
  when many CI jobs hit it at once.
- **Storage differs by tool.** gobuildcache uses S3 Express One Zone, as its
  docs recommend; platacard and the tarball use S3 Standard.

## How to present the results

- **Lead with `next`, not `same`.** Rebuilding an unchanged commit flatters
  every cache. `next` is what CI mostly does, and the gaps there are much
  smaller. Never quote a `same` lead without the `next` one beside it.
- **Show the tarball's restore, build and save times separately.** Its total
  includes saving a new archive after a `next` build, which is what
  `actions/cache` does when the key is new, for example one per commit.
  A key based only on `go.sum` (the `actions/setup-go` default) skips that
  save on most commits, but then restores an increasingly stale cache.
- **For `test`, report how many packages came from the cache** (`cached_pkgs`)
  as well as the time. Go re-runs a cached test if a file it read has a new
  modification time, and every trial sets new ones, as a CI checkout does.
  vearutop resets them to stable values first, so it can reuse more results.
