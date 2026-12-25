#!/usr/bin/env python3
"""bench/compare.py -- compare Go remote build caches on a real repo.

Run on the client host. See bench/README.md for the methodology.

Every trial starts like a fresh CI runner: empty local cache, dropped page
cache (Linux), new mtimes on every tracked file, and a remote cache reset to
exactly the state a seed build left behind, so an earlier trial's uploads can
never help a later one. Tool order rotates between trials.

Appends one JSON object per trial to <out>/<label>.jsonl and keeps each
trial's full output in <out>/logs/. Failed trials are recorded, not dropped.
"""
import argparse, json, os, re, shlex, shutil, subprocess, sys, time
from pathlib import Path

HERE = Path(__file__).resolve().parent
SERVER_TOOLS = {"buildcache", "vearutop"}
S3_TOOLS = {"tarball", "gobuildcache", "platacard"}
ALL_TOOLS = ["none", "gocache", "tarball", "buildcache", "gobuildcache", "platacard", "vearutop"]
OBJECT_TOOLS = {"gobuildcache", "platacard"}
PORTS = {"buildcache": 9443, "vearutop": 9444}


def sh(args, **kw):
    kw.setdefault("check", True)
    return subprocess.run([str(a) for a in args], text=True, **kw)


def out(args, **kw):
    return sh(args, stdout=subprocess.PIPE, **kw).stdout.strip()


