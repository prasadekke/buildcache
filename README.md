# buildcache

A self-hostable remote build cache for Go, built on the `GOCACHEPROG`
protocol added in Go 1.24. No BUILD files, no config beyond one environment
variable — the go command already computes its own action graph and
content hashes; this just gives it somewhere shared to put the results.

On a new commit, builds took 50% less time than with no cache for Caddy, 84%
less for Prometheus, and 6% less for Kubernetes, where a dependency update
forced most of it to be rebuilt. See the [benchmarks](#benchmarks), including
where other tools win.

## Quick start

Try it on one machine:

```bash
go install github.com/prasadekke/buildcache/cmd/...@latest
export GOCACHEPROG="$(go env GOPATH)/bin/cacheprog -stats"
go build ./...   # fills the cache; go test uses it too
```

To share the cache, run `cacheserver` on a machine near your builds and
connect to it [over mTLS](#usage).

**Sharing a cache between machines? Build with `-trimpath`** (for example
`export GOFLAGS=-trimpath`). Without it, the go command includes each
package's directory in its cache key, so your own packages only hit when
every machine checks the repo out at the same absolute path.

Requires Go **1.24+** for the invoking `go` command (that's what defines
`GOCACHEPROG`). `buildcache` itself builds with any reasonably modern Go
toolchain, since it has no dependencies outside the standard library.

## Why

Bazel/Buck2-style build systems get correctness from explicitness — every
input and output is declared, which is what makes their action cache
trustworthy. That explicitness is also most of the adoption cost. Go
sidesteps the problem: the compiler already knows its own action graph, so
an external cache only has to answer "have you seen this key?" — no BUILD
files, no graph inference.

Go is the starting point, not the only target. Gradle, Turborepo and Nx each
define an HTTP remote-cache protocol, so each could get its own frontend on
the same storage backend. Rust is different: stable Cargo has no equivalent
of `GOCACHEPROG`. It tracks what needs rebuilding internally, but gives an
external cache no way to look up or store results. Rust would need a
`RUSTC_WRAPPER`-based frontend that hashes compiler inputs itself, the way
sccache does.

## Status

- [x] **Local disk cache** — `cacheprog` speaks the GOCACHEPROG wire
      protocol, backed by a local disk store with atomic writes.
- [x] **CAS interface extracted** — storage (`internal/cas`) is decoupled
      from the wire protocol (`internal/protocol`), so a new backend only
      has to implement four methods, not the whole protocol.
- [x] **Server mode** — `cacheserver` is a long-lived daemon holding one
      warm store, shared across many `cacheprog` invocations over a Unix
      socket. `cacheprog` always keeps its own local disk tier and, if a
      daemon is reachable, layers it in as a second tier (see
      [`internal/cas/tiered`](internal/cas/tiered)):
      - **Reads (`Get`):** local is checked first; the daemon is only
        consulted on a local miss, and a remote hit is written through to
        local so the next lookup for that action never leaves the machine.
      - **Writes (`Put`):** always written to local first — that's what the
        build actually depends on — then pushed to the daemon in the
        background, so the object is available to every other machine
        sharing it without the go command waiting on an upload per object.
        Queued uploads finish before `cacheprog` exits. A slow or
        unreachable daemon delays or skips that push but never fails the
        local write or the build: every daemon request has an inactivity
        timeout (`-remote-timeout`), and once the daemon stops responding
        it's dropped for the rest of the build instead of being retried.

      Net effect: repeat local builds get local-disk speed even with a
      daemon configured, and a machine that's never built a given action
      before gets it from the shared cache instead of recompiling it.
- [x] **LRU eviction** — `-max-size`/`-gc-interval` on `cacheserver`
      (background sweeps) or `-gc` on `cacheprog` (opt-in, direct mode).
- [x] **Metrics / hit-rate dashboard** — `cacheserver -metrics-addr` serves
      a small dashboard at `/` and Prometheus-format metrics at `/metrics`;
      `cacheprog -stats` prints a one-line summary for direct-mode builds.
      No new dependencies — see [`internal/metrics`](internal/metrics).
- [x] **Network-facing daemon (mTLS)** — `cacheserver -tcp-addr` listens
      over mutual TLS ([`internal/tlsconfig`](internal/tlsconfig)) in
      addition to the local Unix socket, so `cacheprog -remote-addr` on a
      *different* machine can share the same cache. mTLS is mandatory, not
      optional — the wire protocol itself has no authentication, so this is
      what stops anyone on the network from reading the cache or poisoning
      it with malicious build outputs; a connection without a valid client
      certificate is rejected outright. A `DiskPath` from a genuinely
      different machine isn't readable locally, so those responses carry
      the object's bytes inline instead
      ([`internal/cas.InlineGetBodies`](internal/cas/inline.go)) and
      `internal/cas/tiered` writes them straight into its local tier.
      Bodies cross the network as raw bytes, compressed when that's worth
      it: the uploading client compresses once, `cacheserver` keeps that copy
      next to the original (counted by eviction) and serves it as is.
      Inline bodies are checked against their `OutputID` (the go command
      always sets it to the content's SHA-256), and `cacheserver` rejects
      any `put` whose body doesn't match, on either transport.
      `-tls-readonly-client-ca` adds a second CA whose clients can read but
      not write — e.g. CI on the read-write CA and laptops on the read-only
      one, so a compromised laptop can't poison what everyone else reads.

## Benchmarks

Measured on 24 and 25 December 2026 on two AWS `m6i.2xlarge` machines (8 vCPU,
32 GB) in one availability zone, one building and one running `cacheserver`.
Every run starts like a fresh CI machine, with an empty local cache. Times
are average seconds, including any cache restore and save.

**A new commit** (cache filled from 10 commits earlier), `go build ./...`,
5 runs each:

| | Caddy v2.11.4 | Prometheus v3.14.0 | Kubernetes v1.36.4 |
|---|---|---|---|
| No cache | 39.0 | 161.0 | 182.5 |
| **buildcache** | **19.5** | **25.1** | **171.1** |
| gobuildcache (S3 Express) | 20.6 | 26.1 | 177.4 |
| vearutop/gocacheprog | 21.3 | 28.1 | 213.1 |
| `GOCACHE` archive in S3 | 22.7 | 29.7 | 178.3 |
| platacard/cacheprog (S3) | 23.7 | 38.5 | 194.4 |
| Go's local cache, same machine | 20.0 | 22.7 | 160.1 |

**The same commit again**, the best case for any cache (5 runs each, or 3
where marked \*):

| | Caddy build | Caddy tests | Prometheus build | Prometheus tests\* | Kubernetes build\* |
|---|---|---|---|---|---|
| No cache | 39.0 | 52.4 | 160.6 | 275.4 | 182.3 |
| **buildcache** | **5.0** | **4.9** | **12.1** | **100.2** | **55.3** |
| gobuildcache (S3 Express) | 6.1 | 7.7 | 12.9 | 101.6 | 58.4 |
| `GOCACHE` archive in S3 | 6.6 | 6.2 | 13.1 | 100.4 | 56.8 |
| vearutop/gocacheprog | 7.3 | 11.8 | 15.4 | 106.6 | 98.6 |
| platacard/cacheprog (S3) | 13.4 | 23.0 | 26.1 | 130.4 | 100.0 |
| Go's local cache, same machine | 8.3 | 5.1 | 15.1 | 100.7 | 54.1 |

What to take from it:

- On a new commit buildcache was the fastest remote cache on all three, by
  4-5% over gobuildcache. How much has to be rebuilt matters far more than
  which cache you use.
- **A cache helps little after a widely used dependency changes.** The
  Kubernetes commits include a `golang.org/x` update, so only 31% of lookups
  hit, and two of the caches were slower than having none.
- The archive's new-commit times include saving a new archive (2 to 11 s).
  If your setup skips that, it beats buildcache on Kubernetes (166.9 s).
- **Keep the server close.** With 40 ms of added delay, the same-commit Caddy
  build took 19.0 s with buildcache and 8.1 s with a plain S3 archive.
- The Prometheus test times are a tie, except for vearutop and platacard.
- buildcache and vearutop had a dedicated server, with a warm page cache;
  the S3 tools need none. Go modules were already downloaded for everyone,
  and only one machine used the cache at a time.
- Go's local cache was read from a cold disk, so it isn't an upper bound.

The [raw data](bench/results/) and [method](bench/README.md) are in the repo.

One thing worth knowing going in: `GOCACHE` and `GOCACHEPROG` are mutually
exclusive in the go command itself (`cmd/go/internal/cache/default.go`) —
setting `GOCACHEPROG` at all means Go never touches your local `GOCACHE`,
warm or not. `internal/cas/tiered` exists specifically to claw that local
speed back at the buildcache layer instead: once an action has been
fetched once, it's served straight from local disk on every subsequent
build, without a daemon round trip.

## Usage

**Standalone (no daemon):**

```bash
go build -o cacheprog ./cmd/cacheprog
GOCACHEPROG="$(pwd)/cacheprog -dir $HOME/.cache/buildcache" go build ./...
```

**With the shared daemon:**

```bash
go build -o cacheserver ./cmd/cacheserver
go build -o cacheprog ./cmd/cacheprog

./cacheserver &   # start once, stays running

GOCACHEPROG="$(pwd)/cacheprog" go build ./...   # picks up the daemon automatically
GOCACHEPROG="$(pwd)/cacheprog" go test ./...
```

`cacheprog` looks for the daemon in a per-user directory under the OS temp
dir by default (see `internal/sockpath`); override with `-socket`, or force
local-only mode with `-no-server`. That directory is private (`0700`), and
`cacheprog` only talks to a socket owned by the current user, so another
user on the same machine can't stand up a fake daemon and feed objects into
your builds. `-dir` is always used as the local tier, whether or not a
daemon is also reachable.

`cacheprog` and `cacheserver` default to the same `-dir`. When the daemon
turns out to serve the very directory `cacheprog` is using, `cacheprog`
uses it directly rather than layering the store on top of itself, which
would write every object twice. In that setup the daemon's job is the
background eviction sweeps (and serving `-tcp-addr` clients); its metrics
only count traffic from clients with a different `-dir`.

`cacheprog` and `cacheserver` must be upgraded together: the daemon
announces a protocol version at startup, and `cacheprog` falls back to
local-only (with a log line) rather than talk to a mismatched one.

**Metrics:**

```bash
./cacheserver -metrics-addr :9090 &
# http://localhost:9090/         human dashboard (hit rate, counts, latency)
# http://localhost:9090/metrics  Prometheus text format

GOCACHEPROG="$(pwd)/cacheprog -stats" go build ./...
# cacheprog: 42 gets (31 hits, 73.8% hit rate), 6 puts, 583291 bytes stored
```

`-stats` reports on `cacheprog`'s own view of the request (which tier
served it, or a daemon round trip that missed everywhere), for every build
regardless of whether a daemon is reachable. `cacheserver -metrics-addr`
reports only what actually reached the daemon, which will be less than the
whole team's request volume once local tiers are warm — that's the point,
not a discrepancy to chase down. See [`internal/metrics`](internal/metrics)
if you want to plug in your own backend (OTel, StatsD, ...) instead of the
built-in counters — `Recorder` is a four-method interface, no SDK required.

**Cross-machine, over mTLS:**

The daemon is reached one of two ways, and they're mutually exclusive per
`cacheprog` invocation: the local Unix socket (same machine, tried
automatically) or `-remote-addr` (a different machine, dialed over mTLS).
Setting `-remote-addr` skips the local-socket attempt entirely.

First, generate a CA and one certificate per role. `buildcache` doesn't
ship a cert-issuing command — any PKI tooling works; here's the minimal
`openssl` path:

```bash
# CA — do this once
openssl ecparam -name prime256v1 -genkey -noout -out ca-key.pem
openssl req -new -x509 -key ca-key.pem -days 3650 -out ca.pem -subj "/CN=buildcache-ca"

# cacheserver's certificate — SAN must match how clients will actually dial it
openssl ecparam -name prime256v1 -genkey -noout -out server-key.pem
openssl req -new -key server-key.pem -subj "/CN=cacheserver" -out server.csr
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial \
  -days 825 -out server-cert.pem \
  -extfile <(printf "subjectAltName=DNS:cacheserver.internal,IP:10.0.0.5")

# One client certificate per machine that should be able to read/write the
# cache (laptop, CI runner, ...) -- reusing one cert everywhere works too,
# but per-machine certs let you revoke one without touching the rest.
openssl ecparam -name prime256v1 -genkey -noout -out client-key.pem
openssl req -new -key client-key.pem -subj "/CN=ci-runner-1" -out client.csr
openssl x509 -req -in client.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial \
  -days 825 -out client-cert.pem
```

Then point `cacheserver` and `cacheprog` at them:

```bash
./cacheserver -dir $HOME/.cache/buildcache \
  -tcp-addr :9443 \
  -tls-cert server-cert.pem -tls-key server-key.pem -tls-client-ca ca.pem &

GOCACHEPROG="$(pwd)/cacheprog \
  -remote-addr cacheserver.internal:9443 \
  -tls-cert client-cert.pem -tls-key client-key.pem -tls-server-ca ca.pem" \
  go build ./...
```

`-tcp-addr` can run alongside the Unix socket (both accept connections on
the same store) — local builds on the daemon's own machine still use the
faster, zero-cert local-socket path automatically; `-tcp-addr` only adds
the option for everyone else. A misconfigured or unreachable remote
degrades to local-only and logs to stderr, the same as a missing local
daemon does — it never fails the build.

To give some machines read-only access, issue their client certificates
from a separate CA and pass it as `-tls-readonly-client-ca read-only-ca.pem`
alongside `-tls-client-ca`. Other `-tcp-addr` limits, with their defaults:
`-idle-timeout 10m` (close a connection with no data moving),
`-max-conns 256`, `-max-object-size 1GiB`, and `-shutdown-timeout 10s` (on
SIGTERM, how long requests already in progress get to finish).

## Layout

```
cmd/
  cacheprog/     GOCACHEPROG entrypoint the go command invokes directly
  cacheserver/   shared daemon: one store, many connections
internal/
  protocol/       GOCACHEPROG wire types + request/response loop (Server) and a client (Client) for talking to another Server; "get" responses can carry the object inline (Response.Body), not just DiskPath
  cas/             storage interface (Store) + protocol adapter (Handler); InlineGetBodies wraps a Handler so its "get" hits are self-contained; VerifyPuts rejects bodies that don't hash to their OutputID
  cas/disk/        disk-backed Store implementation
  cas/remote/       Store that talks to a remote cacheserver via protocol.Client (Unix socket or mTLS); verifies inline bodies and hands them over (Fetch) or materializes them to a local file (Get)
  cas/tiered/        Store composing a local + remote Store: local-first, remote fallback, write-through, background uploads
  cachedir/        default cache directory shared by both commands
  idleconn/        net.Conn wrapper that fails reads/writes making no progress for a set time
  sockpath/        default socket path, plus the ownership checks that keep other local users out
  tlsconfig/         mTLS *tls.Config construction for cacheserver and cacheprog, including the read-only client CA
  metrics/          Recorder hook + in-memory Counters, dashboard/Prometheus endpoints
```

## Testing

```bash
go test ./...          # full suite
go test -race ./...    # with the race detector -- run this before touching the protocol package
go vet ./...
gofmt -l .
```

Coverage is concentrated where the actual logic lives (`internal/protocol`,
`internal/cas/*`), not in `cmd/`'s thin flag-parsing wiring. Worth calling
out: `internal/protocol`'s tests replicate the real go command's wire
framing byte-for-byte (see `encodeLikeGoCommand` in `server_test.go`)
rather than a simplified stand-in for it. That distinction is what let two
real bugs — a blank-line framing mismatch and a zero-byte-body nil pointer,
both invisible to hand-written smoke tests using simplified framing — ship
silently before landing here as regression tests.

## Contributing

Early-stage, single-maintainer project — issues and PRs welcome, but expect
things to shift. The "Status" checklist above is the current roadmap; open
an issue if you're looking for where to start.

## License

Apache 2.0 — see [LICENSE](LICENSE).