class Bench:
    def __init__(self, a):
        self.a = a
        self.work = Path(a.work).resolve()
        self.repo = self.work / "repo"
        self.bin = Path(a.bin).resolve()
        self.certs = Path(a.certs).resolve()
        self.outdir = Path(a.out).resolve()
        (self.outdir / "logs").mkdir(parents=True, exist_ok=True)
        self.work.mkdir(parents=True, exist_ok=True)
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GOCACHE")}
        self.env.update(GOTOOLCHAIN="local", GOFLAGS="-trimpath")
        self.seed_keys = {}

    # --- cache server -----------------------------------------------------
    def server(self, cmd, tool):
        d = f"{self.a.server_work}/{tool}"
        args = [f"{self.a.server_bench}/server.sh", cmd]
        if cmd == "start":
            args += [tool, d, self.a.server_bin, self.a.server_certs, PORTS[tool]]
        else:
            args += [d]
        if self.a.server_ssh:
            args = ["ssh", "-o", "BatchMode=yes", self.a.server_ssh, shlex.join(map(str, args))]
        sh(args)

    # --- S3 -----------------------------------------------------------------
    def s3_where(self, tool):
        """(bucket, prefix) of an object-store tool's cache."""
        return (self.a.express_bucket, "") if tool == "gobuildcache" else (self.a.tar_bucket, "platacard/")

    def s3_list(self, tool):
        # The AWS CLI follows continuation tokens itself, so this is every key,
        # not just the first 1,000. (Don't add --no-paginate or --max-items.)
        bucket, prefix = self.s3_where(tool)
        cmd = ["aws", "s3api", "list-objects-v2", "--bucket", bucket, "--output", "json"]
        r = json.loads(out(cmd + (["--prefix", prefix] if prefix else [])) or "{}")
        return {o["Key"] for o in r.get("Contents", [])}

    def s3_delete(self, tool, keys):
        keys = sorted(keys)
        for i in range(0, len(keys), 1000):
            f = self.work / "delete.json"
            f.write_text(json.dumps({"Objects": [{"Key": k} for k in keys[i:i + 1000]], "Quiet": True}))
            r = out(["aws", "s3api", "delete-objects", "--bucket", self.s3_where(tool)[0],
                     "--delete", f"file://{f}"])
            if r and json.loads(r).get("Errors"):
                raise RuntimeError("S3 delete errors: " + r[:500])

    # --- state --------------------------------------------------------------
    def checkout(self, commit):
        sh(["git", "-C", self.repo, "checkout", "--quiet", "--force", commit])
        sh(["git", "-C", self.repo, "clean", "-fdxq"])

    def fresh_mtimes(self):
        """A CI checkout gives every file a new mtime, which matters to go test's cache."""
        t = time.time() - 60
        for root, dirs, files in os.walk(self.repo, topdown=False):
            if ".git" in Path(root).relative_to(self.repo).parts:
                continue
            for f in files:
                os.utime(os.path.join(root, f), (t, t), follow_symlinks=False)
            os.utime(root, (t, t))

    def drop_page_cache(self):
        if sys.platform == "linux":
            sh(["sync"])
            sh(["sudo", "sh", "-c", "echo 3 > /proc/sys/vm/drop_caches"])

    def delay(self, on):
        """Pretend the runner is far from the cache: applies to S3 and cache servers alike."""
        if self.a.rtt_ms:
            dev = out(["sh", "-c", "ip route show default | sed 's/.* dev \\([^ ]*\\).*/\\1/' | head -1"])
            netem = ["root", "netem", "delay", f"{self.a.rtt_ms}ms", "limit", 100000] if on else ["root"]
            sh(["sudo", "tc", "qdisc", "replace" if on else "del", "dev", dev, *netem])

    # --- running one tool -----------------------------------------------------
    def tool_env(self, tool, local, commit, base):
        env = dict(self.env)
        host = self.a.server_host
        # GOCACHE is always set so that no tool can touch a stray default cache.
        env["GOCACHE"] = str(local)
        if tool == "buildcache":
            env["GOCACHEPROG"] = shlex.join(map(str, [
                self.bin / "cacheprog", "-dir", local, "-stats", "-remote-addr", f"{host}:{PORTS[tool]}",
                "-tls-cert", self.certs / "client.pem", "-tls-key", self.certs / "client-key.pem",
                "-tls-server-ca", self.certs / "ca.pem"]))
        elif tool == "vearutop":
            # Direct mode with preload: what its docs recommend for one go command per job.
            env["GOCACHEPROG"] = shlex.join(map(str, [
                self.bin / "gocacheprog", "-cache-dir", local, "-remote-url", f"http://{host}:{PORTS[tool]}",
                "-auth-token", "bench", "-preload", "-max-file-bytes", self.a.vearutop_max_file_bytes,
                "-commit", commit, "-changes-id", "bench", "-base-commit", base]))
        elif tool == "gobuildcache":
            env["GOCACHEPROG"] = shlex.join(map(str, [
                self.bin / "gobuildcache", "-backend", "s3", "-s3-bucket", self.a.express_bucket,
                "-cache-dir", local, "-lock-dir", f"{local}-locks"]))
            env["GOBUILDCACHE_AWS_REGION"] = self.a.region
        elif tool == "platacard":
            env["GOCACHEPROG"] = f"{self.bin / 'platacard'} direct"
            env.update(CACHEPROG_REMOTE_STORAGE_TYPE="s3", CACHEPROG_S3_BUCKET=self.a.tar_bucket,
                       CACHEPROG_S3_REGION=self.a.region, CACHEPROG_S3_PREFIX="platacard/",
                       CACHEPROG_ROOT_DIRECTORY=str(local))
        return env

    def go(self, cmd, env, log):
        with open(log, "a") as f:
            f.write(f"$ {cmd}\n"); f.flush()
            t = time.monotonic()
            rc = subprocess.run(shlex.split(cmd), cwd=self.repo, env=env, stdout=f, stderr=f).returncode
            return time.monotonic() - t, rc

    def timed(self, args, **kw):
        t = time.monotonic(); sh(args, **kw)
        return time.monotonic() - t

    @property
    def tar_url(self):
        return f"s3://{self.a.tar_bucket}/{self.a.label}.tar.zst"

    def save_tar(self, local, url):
        return self.timed(["bash", "-c", 'set -o pipefail; tar -C "$1" -cf - . | zstd -q -T0 | '
                           'aws s3 cp --quiet --expected-size 20000000000 - "$2"', "_", local, url])

    def restore_tar(self, local, url):
        return self.timed(["bash", "-c", 'set -o pipefail; aws s3 cp --quiet "$2" - | zstd -q -d | '
                           'tar -C "$1" -xf -', "_", local, url])

    def run_tool(self, tool, wl, local, commit, base, log, seeding=False):
        """Returns dict of phase timings; total is what a CI job would wait for."""
        r = {"restore_s": 0.0, "save_s": 0.0}
        local.mkdir(parents=True, exist_ok=True)
        if tool == "tarball" and not seeding:
            r["restore_s"] = self.restore_tar(local, self.tar_url)
        if tool == "vearutop":
            # Optional for the tool, and it fails on repos with symlinks to
            # directories (Kubernetes, as of v0.0.46). Record that and go on.
            t = time.monotonic()
            r["canonicalized"] = sh([self.bin / "gocacheprog", "-canonicalize-timestamps", self.repo], check=False,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0
            r["restore_s"] = time.monotonic() - t
        r["go_s"], r["exit"] = self.go(wl["cmd"], self.tool_env(tool, local, commit, base), log)
        # actions/cache re-saves only when the key (here, the commit) is new.
        if tool == "tarball" and (seeding or commit != base):
            r["save_s"] = self.save_tar(local, self.tar_url if seeding else self.tar_url + ".new")
        r["total_s"] = r["restore_s"] + r["go_s"] + r["save_s"]
        return r

    def seed(self, tool, wl, base):
        local = self.work / "seed-local" / tool
        shutil.rmtree(local, ignore_errors=True)
        if tool in SERVER_TOOLS:
            self.server("stop", tool); self.server("wipe", tool); self.server("start", tool)
        if tool in OBJECT_TOOLS:
            self.s3_delete(tool, self.s3_list(tool))
        self.checkout(base); self.fresh_mtimes()
        log = self.outdir / "logs" / f"{self.a.label}-{wl['name']}-{tool}-seed.log"
        log.unlink(missing_ok=True)
        r = self.run_tool(tool, wl, local, base, base, log, seeding=True)
        if wl["name"] != "test" and r["exit"] != 0:
            raise RuntimeError(f"seed build failed, see {log}")
        if tool in SERVER_TOOLS:
            self.server("stop", tool); self.server("snapshot", tool)
        if tool in OBJECT_TOOLS:
            self.seed_keys[tool] = self.s3_list(tool)
            if not self.seed_keys[tool]:
                raise RuntimeError(f"{tool} uploaded nothing, see {log}")
        if tool != "gocache":
            shutil.rmtree(local)
        print(f"  seeded {tool}: {r['go_s']:.1f}s exit={r['exit']}", flush=True)

    def trial(self, tool, wl, n, order, commit, base, meta):
        local = self.work / "trial-local"
        shutil.rmtree(local, ignore_errors=True); shutil.rmtree(f"{local}-locks", ignore_errors=True)
        self.checkout(commit); self.fresh_mtimes()
        if tool == "gocache":
            # Same machine, warm cache: a private copy, so trials cannot warm each other.
            sh(["cp", "-Rp", self.work / "seed-local" / "gocache", local])
        if tool in SERVER_TOOLS:
            self.server("reset", tool); self.server("start", tool)
        self.drop_page_cache()
        log = self.outdir / "logs" / f"{self.a.label}-{wl['name']}-{tool}-{n}.log"
        log.unlink(missing_ok=True)
        self.delay(True)
        try:
            r = self.run_tool(tool, wl, local, commit, base, log)
        finally:
            self.delay(False)
            if tool in SERVER_TOOLS:
                self.server("stop", tool)
        if tool in OBJECT_TOOLS:
            self.s3_delete(tool, self.s3_list(tool) - self.seed_keys[tool])
        text = log.read_text(errors="replace")
        r["local_bytes"] = sum(p.stat().st_size for p in local.rglob("*") if p.is_file())
        r["failed_pkgs"] = len(re.findall(r"^FAIL\s+\S+", text, re.M))
        r["cached_pkgs"] = len(re.findall(r"^ok\s.*\(cached\)", text, re.M))
        m = re.search(r"cacheprog: (\d+) gets \((\d+) hits.*?\), (\d+) puts", text)
        if m:
            r["gets"], r["hits"], r["puts"] = map(int, m.groups())
        r["degraded"] = "local disk only" in text
        row = {**meta, "tool": tool, "workload": wl["name"], "cmd": wl["cmd"], "trial": n,
               "order": order, "commit": commit, "seed_commit": base, **r}
        with open(self.outdir / f"{self.a.label}.jsonl", "a") as f:
            f.write(json.dumps(row) + "\n")
        print(f"  {wl['name']} #{n} {tool:13} total={r['total_s']:8.2f}s go={r['go_s']:8.2f}s "
              f"exit={r['exit']} failed={r['failed_pkgs']}", flush=True)

    def main(self):
        a = self.a
        if not self.repo.exists():
            sh(["git", "clone", "--quiet", "--depth", 200, "--branch", a.ref, a.repo_url, self.repo])
        head = out(["git", "-C", self.repo, "rev-parse", f"{a.ref}^{{commit}}"])
        prev = out(["git", "-C", self.repo, "rev-parse", f"{head}~{a.back}"])
        for c in (prev, head):
            self.checkout(c)
            sh(["go", "mod", "download"], cwd=self.repo, env=self.env)
        workloads = {
            "same": dict(name="same", cmd=f"go build {a.build_pkgs}", base=head),
            "next": dict(name="next", cmd=f"go build {a.build_pkgs}", base=prev),
            "test": dict(name="test", cmd=f"go test -short {a.test_pkgs}", base=head),
        }
        meta = {"label": a.label, "repo": a.repo_url, "ref": a.ref, "host": a.host_label, "rtt_ms": a.rtt_ms,
                "go": out(["go", "env", "GOVERSION"], env=self.env)}
        for name in a.workloads.split(","):
            wl = workloads[name]
            print(f"[{a.label}] {name}: {wl['cmd']} (seed {wl['base'][:10]} -> {head[:10]})", flush=True)
            # A tool that can't be set up is left out of this workload, loudly,
            # rather than taking the others down with it.
            tools = []
            for t in a.tools.split(","):
                try:
                    if t != "none":
                        self.seed(t, wl, wl["base"])
                    tools.append(t)
                except (subprocess.CalledProcessError, RuntimeError, OSError) as e:
                    print(f"  SEED FAILED, leaving out {t}: {e}", flush=True)
            for n in range(1, a.trials + 1):
                k = (n - 1) % len(tools)
                for i, t in enumerate(tools[k:] + tools[:k]):
                    try:
                        self.trial(t, wl, n, i, head, wl["base"], meta)
                    except (subprocess.CalledProcessError, RuntimeError, OSError) as e:
                        print(f"  TRIAL FAILED {name} #{n} {t}: {e}", flush=True)


p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
p.add_argument("repo_url"); p.add_argument("ref"); p.add_argument("label")
p.add_argument("--trials", type=int, default=5)
p.add_argument("--tools", default=",".join(ALL_TOOLS))
p.add_argument("--workloads", default="same,next,test")
p.add_argument("--back", type=int, default=10, help="'next' seeds from this many first-parent commits before ref")
p.add_argument("--build-pkgs", default="./..."); p.add_argument("--test-pkgs", default="./...")
p.add_argument("--rtt-ms", type=int, default=0, help="delay all client egress by this much while a trial runs (Linux)")
p.add_argument("--vearutop-max-file-bytes", type=int, default=3000000,
               help="its docs suggest 3000000, which leaves larger objects uncached; 0 is no limit, but preloads only files up to 1 MB")
p.add_argument("--work", required=True); p.add_argument("--bin", required=True)
p.add_argument("--certs", required=True); p.add_argument("--out", default=str(HERE / "results"))
p.add_argument("--host-label", default="local"); p.add_argument("--region", default="us-east-1")
p.add_argument("--server-host", default="127.0.0.1")
p.add_argument("--server-ssh", default="", help="user@host; empty runs the server on this machine")
p.add_argument("--server-work", required=True); p.add_argument("--server-bench", default=str(HERE))
p.add_argument("--server-bin", required=True); p.add_argument("--server-certs", required=True)
p.add_argument("--tar-bucket", default=""); p.add_argument("--express-bucket", default="")
args = p.parse_args()
chosen = set(args.tools.split(","))
if chosen - set(ALL_TOOLS):
    p.error(f"unknown tools: {chosen - set(ALL_TOOLS)}")
if chosen & {"tarball", "platacard"} and not args.tar_bucket or "gobuildcache" in chosen and not args.express_bucket:
    p.error("tarball and platacard need --tar-bucket and gobuildcache needs --express-bucket")
bench = Bench(args)
try:
    bench.main()
finally:
    for t in chosen & SERVER_TOOLS:
        bench.server("stop", t)
